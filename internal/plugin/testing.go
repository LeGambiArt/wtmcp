package plugin

import "github.com/LeGambiArt/wtmcp/internal/config"

// NewManagerForTest creates a Manager with no dependencies for use
// in tests that need to populate manifests and handles directly.
func NewManagerForTest() *Manager {
	return &Manager{
		handles:   make(map[string]*Handle),
		manifests: make(map[string]*Manifest),
	}
}

// SetManifest sets a manifest in the manager for testing.
func (m *Manager) SetManifest(name string, manifest *Manifest) {
	m.manifests[name] = manifest
}

// SetHandle marks a plugin as loaded by creating a placeholder handle.
func (m *Manager) SetHandle(name string) {
	manifest := m.manifests[name]
	m.handles[name] = &Handle{manifest: manifest}
}

// SetSessionDir sets the session directory for testing.
func (m *Manager) SetSessionDir(dir string) {
	m.sessionDir = dir
}

// SetVaultPasswordCommandForTest sets the configured vault password
// command argv, so sanitizeReason's argv redaction can be exercised
// from other packages' tests.
func (m *Manager) SetVaultPasswordCommandForTest(argv []string) {
	if m.cfg == nil {
		m.cfg = &config.Config{}
	}
	m.cfg.Secrets.VaultPasswordCommand = argv
}

// SetDisabledPlugin marks a plugin as disabled for testing.
func (m *Manager) SetDisabledPlugin(name, reason string) {
	if m.disabled == nil {
		m.disabled = make(map[string]DisabledPlugin)
	}
	m.disabled[name] = DisabledPlugin{
		Name:     name,
		Reason:   reason,
		Manifest: m.manifests[name],
	}
}

// SetManifestError records a manifest load error for testing.
func (m *Manager) SetManifestError(name, reason string) {
	if m.manifestErrors == nil {
		m.manifestErrors = make(map[string]string)
	}
	m.manifestErrors[name] = reason
}

// SetLazyStartForTest marks the manager as running under lazy start,
// so IsCold reports manifests without handles as cold.
func (m *Manager) SetLazyStartForTest() {
	if m.cfg == nil {
		m.cfg = &config.Config{}
	}
	m.cfg.Plugins.LazyStart = true
}
