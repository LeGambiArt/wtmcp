package profile

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
)

// Validate performs comprehensive, non-stopping validation of loaded
// profile configuration. It returns every problem found (fatal errors
// and warnings), including the load-time errors already recorded in
// loaded.Errors, so a caller can report them all in one pass.
func Validate(loaded *config.ProfileLoadResult, defaultProfile string) []config.ProfileLoadError {
	if loaded == nil {
		loaded = &config.ProfileLoadResult{}
	}
	var errs []config.ProfileLoadError

	// Start with load-time errors (parse errors, duplicate profile names).
	errs = append(errs, loaded.Errors...)

	// Compile-check tool regexps and flag wildcard-allow profiles.
	defNames := slices.Sorted(maps.Keys(loaded.Definitions))
	for _, name := range defNames {
		def := loaded.Definitions[name]
		src := loaded.DefSource[name]
		errs = append(errs, validateDefinition(name, src, def)...)
	}

	// Validate rules: single-field match, duplicate keys, undefined refs.
	// classifyRules is the shared source of rule validity (also used by
	// NewResolver); here we report every problem instead of stopping.
	defined := func(name string) bool { _, ok := loaded.Definitions[name]; return ok }
	referenced := make(map[string]bool)
	for i, out := range classifyRules(loaded.Rules, defined) {
		switch out.problem {
		case ruleOK:
			referenced[out.rule.Profile] = true
		case ruleMalformed:
			errs = append(errs, config.ProfileLoadError{
				File:    out.rule.File,
				Message: fmt.Sprintf("rule %d: %v", i+1, out.keyErr),
				Fatal:   true,
			})
		case ruleDuplicateKey:
			errs = append(errs, config.ProfileLoadError{
				File: out.rule.File,
				Message: fmt.Sprintf("duplicate rule %v: already used in %s",
					out.key, out.firstUse.File),
				Fatal: true,
			})
		case ruleUndefinedProfile:
			errs = append(errs, config.ProfileLoadError{
				File:    out.rule.File,
				Message: fmt.Sprintf("rule %v references undefined profile %q", out.key, out.rule.Profile),
				Fatal:   true,
			})
		}
	}

	// Default profile must be defined.
	if defaultProfile != "" {
		if _, ok := loaded.Definitions[defaultProfile]; !ok {
			errs = append(errs, config.ProfileLoadError{
				Message: fmt.Sprintf("default profile %q is not defined", defaultProfile),
				Fatal:   true,
			})
		} else {
			referenced[defaultProfile] = true
		}
	}

	// Warning: profile defined but never referenced by a rule or default.
	for _, name := range defNames {
		if !referenced[name] {
			errs = append(errs, config.ProfileLoadError{
				File:    loaded.DefSource[name],
				Message: fmt.Sprintf("profile %q is defined but no rule references it", name),
				Fatal:   false,
			})
		}
	}

	return errs
}

// HasProfiles reports whether any profile definition or rule was loaded,
// i.e. whether a resolver built from loaded would filter tools.
func HasProfiles(loaded *config.ProfileLoadResult) bool {
	return loaded != nil && (len(loaded.Definitions) > 0 || len(loaded.Rules) > 0)
}

// CheckTransport returns an error when profiles cannot be enforced on the
// configured transport. Profiles identify network agents by their verified
// client certificate, so streamable-http requires server.tls.client_auth:
// require; anything weaker would let a client connect without a
// certificate and fall through to the default profile. The caller decides
// whether profiles are configured; stdio needs no check.
func CheckTransport(server config.ServerConfig) error {
	if server.Transport != config.TransportStreamableHTTP {
		return nil
	}
	if server.TLS == nil || server.TLS.ClientAuth != config.ClientAuthRequire {
		return fmt.Errorf(
			"profiles are configured with the %s transport, so server.tls.client_auth must be %q",
			config.TransportStreamableHTTP, config.ClientAuthRequire)
	}
	return nil
}

// ValidateTransport reports CheckTransport's result as a fatal problem
// when loaded contains profiles, so offline validation ('wtmcpctl profile
// check') rejects the same configurations the server refuses to start.
func ValidateTransport(loaded *config.ProfileLoadResult, server config.ServerConfig) []config.ProfileLoadError {
	if !HasProfiles(loaded) {
		return nil
	}
	if err := CheckTransport(server); err != nil {
		return []config.ProfileLoadError{{Message: err.Error(), Fatal: true}}
	}
	return nil
}

// misspelledProfilesKey returns the first unknown top-level config key
// that is within edit distance 2 of "profiles" (e.g. "profile",
// "profiels"), or "" if there is none.
func misspelledProfilesKey(unknownKeys []string) string {
	for _, k := range unknownKeys {
		if levenshtein(strings.ToLower(k), "profiles") <= 2 {
			return k
		}
	}
	return ""
}

// CheckUnprofiledTransport returns an error when no profiles are
// configured, the transport is streamable-http, and config.yaml has an
// unknown top-level key that looks like a misspelled "profiles:" heading.
// That config was meant to filter tools but resolves to no profiles, so
// every network client would see and call every tool, and the client_auth
// requirement (CheckTransport) would not apply. Callers invoke it only
// when no profiles were loaded.
func CheckUnprofiledTransport(cfg *config.Config) error {
	if cfg.Server.Transport != config.TransportStreamableHTTP {
		return nil
	}
	key := misspelledProfilesKey(cfg.UnknownKeys)
	if key == "" {
		return nil
	}
	return fmt.Errorf(
		"config key %q looks like a misspelled \"profiles:\" section and no profiles are configured; "+
			"the %s transport would expose every tool to every client: fix or remove the key",
		key, config.TransportStreamableHTTP)
}

// ValidateUnprofiledTransport reports CheckUnprofiledTransport's result as
// a fatal problem when loaded contains no profiles, so 'wtmcpctl profile
// check' rejects the same configurations the server refuses to start.
func ValidateUnprofiledTransport(loaded *config.ProfileLoadResult, cfg *config.Config) []config.ProfileLoadError {
	if HasProfiles(loaded) {
		return nil
	}
	if err := CheckUnprofiledTransport(cfg); err != nil {
		return []config.ProfileLoadError{{Message: err.Error(), Fatal: true}}
	}
	return nil
}

// forEachAllowDeny invokes fn for every plugin entry (sorted within each
// map) of the definition's allow then deny maps, labeling which map the
// entry came from. It centralizes the allow/deny + sorted-plugin walk
// shared by the validation passes.
func forEachAllowDeny(def config.ProfileDefinition, fn func(kind, plugin string, patterns []string)) {
	sections := []struct {
		kind string
		m    map[string][]string
	}{
		{"allow", def.Allow},
		{"deny", def.Deny},
	}
	for _, s := range sections {
		for _, p := range slices.Sorted(maps.Keys(s.m)) {
			fn(s.kind, p, s.m[p])
		}
	}
}

// validateDefinition compiles a definition's tool regexps (fatal on
// invalid) and flags wildcard-allow (warning).
func validateDefinition(name, src string, def config.ProfileDefinition) []config.ProfileLoadError {
	var errs []config.ProfileLoadError

	forEachAllowDeny(def, func(kind, p string, patterns []string) {
		for _, pat := range patterns {
			if _, err := compileAnchored(pat); err != nil {
				errs = append(errs, config.ProfileLoadError{
					File: src,
					Message: fmt.Sprintf("profile %q: %s pattern %q on plugin %q is not a valid regexp: %v",
						name, kind, pat, p, err),
					Fatal: true,
				})
			}
		}
	})

	// Warning: the profile can reach a state-changing management tool.
	// These tools have no owning plugin, so only "*" rules match them, and
	// a broad pattern such as "plugin_.*" grants them as easily as ".*".
	if f, err := compileFilter(name, def); err == nil {
		for _, tool := range mutatingManagementTools {
			if f.IsAllowed("", tool) {
				errs = append(errs, config.ProfileLoadError{
					File: src,
					Message: fmt.Sprintf(
						"profile %q allows the state-changing management tool %q; "+
							"management tools belong to no plugin, so only \"*\" rules apply "+
							"(deny it under \"*\" if unintended)",
						name, tool),
					Fatal: false,
				})
			}
		}
	}

	// Warning: wildcard allow grants unrestricted access.
	for _, pat := range def.Allow["*"] {
		if pat == ".*" {
			errs = append(errs, config.ProfileLoadError{
				File: src,
				Message: fmt.Sprintf(
					"profile %q: allow pattern %q on plugin %q grants unrestricted access",
					name, ".*", "*"),
				Fatal: false,
			})
		}
	}

	return errs
}

// PluginLister enumerates discovered plugins for reference validation.
// *plugin.Manager satisfies this interface.
type PluginLister interface {
	Manifests() map[string]*plugin.Manifest
}

// ValidatePluginRefs checks that every plugin key in every profile's
// allow/deny map ("*" excepted) matches a discovered plugin name. Any
// mismatch is reported as a warning (server still starts). Requires
// plugin discovery: the server runs it at startup after Discover, and
// 'wtmcpctl profile check' runs it when --with-plugins is passed.
func ValidatePluginRefs(loaded *config.ProfileLoadResult, mgr PluginLister) []config.ProfileLoadError {
	if loaded == nil || mgr == nil {
		return nil
	}
	known := make(map[string]bool)
	for name := range mgr.Manifests() {
		known[name] = true
	}

	var errs []config.ProfileLoadError
	for _, name := range slices.Sorted(maps.Keys(loaded.Definitions)) {
		def := loaded.Definitions[name]
		src := loaded.DefSource[name]
		forEachAllowDeny(def, func(kind, p string, _ []string) {
			if p == "*" || known[p] {
				return
			}
			msg := fmt.Sprintf("profile %q: %s references unknown plugin %q", name, kind, p)
			if suggestion := closestPlugin(p, known); suggestion != "" {
				msg += fmt.Sprintf(" (did you mean %q?)", suggestion)
			}
			errs = append(errs, config.ProfileLoadError{File: src, Message: msg, Fatal: false})
		})
	}
	return errs
}

// closestPlugin returns the known plugin name within edit distance 2 of
// target, or "" if none is close enough. Used for "did you mean" hints.
func closestPlugin(target string, known map[string]bool) string {
	best := ""
	bestDist := 3 // only suggest within distance <= 2
	for _, name := range slices.Sorted(maps.Keys(known)) {
		d := levenshtein(target, name)
		if d < bestDist {
			bestDist = d
			best = name
		}
	}
	return best
}

// levenshtein computes the edit distance between two strings.
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min3(curr[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}
