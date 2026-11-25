package plugin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sort"

	"github.com/LeGambiArt/wtmcp/internal/config"
)

// ErrShuttingDown is returned by StartCold (and Load) when the
// operation races process shutdown (Manager.BeginShutdown at signal
// time, or ShutdownAll). The start did not fail — the manager is
// going away — so callers must not report it as a plugin defect.
var ErrShuttingDown = fmt.Errorf("plugin manager is shutting down")

// ErrColdStartAbandoned marks a StartCold result where the caller
// gave up while the start continued in the background; the plugin
// may come up moments later, so callers must not report it as a
// failure.
var ErrColdStartAbandoned = fmt.Errorf("cold start abandoned by caller")

// The reason format recorded when a plugin is disabled because a
// dependency is disabled: the dependency's name in %q form sits
// between the two constants, followed by the dependency's own
// disable reason. Exported so the server can attribute the failure
// to the dependency and point recovery at it.
const (
	DisabledByDependencyPrefix = "requires plugin "
	DisabledByDependencyMiddle = " which is disabled: "
)

// ErrPluginCold is returned by Reload when the plugin is cold under
// lazy start: there is no process to restart and no env to re-read,
// and the reload is a deliberate no-op — reload must not
// force-trigger the vault unlock ceremony out of context. Callers
// report it as information, not as a plugin defect.
var ErrPluginCold = fmt.Errorf("plugin is cold (lazy start)")

// ErrPluginStarting is returned by Reload when a cold-start flight
// is already in progress for the plugin: the caller should wait and
// retry rather than conclude nothing is happening.
var ErrPluginStarting = fmt.Errorf("plugin cold start is in progress")

// coldFlight deduplicates concurrent StartCold calls for the same
// plugin: concurrent first callers join the leader's start.
type coldFlight struct {
	done chan struct{}
	err  error
}

// coldStartAdmissionGate, when non-nil, runs after a cold-start
// flight is admitted and before it takes reloadMu — a test seam so
// a test can hold a REAL flight in exactly the state the
// ErrPluginStarting peek keys on (admitted, not yet starting). Nil
// in production.
var coldStartAdmissionGate func()

// loadInsertGate, when non-nil, runs in Load just before the
// handlesMu check-and-insert — a test seam so a test can park a
// REAL load between the earlier re-checks and the insert-time
// guard, the exact window that guard exists for. Nil in
// production.
var loadInsertGate func()

// lazy reports whether lazy plugin start is enabled.
func (m *Manager) lazy() bool {
	return m.cfg != nil && m.cfg.Plugins.LazyStart
}

// isColdLocked reports whether the plugin is cold: discovered, not
// disabled, no handle. With lazy start, cold plugins have neither a
// process nor decrypted credentials. Must be called with
// m.handlesMu held.
func (m *Manager) isColdLocked(name string) bool {
	if !m.lazy() {
		return false
	}
	if _, ok := m.disabled[name]; ok {
		return false
	}
	if m.handles[name] != nil {
		return false
	}
	_, ok := m.manifests[name]
	return ok
}

// IsCold reports whether the plugin is cold under lazy start
// (discovered but not started). Read-only.
func (m *Manager) IsCold(name string) bool {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	return m.isColdLocked(name)
}

// ColdPlugins returns the sorted names of all cold plugins.
func (m *Manager) ColdPlugins() []string {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	var names []string
	for name := range m.manifests {
		if m.isColdLocked(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ensureEnvGroup loads a single credential group's env.d file on
// first use. Per-group single-flight; the file read (and any vault
// decryption behind it) happens outside handlesMu so a hardware
// token wait never blocks unrelated plugin operations. Mirrors
// eager LoadEnvGroups semantics: a missing file is an empty group
// (env.d files are optional overrides), a decryption error is
// recorded in envErrors so sibling plugins of the same group fail
// fast and stay consistent with eager-mode behavior.
func (m *Manager) ensureEnvGroup(group string) error {
	if group == "" || m.envDir == "" {
		return nil
	}

	m.handlesMu.RLock()
	_, loaded := m.envGroups[group]
	errMsg, failed := m.envErrors[group]
	m.handlesMu.RUnlock()
	if loaded {
		return nil
	}
	if failed {
		return fmt.Errorf("%s", errMsg)
	}

	// No single-flight here: every caller is serialized (LoadAll's
	// discovery pass is sequential and pre-serving; the cold-start
	// walk holds reloadMu), so a dedup map would be unreachable
	// machinery. A future concurrent caller re-loads idempotently —
	// duplicated work, not corruption (all state writes sit under
	// handlesMu).

	var vars map[string]string
	var err error
	// rawDirErr is non-empty when the env.d directory itself failed
	// its check (as opposed to a group-level decrypt failure): the
	// failure is directory-scoped and must outlive this group's
	// error entry so Reload re-checks the directory. The check is
	// always fresh — a previously recorded m.envDirError is a hint,
	// not authority: the directory may have been fixed since, and a
	// stale refusal would disable healthy groups in other
	// credential groups with a wrong reason.
	var rawDirErr string
	if info, statErr := os.Stat(m.envDir); statErr != nil && !os.IsNotExist(statErr) {
		rawDirErr = statErr.Error()
		err = fmt.Errorf("env.d directory: %w", statErr)
	} else if statErr == nil {
		if permErr := config.CheckPermissions(m.envDir, info); permErr != nil {
			rawDirErr = permErr.Error()
			err = fmt.Errorf("env.d directory: %w", permErr)
		}
	}
	if err == nil {
		// A missing env.d directory means no groups (LoadSingleEnvGroup
		// returns an empty map for a missing file), mirroring eager
		// LoadEnvGroups semantics.
		vars, err = config.LoadSingleEnvGroup(m.envDir, group, m.envLoadOpts)
	}

	m.handlesMu.Lock()
	if rawDirErr == "" && m.envDirError != "" {
		// The directory checks clean now; drop the sticky error the
		// way a passing eager reload does.
		m.envDirError = ""
	}
	if err != nil {
		m.envErrors[group] = err.Error()
		// A directory-level failure must also record envDirError:
		// without it, a later Reload of a plugin disabled for an
		// insecure env.d would skip the directory re-check and load
		// the group from the still-insecure directory, where eager
		// reloads refuse.
		if rawDirErr != "" && m.envDirError == "" {
			m.envDirError = rawDirErr
		}
	} else {
		m.envGroups[group] = vars
		delete(m.envErrors, group)
	}
	m.handlesMu.Unlock()

	return err
}

// StartCold starts a cold plugin on first use. The start runs under
// a manager-owned context (bounded by the plugin timeouts, the vault
// password timeout, and — for $WTMCP_VAULT files — pinentry's
// five-minute prompt cap), never the caller's: a caller that gives
// up mid-unlock only unbinds its own request — the plugin is not
// disabled and other waiters still get their result. All callers,
// including the initiator, wait on the single flight; the start
// itself runs detached in its own goroutine.
func (m *Manager) StartCold(callerCtx context.Context, name string) error {
	if !m.lazy() {
		return fmt.Errorf("plugin %s: cold start requested but lazy start is disabled", name)
	}

	m.handlesMu.RLock()
	cold := m.isColdLocked(name)
	m.handlesMu.RUnlock()
	if !cold {
		// Already started or disabled; the caller re-dispatches and
		// surfaces whatever state applies.
		return nil
	}

	m.coldMu.Lock()
	call, ok := m.coldInflight[name]
	if !ok {
		// Refuse admission once shutdown has begun. The flag check
		// and the flight insert share this critical section, and
		// ShutdownAll sets the flag before it snapshots the inflight
		// map under the same mutex — so every flight is either in
		// that snapshot or refused here; none is orphaned between.
		if m.isShuttingDown() {
			m.coldMu.Unlock()
			return ErrShuttingDown
		}
		call = &coldFlight{done: make(chan struct{})}
		m.coldInflight[name] = call
		m.coldMu.Unlock()
		go func() {
			if coldStartAdmissionGate != nil {
				coldStartAdmissionGate()
			}
			// Contain panics the way the eager startLevel does: a
			// panicking cold start must not crash the server. The
			// flight bookkeeping sits outside the recovered closure
			// so a panic can never skip it — waiters would hang on a
			// done channel that never closes and the plugin could
			// never be started again.
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("plugin %s cold start panicked: %v\n%s", name, r, debug.Stack())
						err = fmt.Errorf("plugin %s cold start panicked", name)
					}
				}()
				return m.runColdStart(name)
			}()
			m.coldMu.Lock()
			delete(m.coldInflight, name)
			call.err = err
			m.coldMu.Unlock()
			close(call.done)
		}()
	} else {
		m.coldMu.Unlock()
	}

	select {
	case <-call.done:
		return call.err
	case <-callerCtx.Done():
		// Prefer a completed start over the caller's cancellation
		// when both are ready: a random pick would report
		// abandonment for a start that succeeded — a stale
		// "failed" result that self-corrects only on retry, and a
		// wrong progress/reply pair on the dispatch path.
		select {
		case <-call.done:
			return call.err
		default:
		}
		return fmt.Errorf("%w: cold start of %s: %w", ErrColdStartAbandoned, name, callerCtx.Err())
	}
}

// runColdStart serializes the start against Reload/Unload and the
// control watcher (and satisfies preparePlugin's sequential
// contract), then performs the actual start.
func (m *Manager) runColdStart(name string) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	return m.startColdLocked(name)
}

// startColdLocked performs the cold start of one plugin; cold
// starts are serialized globally (one hardware-token prompt at a
// time) by holding reloadMu across the whole walk. Dependencies
// start first, recursively; a dependency failure disables both the
// dependency and the dependent with the dependency's root-cause
// reason (eager topological-sort parity). A decrypt error or a
// disabled auth provider disables the plugin (fail-closed, matching
// eager semantics).
func (m *Manager) startColdLocked(name string) error {
	m.handlesMu.RLock()
	shuttingDown := m.shuttingDown
	_, disabled := m.disabled[name]
	started := m.handles[name] != nil
	manifest := m.manifests[name]
	m.handlesMu.RUnlock()

	if shuttingDown {
		return ErrShuttingDown
	}
	if disabled || started {
		return nil
	}
	if manifest == nil {
		return fmt.Errorf("unknown plugin %s", name)
	}

	for _, dep := range manifest.DependsOn {
		m.handlesMu.RLock()
		_, depDisabled := m.disabled[dep]
		depStarted := m.handles[dep] != nil
		depManifest := m.manifests[dep]
		m.handlesMu.RUnlock()
		if depManifest == nil {
			return fmt.Errorf("[dependency %s] plugin not found", dep)
		}
		if depDisabled {
			m.handlesMu.RLock()
			reason := m.disabled[dep].Reason
			m.handlesMu.RUnlock()
			// The eager path disables dependents of skipped plugins via
			// the topological sort; cold start reaches here only when
			// the dependency was disabled mid-session, so the dependent
			// must be disabled too — otherwise every tool call retries
			// it forever with no actionable reason.
			m.disablePlugin(name, DisabledByDependencyPrefix+fmt.Sprintf("%q", dep)+DisabledByDependencyMiddle+reason)
			return fmt.Errorf("[dependency %s] %s", dep, reason)
		}
		if !depStarted {
			if err := m.startColdLocked(dep); err != nil {
				if errors.Is(err, ErrShuttingDown) {
					// Shutdown in progress: the dependency did not
					// fail, the manager is going away. Disable no one.
					return err
				}
				// The dependency disabled itself on its own failure
				// path; reuse its sanitized reason for the
				// dependent's disable entry (eager root-cause style).
				m.handlesMu.RLock()
				reason := m.disabled[dep].Reason
				m.handlesMu.RUnlock()
				if reason == "" {
					reason = err.Error()
				}
				m.disablePlugin(name, DisabledByDependencyPrefix+fmt.Sprintf("%q", dep)+DisabledByDependencyMiddle+reason)
				return fmt.Errorf("dependency %s: %w", dep, err)
			}
		}
	}

	if manifest.CredentialGroup != "" {
		if err := m.ensureEnvGroup(manifest.CredentialGroup); err != nil {
			// A shutdown race lands here as a closed-resolver error
			// (the caller closes the vault source before ShutdownAll
			// so in-flight waits end): the manager is going away,
			// this is not a plugin defect and must leave no disable
			// entry — the error path is the FIRST landing site, so
			// the check must come before disablePlugin.
			if m.isShuttingDown() {
				return ErrShuttingDown
			}
			m.disablePlugin(name, err.Error())
			return err
		}
		// The unlock can outlive the ShutdownAll join window: bail
		// before preparePlugin creates securefiles or a persistent
		// plugin execs. The Load insert check fires only after the
		// exec, so it is the last line of defense, not the first.
		if m.isShuttingDown() {
			return ErrShuttingDown
		}
	}

	// Provider policy: the same gate eager mode applies in LoadAll
	// pass 2. Checked after the env group loads so env-resolved auth
	// variant selections are visible, and before Load so the plugin
	// never starts with a provider the operator disabled.
	if reason := m.checkDisabledProvider(manifest); reason != "" {
		m.disablePlugin(name, reason)
		return fmt.Errorf("%s", reason)
	}

	if err := m.Load(m.coldCtx, name); err != nil {
		if errors.Is(err, ErrShuttingDown) {
			// Shutdown raced the cold start; not a plugin defect —
			// no disable entry, the plugin simply never came up.
			return err
		}
		if m.isShuttingDown() {
			// The load failed on a decrypt or securefile the shutdown
			// cancelled out from under it (cancelled resolver, latched
			// tracker, killed pinentry) — the manager is going away,
			// not a plugin defect, and no disable entry is written.
			return ErrShuttingDown
		}
		m.disablePlugin(name, err.Error())
		return err
	}
	return nil
}

// logColdSummary reports how many plugins stayed cold after
// LoadAll, for the startup log.
func (m *Manager) logColdSummary() {
	n := len(m.ColdPlugins())
	if n > 0 {
		log.Printf("lazy start: %d plugin(s) cold, starting on first use", n)
	}
}
