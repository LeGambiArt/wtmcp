package server

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/LeGambiArt/wtmcp/internal/plugin"
)

// Search bounds.
const (
	maxQueryLen    = 500
	maxQueryTerms  = 10
	maxResultsCap  = 50
	defaultResults = 10
)

// ToolEntry is a searchable record for one plugin tool.
// Contains only safe-to-expose fields — no manifest pointer,
// no resolved config, no credentials.
type ToolEntry struct {
	Name        string
	Plugin      string
	Description string
	Access      string
	Visibility  string
	ParamNames  []string
	Def         plugin.ToolDef // safe: contains only YAML-level schema
	Disabled    bool
	// Cold marks entries of a not-yet-started lazy plugin: the
	// category summary appends a ", cold" label so the model knows
	// the first call starts the plugin (possibly a vault unlock).
	Cold bool
}

// searchResult is the safe subset returned to callers via JSON.
type searchResult struct {
	Name        string         `json:"name"`
	Plugin      string         `json:"plugin"`
	Description string         `json:"description"`
	Access      string         `json:"access"`
	Params      map[string]any `json:"params"`
}

// toSearchResult converts a ToolEntry to a safe serializable form.
func (e ToolEntry) toSearchResult() searchResult {
	return searchResult{
		Name:        e.Name,
		Plugin:      e.Plugin,
		Description: e.Description,
		Access:      e.Access,
		Params:      e.Def.ParamsSchema(),
	}
}

// ToolIndex holds all plugin tools for keyword search.
type ToolIndex struct {
	mu       sync.RWMutex
	entries  []ToolEntry
	readOnly bool
}

// NewToolIndex builds the index from loaded plugin manifests.
// When readOnly is true, write-access tools are excluded.
func NewToolIndex(mgr *plugin.Manager, readOnly bool) *ToolIndex {
	idx := &ToolIndex{readOnly: readOnly}
	idx.entries = buildEntries(mgr, readOnly)
	return idx
}

// Rebuild replaces all index entries by re-scanning the manager's
// loaded plugins. Thread-safe.
func (idx *ToolIndex) Rebuild(mgr *plugin.Manager) {
	newEntries := buildEntries(mgr, idx.readOnly)
	idx.mu.Lock()
	idx.entries = newEntries
	idx.mu.Unlock()
}

// Search finds tools matching query terms. Supports optional plugin
// filter. Query is capped at maxQueryLen characters and maxQueryTerms
// terms. maxResults is clamped to [1, maxResultsCap].
func (idx *ToolIndex) Search(query, pluginFilter string, limit int, excludeWrite bool) []ToolEntry {
	return idx.SearchFunc(query, pluginFilter, limit, excludeWrite, nil)
}

// SearchFunc is Search with an extra keep predicate (nil keeps every
// entry). keep runs before scoring and the limit clamp, so entries it
// rejects never take a result slot from entries it accepts.
func (idx *ToolIndex) SearchFunc(query, pluginFilter string, limit int, excludeWrite bool, keep func(ToolEntry) bool) []ToolEntry {
	if len(query) > maxQueryLen {
		query = truncateUTF8(query, maxQueryLen)
	}

	terms := strings.Fields(strings.ToLower(query))
	if len(terms) > maxQueryTerms {
		terms = terms[:maxQueryTerms]
	}

	if limit <= 0 {
		limit = defaultResults
	}
	if limit > maxResultsCap {
		limit = maxResultsCap
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if len(terms) == 0 && pluginFilter == "" {
		return nil
	}

	type scored struct {
		entry ToolEntry
		score int
	}

	var results []scored
	for _, entry := range idx.entries {
		if pluginFilter != "" && entry.Plugin != pluginFilter {
			continue
		}
		if excludeWrite && entry.Access != "read" {
			continue
		}
		if keep != nil && !keep(entry) {
			continue
		}

		score := 0
		if len(terms) == 0 {
			// Plugin-only filter: include all tools from plugin.
			score = 1
		} else {
			nameLower := strings.ToLower(entry.Name)
			descLower := strings.ToLower(entry.Description)
			pluginLower := strings.ToLower(entry.Plugin)

			for _, term := range terms {
				if nameLower == term {
					score += 100
				} else if strings.Contains(nameLower, term) {
					score += 40
				}

				if strings.Contains(pluginLower, term) {
					score += 20
				}

				if strings.Contains(descLower, term) {
					score += 10
				}

				for _, p := range entry.ParamNames {
					if strings.Contains(strings.ToLower(p), term) {
						score += 5
						break
					}
				}
			}
		}

		if score > 0 {
			results = append(results, scored{entry: entry, score: score})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].score > results[j].score
	})

	if len(results) > limit {
		results = results[:limit]
	}

	entries := make([]ToolEntry, len(results))
	for i, r := range results {
		entries[i] = r.entry
	}
	return entries
}

// Get returns a single tool entry by exact name.
func (idx *ToolIndex) Get(name string) (ToolEntry, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	for _, entry := range idx.entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return ToolEntry{}, false
}

// CategorySummary returns a compact per-plugin summary string for
// embedding in the tool_search description.
func (idx *ToolIndex) CategorySummary() string {
	return idx.CategorySummaryFunc(nil)
}

// CategorySummaryFunc is CategorySummary restricted to the entries keep
// accepts (nil keeps every entry). A plugin with no accepted entry is
// left out, so the summary reveals neither its name nor its tool count.
func (idx *ToolIndex) CategorySummaryFunc(keep func(ToolEntry) bool) string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	plugins := make(map[string][]string)
	var pluginOrder []string
	for _, entry := range idx.entries {
		if keep != nil && !keep(entry) {
			continue
		}
		if _, seen := plugins[entry.Plugin]; !seen {
			pluginOrder = append(pluginOrder, entry.Plugin)
		}
		plugins[entry.Plugin] = append(plugins[entry.Plugin], entry.Name)
	}

	// Track which plugins are disabled or cold (any tool marking
	// the plugin carries it to the whole plugin's label).
	disabledPlugins := make(map[string]bool)
	coldPlugins := make(map[string]bool)
	for _, entry := range idx.entries {
		if entry.Disabled && (keep == nil || keep(entry)) {
			disabledPlugins[entry.Plugin] = true
		}
		if entry.Cold {
			coldPlugins[entry.Plugin] = true
		}
	}

	var sb strings.Builder
	for _, p := range pluginOrder {
		tools := plugins[p]
		examples := tools
		if len(examples) > 3 {
			examples = examples[:3]
		}
		label := fmt.Sprintf("%d tools", len(tools))
		if disabledPlugins[p] {
			label += ", disabled"
		}
		if coldPlugins[p] {
			label += ", cold — first call starts the plugin (may require the vault unlock)"
		}
		fmt.Fprintf(&sb, "- %s (%s): %s",
			p, label, strings.Join(examples, ", "))
		if len(tools) > 3 {
			sb.WriteString(", ...")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// buildEntries creates index entries from loaded, disabled, and
// cold plugin manifests. Cold plugins (lazy start, not yet
// started) are indexed from their manifests so tool_search can
// find their deferred tools — their tools are callable (the
// dispatch layer cold-starts on first use), so searchability must
// not lag behind. When readOnly is true, write-access tools are
// excluded from the index.
func buildEntries(mgr *plugin.Manager, readOnly bool) []ToolEntry {
	loaded := mgr.LoadedPlugins()
	loadedSet := make(map[string]bool, len(loaded))
	for _, name := range loaded {
		loadedSet[name] = true
	}

	disabled := mgr.DisabledPlugins()

	var entries []ToolEntry
	for _, manifest := range mgr.Manifests() {
		_, isDisabled := disabled[manifest.Name]
		isCold := !loadedSet[manifest.Name] && !isDisabled && mgr.IsCold(manifest.Name)
		if !loadedSet[manifest.Name] && !isDisabled && !isCold {
			continue
		}

		for _, tool := range manifest.Tools {
			// The index must apply the SAME manifest-local eligibility
			// checks as tool registration: a tool skipped at
			// registration (schema construction/compilation) must not
			// be advertised by tool_search, or the model calls a name
			// tools/call cannot serve.
			if _, ok, err := checkToolEligible(tool, false, readOnly); !ok {
				_ = err // the registration path logs the reason
				continue
			}

			paramNames := make([]string, 0, len(tool.Params))
			for name := range tool.Params {
				paramNames = append(paramNames, name)
			}
			sort.Strings(paramNames)

			desc := tool.Description
			if manifest.IsUserPlugin {
				desc = "[user plugin] " + desc
			}
			entry := ToolEntry{
				Name:        tool.Name,
				Plugin:      manifest.Name,
				Description: desc,
				Access:      tool.Access,
				Visibility:  tool.Visibility,
				ParamNames:  paramNames,
				Def:         tool,
			}
			if isDisabled {
				entry.Disabled = true
			}
			if isCold {
				entry.Cold = true
			}
			entries = append(entries, entry)
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Plugin != entries[j].Plugin {
			return entries[i].Plugin < entries[j].Plugin
		}
		return entries[i].Name < entries[j].Name
	})

	return entries
}
