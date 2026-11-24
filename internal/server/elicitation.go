// Elicitation confirmation-message formatting.
//
// This file renders the parameter summary shown to a human approver
// before a write-tool call executes. The message must be bounded by
// absolute caps regardless of input shape, and the approver must see
// a faithful rendering of what will execute.

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// maxElicitParamLen is the byte budget for content fields in
// elicitation confirmation messages. Routing scalars and scalar
// arrays are never truncated mid-value; absolute caps bound the
// whole message regardless of input size.
const maxElicitParamLen = 1000

// maxElicitMetaParamsBytes caps the size of the structured parameters
// attachment on elicitation requests. Beyond it the attachment is
// omitted and the bounded message summary remains the only payload.
const maxElicitMetaParamsBytes = 1 << 20

// Caps that bound the confirmation message regardless of input size.
// The routing byte cap sits far above any legitimate routing value;
// the field, item, and key caps bound output height and width; the
// content and message caps bound the sections in aggregate so no
// input shape — item count, key count, or key size — can inflate the
// message. maxElicitMessageBytes is the absolute ceiling enforced at
// the formatElicitParams exit; the rest keep legitimate messages far
// below it.
const (
	maxElicitRoutingBytes = 6 << 10 // routing section absolute byte cap
	maxElicitFields       = 50      // routing fields rendered before eliding
	maxElicitRoutingItems = 50      // scalar-array items rendered before summarizing
	// The item/key caps apply to the degraded one-line rendering;
	// compact arrays that fit the byte budget render in full.
	maxElicitContentItems  = 16       // items rendered before summarizing
	maxElicitContentFields = 50       // content fields rendered before eliding
	maxElicitContentBytes  = 6 << 10  // content section aggregate byte cap
	maxElicitMessageBytes  = 16 << 10 // absolute ceiling on the whole message
	// Each top-level elision note rides outside the section caps and
	// has its own escaped-space budget: routing 6 KiB + content 6 KiB
	// + two 1.5 KiB notes + framing/footer stays under 16 KiB.
	elicitNoteCapBytes  = 1536 // per-note budget, escaped space
	elicitGistFloor     = 60   // minimum gist budget for one rendered item
	elicitGistString    = 80   // strings longer than this are gistened, not shown
	elicitItemScalars   = 256  // scalar subfield bytes rendered per item
	elicitItemKeys      = 16   // keys rendered per item before eliding
	elicitKeyLen        = 64   // max escaped bytes per rendered key name
	maxElicitObjectKeys = 64   // flat-object keys rendered before blocking
	// Up to this many trailing items may overshoot the field budget
	// by one bounded line each, so a review that is a few lines over
	// the per-field share renders in full instead of blocking.
	elicitTrailingItems = 3
	// Raw-size bounds on work done before the render budgets apply.
	// The params cap is checked before scrubbing; the per-value cap
	// keeps array/object materialization bounded on stdio, which has
	// no transport body limit.
	maxElicitParamsBytes      = 4 << 20 // whole tool-call params
	maxElicitMaterializeBytes = 1 << 20 // one array/object/item raw value
)

// contentFields are parameter names treated as free-text content.
// Composite values (objects, or arrays carrying objects) are content
// by shape regardless of name; everything else is routing data.
var contentFields = map[string]bool{
	"body":        true,
	"content":     true,
	"message":     true,
	"description": true,
}

// formatElicitParams formats tool parameters for the confirmation
// prompt. The approver must see who/where in full — routing scalars
// and scalar arrays (address lists) are never truncated mid-value —
// and what in bounded gist form, with item counts and byte totals
// visible in every degradation path. Composite values (objects,
// arrays carrying objects) and free-text names share the content
// budget, bounded in aggregate and in field count; absolute caps
// bound the message for any input shape.
// formatElicitParams is the display-only entry point: it renders
// the confirmation message without the completeness verdict. The
// gate uses formatElicitParamsChecked, which also reports whether
// every value that executes was actually rendered.
func formatElicitParams(data json.RawMessage, maxLen int, declared map[string]bool, itemDeclared ...map[string]map[string]bool) string {
	msg, _ := formatElicitParamsChecked(data, maxLen, declared, itemDeclared...)
	return msg
}

// formatElicitParamsChecked renders the confirmation message and
// reports whether the approver can see every value that executes.
// complete=false means a routing or content value had to be elided
// (or the message hit its absolute ceiling): the caller must block
// the write instead of showing a prompt that hides part of the call.
// Every key is protected: Go's encoding/json folds case- and
// Unicode-variant names into declared fields ("DESCRIPTION",
// "deſcription") and Python handlers forward whole item dicts, so
// undeclared extras execute just as declared keys do and must not
// elide silently. Declared maps are used for ordering only —
// declared keys render first — never for protection.
func formatElicitParamsChecked(data json.RawMessage, maxLen int, declared map[string]bool, itemDeclared ...map[string]map[string]bool) (string, bool) {
	if len(data) > maxElicitParamsBytes {
		return finalizeElicitMessage(fmt.Sprintf(
			"{\n  [parameters too large: %d bytes, limit %d]\n}",
			len(data), maxElicitParamsBytes)), false
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(data, &params); err != nil {
		return finalizeElicitMessage(truncateJSON(data, maxLen)), false
	}
	if len(params) == 0 {
		return "{}", true
	}
	items := map[string]map[string]bool{}
	if len(itemDeclared) > 0 && itemDeclared[0] != nil {
		items = itemDeclared[0]
	}
	schemaLess := len(declared) == 0

	parsedArrays := map[string][]json.RawMessage{}
	scalarArrays := map[string]bool{}
	largeArrays := map[string]bool{}
	var routingDeclared, routingExtras, contentDeclared, contentExtras []string
	hasDryRun := false
	hoistDryRun := schemaLess
	for k := range params {
		raw := params[k]
		content := false
		if jsonValueKind(raw) == "array" {
			if len(raw) > maxElicitMaterializeBytes {
				// Parsing a huge array into per-item RawMessages costs
				// tens to hundreds of MB; block it before the decode.
				largeArrays[k] = true
				content = true
			} else {
				arr, scalar := parseArrayItems(raw)
				parsedArrays[k] = arr
				scalarArrays[k] = scalar
				content = contentFields[k] || !scalar
			}
		} else {
			content = isContentField(k, raw)
		}
		switch {
		case k == "dry_run":
			hasDryRun = true
			isBool := jsonValueKind(raw) == "scalar" &&
				(string(raw) == "true" || string(raw) == "false")
			if isBool && (schemaLess || declared[k]) {
				hoistDryRun = true
			} else {
				// A non-boolean dry_run is attacker-shaped padding,
				// not the boolean preview flag. It renders after the
				// declared targets; if it elides, the write blocks.
				hoistDryRun = false
				routingExtras = append(routingExtras, k)
			}
		case declared[k] && content:
			contentDeclared = append(contentDeclared, k)
		case declared[k]:
			routingDeclared = append(routingDeclared, k)
		case content:
			contentExtras = append(contentExtras, k)
		default:
			routingExtras = append(routingExtras, k)
		}
	}
	sort.Strings(routingDeclared)
	sort.Strings(routingExtras)
	sort.Strings(contentDeclared)
	sort.Strings(contentExtras)
	routingKeys := slices.Concat(routingDeclared, routingExtras)
	cKeys := slices.Concat(contentDeclared, contentExtras)

	ordered := make([]string, 0, len(routingKeys)+1)
	if hasDryRun && hoistDryRun {
		ordered = append(ordered, "dry_run")
	}
	ordered = append(ordered, routingKeys...)

	complete := true
	var lines []string
	routingBytes := 0
	renderedFields := 0
	routingElided := newElidedSet()
	for _, k := range ordered {
		if renderedFields >= maxElicitFields {
			routingElided.add(k, params[k])
			continue
		}
		// The key prefix is framing: budget it up front so a byte-heavy
		// list can still render partially inside the remaining cap.
		prefix := len(fmt.Sprintf("  %s: ", renderKeyFull(k)))
		raw := params[k]
		if largeArrays[k] {
			routingElided.add(k, raw)
			continue
		}
		items, scalarArray := parsedArrays[k], scalarArrays[k]
		// Pre-check: elide without rendering when the pretty form
		// cannot fit — identical arithmetic to the post-render cap
		// check below, evaluated before the allocation, so a
		// render-then-discard of a multi-megabyte value never
		// happens. Scalar arrays are exempt: their renderer degrades
		// to bounded first-N partial renders, so a raw-length
		// pre-check would convert visible partials into elisions with
		// no allocation win.
		if !scalarArray && prefix+predictIndentLen(string(raw), "  ") > maxElicitRoutingBytes-routingBytes {
			routingElided.add(k, raw)
			continue
		}
		value, rendered := formatRoutingValueChecked(raw, maxElicitRoutingBytes-routingBytes-prefix, items, scalarArray)
		if !rendered {
			complete = false
		}
		line := fmt.Sprintf("  %s: %s", renderKeyFull(k), value)
		// Charge the escaped length: finalizeElicitMessage expands
		// invisible controls up to 6x after this accounting, so a
		// pre-escape charge let a few KB of raw DEL render inside the
		// cap and then blow past the message ceiling, erasing the
		// tail. Budgeting the escaped form keeps the final pass
		// idempotent against the accounting; the stored line stays
		// pre-escape until finalize.
		escaped := predictEscapedLen(line)
		if routingBytes+escaped > maxElicitRoutingBytes {
			routingElided.add(k, raw)
			continue
		}
		lines = append(lines, line)
		routingBytes += escaped
		renderedFields++
	}
	if routingElided.count > 0 {
		// Every elided key executes: the write must block.
		complete = false
		note, _ := renderElisionNote("routing", routingElided, elicitNoteCapBytes)
		lines = append(lines, note)
	}

	// The content budget comes from maxLen alone: a padded routing
	// field must not be able to hide composite content behind markers.
	// The section is bounded in aggregate (maxElicitContentBytes) and
	// in field count (maxElicitContentFields), in ESCAPED space: the
	// escape pass expands invisible controls up to 6x, so every
	// charge and cap below counts the length the line will occupy
	// after finalizeElicitMessage, not its pre-escape size. Neither
	// key count nor key size can inflate it, and no field's rendered
	// form can push the section past its cap.
	perField := 0
	// The budget splits across the DECLARED content keys first:
	// extras render after them at the same per-field share and get
	// whatever the aggregate cap leaves. Counting undeclared extras
	// in the divisor let 49 empty {} keys shrink a declared body's
	// share 50x while rendering almost nothing; when no declared
	// content key exists the extras carry the whole budget. The
	// divisor still counts at most the fields that can render —
	// only maxElicitContentFields ever do — and is floored at one
	// byte when there is any budget at all.
	n := len(contentDeclared)
	if n == 0 {
		n = len(contentExtras)
	}
	if n > 0 {
		if n > maxElicitContentFields {
			n = maxElicitContentFields
		}
		perField = maxLen / n
	}
	if maxLen > 0 && perField < 1 {
		perField = 1
	}
	contentBytes := 0
	renderedContent := 0
	contentElided := newElidedSet()
	for _, k := range cKeys {
		raw := params[k]
		if largeArrays[k] {
			contentElided.add(k, raw)
			continue
		}
		if renderedContent >= maxElicitContentFields || contentBytes >= maxElicitContentBytes {
			contentElided.add(k, raw)
			continue
		}
		budget := perField
		if jsonValueKind(raw) != "scalar" {
			// Structured content (arrays, objects) may use up to twice
			// its per-field share when the aggregate section has room,
			// so a review that is a few item lines over its share
			// renders in full instead of blocking. Free-text fields
			// keep their per-field truncation; the attachment carries
			// the full value.
			boosted := 2*perField - 64
			if boosted > maxElicitContentBytes {
				boosted = maxElicitContentBytes
			}
			if boosted > budget {
				budget = boosted
			}
		}
		if rem := maxElicitContentBytes - contentBytes; rem < budget {
			budget = rem
		}
		var value string
		switch jsonValueKind(raw) {
		case "array":
			var rendered bool
			value, rendered = formatContentArrayChecked(raw, budget, items[k], parsedArrays[k])
			if !rendered {
				complete = false
			}
		case "object":
			var rendered bool
			value, rendered = renderItemLineChecked(raw, budget, nil, true)
			if !rendered {
				complete = false
			}
		default:
			value = renderContentValue(raw, budget)
		}
		line := fmt.Sprintf("  %s: %s", renderKeyFull(k), value)
		// Pre-check in escaped space: elide a content value whose
		// rendered form cannot fit the remaining cap, mirroring the
		// routing loop. Charging only (no pre-check) left the content
		// twin of the escape-expansion bug alive: a DEL-heavy value
		// rendered inside the cap, expanded 6x at the escape pass, and
		// the overshoot pushed the whole message past the ceiling.
		escaped := predictEscapedLen(line)
		overSection := contentBytes+escaped > maxElicitContentBytes
		if overSection {
			// A value must not vanish silently. Render a bounded
			// fallback with a truncation marker and mark the message
			// incomplete so the write is blocked; the marker tells the
			// approver why the prompt is short.
			complete = false
			fallback := renderContentValue(raw, budget)
			line = fmt.Sprintf("  %s: %s", renderKeyFull(k), fallback)
			escaped = predictEscapedLen(line)
			if contentBytes+escaped > maxElicitContentBytes {
				contentElided.add(k, raw)
				continue
			}
		}
		lines = append(lines, line)
		contentBytes += escaped
		renderedContent++
	}
	if contentElided.count > 0 {
		// Every elided key executes: the write must block.
		complete = false
		note, _ := renderElisionNote("content", contentElided, elicitNoteCapBytes)
		lines = append(lines, note)
	}

	var buf bytes.Buffer
	buf.WriteString("{\n")
	for i, line := range lines {
		if i > 0 {
			buf.WriteString(",\n")
		}
		buf.WriteString(line)
	}
	buf.WriteString("\n}")
	msg, cut := finalizeElicitMessageChecked(buf.String())
	if cut {
		complete = false
	}
	return msg, complete
}

// elidedSet collects elided keys for an elision note. Every key
// executes, so every name must be shown in the note — or, when the
// note budget cannot hold them all, the write is blocked by the
// caller and the note degrades to a bounded prefix with a count.
// Keys are stored raw and escaped lazily: the note displays at most
// ~150 names, and marshaling every elided key up front made a
// 50k-key padding object pay a full render pass per invisible key.
type elidedSet struct {
	keys  []string
	count int
	bytes int
}

func newElidedSet() *elidedSet { return &elidedSet{} }

func (e *elidedSet) add(k string, raw json.RawMessage) {
	e.count++
	e.bytes += len(raw)
	e.keys = append(e.keys, k)
}

// renderElisionNote renders an elision note bounded to capBytes of
// escaped text. Every name must be shown: a readable per-name share
// is tried first, and when the names cannot fit the note degrades to
// a bounded prefix with an explicit "[+N not named]" count. The bool
// reports whether all names fit readably (8 bytes minimum) — false
// means the caller must treat the message as incomplete. (Since the
// gate blocks on any elision, a false return is belt-and-braces: the
// elision itself already blocks.)
func renderElisionNote(kind string, e *elidedSet, capBytes int) (string, bool) {
	prefix := ""
	suffix := ""
	switch kind {
	case "routing":
		prefix = fmt.Sprintf("  … +%d more parameters", e.count)
		suffix = fmt.Sprintf(", +%d bytes of routing data not shown", e.bytes)
	case "content":
		prefix = fmt.Sprintf("  … +%d more content fields", e.count)
		suffix = fmt.Sprintf(" [%d bytes total]", e.bytes)
	default:
		panic("unknown elision note kind")
	}
	// Fixed cost: prefix, suffix, and the parentheses around names.
	fixed := predictEscapedLen(prefix) + predictEscapedLen(suffix) + 2
	names := e.keys
	// Every elided key executes, so every name must be shown. Try a
	// readable per-name share of the note budget; if the names cannot
	// fit, the note degrades to a bounded prefix with a count and the
	// caller marks the message incomplete.
	total := len(names)
	perName := 0
	if total > 0 {
		perName = (capBytes - fixed - 2*(total-1)) / total
	}
	if perName >= 8 {
		rendered := make([]string, total)
		used := 0
		for i, n := range names {
			rendered[i] = truncateEscapedName(renderKey(n), perName)
			used += predictEscapedLen(rendered[i])
		}
		nameBytes := used
		if len(rendered) > 1 {
			nameBytes += 2 * (len(rendered) - 1)
		}
		if fixed+nameBytes <= capBytes {
			note := prefix
			if len(rendered) > 0 {
				note += " (" + strings.Join(rendered, ", ") + ")"
			}
			note += suffix
			return note, true
		}
	}
	// The names cannot fit readably even alone. Emit a bounded note
	// with a readable prefix of them and an explicit not-named count;
	// the write is blocked by the caller, so the note is context,
	// not a complete record.
	maxNamed := (capBytes - fixed - 32) / 10
	if maxNamed < 1 {
		maxNamed = 1
	}
	renderNames := names
	if len(renderNames) > maxNamed {
		renderNames = renderNames[:maxNamed]
	}
	notNamed := len(names) - len(renderNames)
	rendered := make([]string, len(renderNames))
	for i, n := range renderNames {
		rendered[i] = truncateEscapedName(renderKey(n), 8)
	}
	note := prefix
	if len(rendered) > 0 {
		note += " (" + strings.Join(rendered, ", ")
		if notNamed > 0 {
			note += fmt.Sprintf(", +%d not named", notNamed)
		}
		note += ")"
	} else if notNamed > 0 {
		note += fmt.Sprintf(" (+%d not named)", notNamed)
	}
	note += suffix
	return note, false
}

// finalizeElicitMessage is the single exit point for the
// confirmation message: it replaces invalid UTF-8 (raw bytes can
// survive inside JSON string literals), escapes invisible control
// characters in place — marking the replacement so the approver sees
// which value differs from what executes — and enforces the absolute
// output ceiling with the footer reserved inside it.
func finalizeElicitMessage(msg string) string {
	out, _ := finalizeElicitMessageChecked(msg)
	return out
}

// finalizeElicitMessageChecked is the checked form of
// finalizeElicitMessage: cut reports whether the absolute ceiling
// removed any part of the message.
func finalizeElicitMessageChecked(msg string) (string, bool) {
	msg = strings.ToValidUTF8(msg, string(utf8.RuneError))
	msg, escaped := escapeInvisibleControls(msg)
	footer := ""
	if escaped > 0 {
		footer = fmt.Sprintf("\n[%d invisible characters escaped]", escaped)
	}
	return boundMessageChecked(msg, footer)
}

// elicitToolNameLen bounds the rendered tool name in the
// confirmation header. Manifest validation caps tool names at 127
// ASCII bytes (toolNamePattern), so the cap only ever cuts an
// unvalidated registration. The cut is marked so a truncated name is
// distinguishable from an untruncated one; distinct names sharing
// the first 128 escaped bytes still render identically.
const elicitToolNameLen = 128

// formatElicitToolName renders the tool name for the confirmation
// header. It escapes C0 controls (CR/LF/ESC/tab) in addition to the
// invisible-control policy: manifest validation rejects them, but
// this path is also reachable for unvalidated registrations, and a
// raw newline would forge header lines. The C0 union is local to the
// header — the message body escapes through JSON marshaling and must
// keep its structural newlines. Truncation happens at complete
// escape boundaries so a cut cannot leave a partial \uXXXX sequence.
func formatElicitToolName(name string) string {
	name = strings.ToValidUTF8(name, string(utf8.RuneError))
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if r < 0x20 || isInvisibleControl(r) {
			writeEscapeRune(&b, r)
			continue
		}
		b.WriteRune(r)
	}
	escaped := b.String()
	if len(escaped) <= elicitToolNameLen {
		return escaped
	}
	return truncateToolName(escaped, elicitToolNameLen) + "…"
}

// truncateToolName cuts escaped tool-name text to at most maxLen
// bytes without splitting a \uXXXX escape (or a surrogate pair) and
// without splitting a UTF-8 rune.
func truncateToolName(s string, maxLen int) string {
	n := 0
	cut := 0
	for i := 0; i < len(s); {
		width := 0
		if s[i] == '\\' && i+6 <= len(s) && s[i+1] == 'u' {
			width = 6
			if i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
				width = 12
			}
		} else {
			_, size := utf8.DecodeRuneInString(s[i:])
			width = size
		}
		if n+width > maxLen {
			break
		}
		n += width
		i += width
		cut = i
	}
	return s[:cut]
}

// boundMessage enforces the absolute output ceiling with the
// invisible-character footer reserved inside it. The per-section
// caps keep legitimate messages far below it; this is the backstop
// that bounds the message even if a section cap regresses. The
// footer count is captured over the full pre-cut message — after
// the strip pass there is nothing left to count, so the count
// always describes the message before bounding, never the shown
// text. The cut lands on the last complete line so values are not
// split mid-token, the truncation marker reports the pre-cut
// body+footer total, and the footer is appended after the marker so
// it can never be a cut candidate.
func boundMessage(msg, footer string) string {
	out, _ := boundMessageChecked(msg, footer)
	return out
}

// boundMessageChecked is the checked form of boundMessage: cut
// reports whether the ceiling removed any part of the message.
func boundMessageChecked(msg, footer string) (string, bool) {
	if len(msg)+len(footer) <= maxElicitMessageBytes {
		return msg + footer, false
	}
	total := len(msg) + len(footer)
	marker := fmt.Sprintf("[message truncated, %d bytes total]", total)
	room := maxElicitMessageBytes - len(marker) - len(footer)
	cut := truncateUTF8(msg, room)
	if room > 0 {
		if idx := strings.LastIndexByte(cut, '\n'); idx >= 0 {
			cut = cut[:idx+1]
		}
	}
	return cut + marker + footer, true
}

// renderKey renders a key name for the confirmation message: escaped
// and truncated to elicitKeyLen bytes of the escaped form. Escaped
// output contains no newline, so a key can never forge parameter
// lines or markers, and truncation bounds the rendered size of
// arbitrary key names.
func renderKey(k string) string {
	escaped := marshalString(k)
	if predictEscapedLen(escaped) <= elicitKeyLen {
		return escaped
	}
	// Truncate the escaped form in escaped space: a key carrying
	// raw DEL/C1/Cf expands up to 6x at the escape pass, so a
	// pre-escape 64-byte cut could render as 384 bytes and let a
	// handful of key names consume the whole item budget.
	return truncateEscapedName(escaped, elicitKeyLen)
}

// renderKeyFull renders a key for a rendered line without the
// elision-note length cap. Executing keys must be shown in full so
// two distinct keys cannot render identically; a key that does not
// fit its line is elided (and blocks) instead.
func renderKeyFull(k string) string {
	return marshalString(k)
}

// jsonValueKind classifies a raw JSON value by its first
// non-whitespace byte.
func jsonValueKind(raw json.RawMessage) string {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 {
		return "scalar"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	}
	return "scalar"
}

// scalarArrayItems reports whether raw is a JSON array whose items
// are all scalars, returning the parsed items. Such arrays carry
// routing data (address lists) and are rendered in full, never
// truncated mid-element. The parsed items flow to the renderer so a
// scalar array is decoded once per message, not once per layer that
// classifies it.
func scalarArrayItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	if jsonValueKind(raw) != "array" {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false
	}
	for _, item := range items {
		switch jsonValueKind(item) {
		case "object", "array":
			return nil, false
		}
	}
	return items, true
}

// parseArrayItems decodes raw once and reports whether every item is
// a scalar. The decoded items are shared with the renderer so a
// multi-megabyte array is not parsed once for classification and
// again for rendering.
func parseArrayItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false
	}
	scalar := true
	for _, item := range items {
		switch jsonValueKind(item) {
		case "object", "array":
			scalar = false
		}
	}
	return items, scalar
}

// isScalarArray reports whether raw is a JSON array whose items are
// all scalars.
func isScalarArray(raw json.RawMessage) bool {
	_, ok := scalarArrayItems(raw)
	return ok
}

// isContentField reports whether a parameter renders in the budgeted
// content section: free-text names, and composite values (objects, or
// arrays carrying objects).
func isContentField(name string, raw json.RawMessage) bool {
	if contentFields[name] {
		return true
	}
	kind := jsonValueKind(raw)
	if kind == "object" {
		return true
	}
	return kind == "array" && !isScalarArray(raw)
}

// formatRoutingValue renders a routing value in full. Scalar arrays
// render one item per line, capped by item count and the remaining
// routing budget — which the renderer budgets against its own
// framing (brackets, header, more-items marker) so a byte-heavy list
// degrades to first-N-items instead of failing the caller's cap
// check and rendering nothing at all.
func formatRoutingValue(raw json.RawMessage, budget int, items []json.RawMessage, scalarArray bool) string {
	out, _ := formatRoutingValueChecked(raw, budget, items, scalarArray)
	return out
}

// formatRoutingValueChecked renders a routing value in full and
// reports whether every item that executes was rendered. Scalar
// arrays degrade to a bounded first-N rendering; when protect is
// set, any unrendered item makes the message incomplete because the
// missing recipients still execute.
func formatRoutingValueChecked(raw json.RawMessage, budget int, items []json.RawMessage, scalarArray bool) (string, bool) {
	if !scalarArray {
		return indentValue(raw, "  "), true
	}
	if items == nil {
		// An unparseable array must not display as an empty one: the
		// approver would see "[]" while the contents are unknown, so
		// the write is blocked.
		return fmt.Sprintf("[unparseable array, %d bytes total]", len(raw)), false
	}
	if len(items) == 0 {
		return "[]", true
	}
	header := fmt.Sprintf(" [%d items, %d bytes total]", len(items), len(raw))
	// Framing reserved out of the item budget: closing bracket and
	// header are always rendered; the more-items marker appears when
	// items are left over. The slack is generous, never tight.
	reserved := len(header) + 4 + 64
	rendered := 0
	acc := 0
	for i, item := range items {
		itemLen := predictEscapedLen(compactJSON(item)) + 8
		if i >= maxElicitRoutingItems || acc+itemLen+reserved > budget {
			break
		}
		acc += itemLen
		rendered++
	}
	rest := len(items) - rendered
	var b strings.Builder
	b.WriteString("[\n")
	for i := 0; i < rendered; i++ {
		b.WriteString("    ")
		b.WriteString(compactJSON(items[i]))
		if i < rendered-1 || rest > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	if rest > 0 {
		fmt.Fprintf(&b, "    … +%d more items [%d bytes total]\n", rest, len(raw))
	}
	b.WriteString("  ]")
	b.WriteString(header)
	return b.String(), rest == 0
}

// formatContentArray renders a composite array for the content
// section, bounded by budget. Items that fit render in full;
// otherwise each rendered item is a single line with scalar
// subfields in full and long strings as gists. Rendering stops at
// the item-count cap or once the budget is spent — a zero budget
// still shows the first item's one-liner rather than a bare marker,
// but a small positive budget can leave zero item lines when the
// reserved framing (more-items marker, closing, header) consumes
// it; the checked form then reports the array incomplete. Item
// count and byte totals appear in every degradation path.
// formatContentArrayChecked renders a composite array and reports
// whether every item that executes was rendered. Declared item keys
// (from the tool's item schema) render first inside each item;
// schema-less tools protect every key of every item.
func formatContentArrayChecked(raw json.RawMessage, budget int, declared map[string]bool, parsed ...[]json.RawMessage) (string, bool) {
	var items []json.RawMessage
	if len(parsed) > 0 {
		items = parsed[0]
	} else if err := json.Unmarshal(raw, &items); err != nil {
		return renderContentValue(raw, budget), false
	}
	header := fmt.Sprintf("[%d items, %d bytes total]", len(items), len(raw))
	if len(items) == 0 {
		return "[]", true
	}
	complete := true

	if budget > 0 {
		compactTotal := 0
		for _, item := range items {
			compactTotal += predictEscapedLen(compactJSON(item)) + 8
			if compactTotal > budget {
				break
			}
		}
		if compactTotal <= budget {
			var b strings.Builder
			b.WriteString("[")
			for i, item := range items {
				b.WriteString("\n    ")
				b.WriteString(compactJSON(item))
				if i < len(items)-1 {
					b.WriteString(",")
				}
			}
			b.WriteString("\n  ] ")
			b.WriteString(header)
			return b.String(), true
		}
	}

	// Line budget per item: the field budget split across the
	// item-count cap, floored at the gist floor. Items render
	// incrementally and stop once the budget is spent, so the field
	// overshoots its budget by at most one item line.
	lineBudget := elicitGistFloor
	if budget > 0 {
		// All-items-minimum: split the budget across every item so a
		// large review renders one bounded line per comment instead
		// of hiding the tail behind a first-N cap. If the minimum
		// cannot fit, the field is incomplete and the gate blocks.
		if b := budget / len(items); b > lineBudget {
			lineBudget = b
		}
	}
	closing := len("\n  ] ") + len(header)

	var b strings.Builder
	b.WriteString("[")
	rendered := 0
	total := 0
	for i, item := range items {
		remaining := len(items) - i
		rest := remaining - 1
		reserve := 0
		if rest > 0 {
			reserve = len(fmt.Sprintf("\n    … +%d more items [%d bytes total]", rest, len(raw)))
		}
		allowed := budget - total - reserve - closing
		if budget <= 0 {
			// Zero-budget callers still get one bounded item line.
			if i > 0 {
				break
			}
			allowed = elicitGistFloor
		} else if allowed < 1 {
			if remaining > elicitTrailingItems {
				break
			}
			// The last item may overshoot by one bounded line.
			allowed = 0
		}
		lb := lineBudget
		if lb > allowed {
			lb = allowed
		}
		line, itemComplete := renderItemLineChecked(item, lb, declared, false)
		lineEsc := predictEscapedLen(line)
		if lineEsc > allowed && budget > 0 {
			// The final item may overshoot by one bounded line so a
			// review that is a few bytes over the field budget still
			// renders in full instead of blocking on a marker.
			if rest > elicitTrailingItems || lineEsc > allowed+2*elicitGistFloor {
				break
			}
		}
		if !itemComplete {
			complete = false
		}
		if rendered > 0 {
			b.WriteString(",")
			total++ // comma
		}
		b.WriteString("\n    ")
		b.WriteString(line)
		total += len("\n    ") + lineEsc
		rendered++
	}
	rest := len(items) - rendered
	if rest > 0 {
		// Any unrendered item may carry a write target: the caller
		// must block rather than present a partial view as complete.
		complete = false
		fmt.Fprintf(&b, "\n    … +%d more items [%d bytes total]", rest, len(raw))
	}
	b.WriteString("\n  ] ")
	b.WriteString(header)
	return b.String(), complete
}

// renderContentValue renders a non-array content value: pretty when
// it fits the budget, truncated otherwise. Very large values skip
// pretty-printing and truncate the compact form directly.
func renderContentValue(raw json.RawMessage, perField int) string {
	if perField <= 0 {
		return fmt.Sprintf("[truncated, %d bytes total]", len(raw))
	}
	// When the pretty form cannot fit the field budget, truncate the
	// compact form directly: pretty-printing first cost a transient
	// proportional to the value's nesting depth (a 10 KB
	// deeply-nested value could allocate tens of MB before being
	// truncated to perField bytes), while the compact form is
	// bounded by the value's own length. Over-budget output differs
	// from the old pretty-prefix only in the truncated region's
	// formatting; fitting values are byte-identical. The bound is in
	// escaped space so a control-heavy value cannot render inside
	// the budget and then expand past it at the escape pass.
	if predictIndentLen(string(raw), "  ") > perField {
		compact := compactJSON(raw)
		if predictEscapedLen(compact) <= perField {
			return compact
		}
		return fmt.Sprintf("%s [truncated, %d bytes total]",
			truncateEscapedBounded(compact, perField), len(raw))
	}
	pretty := indentValue(raw, "  ")
	if predictEscapedLen(pretty) <= perField {
		return pretty
	}
	return fmt.Sprintf("%s [truncated, %d bytes total]",
		truncateEscapedBounded(pretty, perField), len(raw))
}

// renderItemLine renders one array item on a single line, bounded by
// lineBudget. Scalar subfields render in full up to elicitItemScalars
// (they carry the write target); long strings render as normalized
// gists drawing from a gist-only budget split across gist keys; keys
// beyond the per-item key cap or the budget collapse into a
// count-and-bytes marker that names the first and last dropped keys,
// so a dropped write-target subfield stays identifiable. Output is
// escaped JSON only — an item can never forge parameter lines with
// embedded newlines.

// elicitGistShareFloor is the minimum gist budget one long-string
// subfield receives when the item's line budget is split across
// gist keys. It keeps a share large enough for a gist marker even
// when the split would otherwise round it away; the caller charges
// actual rendered bytes, so the bounded overshoot cannot inflate the
// content section beyond its aggregate cap.
const elicitGistShareFloor = 16

// renderItemLine renders one array item for display tests. The
// gate path uses renderItemLineChecked, which also reports whether
// every executing value was rendered.
//
//nolint:unparam // display helper; the unit tests pin the line budget
func renderItemLine(item json.RawMessage, lineBudget int) string {
	out, _ := renderItemLineChecked(item, lineBudget, nil, false)
	return out
}

// renderItemLineChecked renders one array item on a single line.
// Declared item keys render first (scalars, then long-string gists),
// extras after them. Every key is protected: an item key can reach
// the handler (Go folds case/Unicode variants into declared fields;
// Python handlers forward whole dicts), so any key that cannot
// render sets complete=false and the caller blocks the write. In
// flat-map mode (object content) all short scalars render first and
// the key/scalar caps do not apply, because an arbitrary object's
// keys all execute. Output is escaped JSON only — an item can never
// forge parameter lines with embedded newlines.
func renderItemLineChecked(item json.RawMessage, lineBudget int, declared map[string]bool, flat bool) (string, bool) {
	if len(item) > maxElicitMaterializeBytes {
		return fmt.Sprintf("[item too large to render, %d bytes total]", len(item)), false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
		compact := compactJSON(item)
		if predictEscapedLen(compact) <= lineBudget {
			return compact, true
		}
		return gistCompactValue(item, lineBudget), false
	}
	complete := true
	var declaredScalar, declaredGist, extraScalar, extraGist []string
	longValues := map[string]string{}
	for k := range obj {
		// Decode each string once: the old isLongStringValue probe
		// unmarshaled the full value and gistStringValue unmarshaled
		// it again, so a multi-megabyte string was copied twice before
		// the first byte was bounded.
		isGist := false
		trimmed := bytes.TrimLeft(obj[k], " \t\r\n")
		if len(trimmed) > 0 && trimmed[0] == '"' {
			var sv string
			if json.Unmarshal(obj[k], &sv) == nil && len(sv) > elicitGistString {
				longValues[k] = sv
				isGist = true
			}
		}
		isDeclared := declared[k]
		switch {
		case isDeclared && isGist:
			declaredGist = append(declaredGist, k)
		case isDeclared:
			declaredScalar = append(declaredScalar, k)
		case isGist:
			extraGist = append(extraGist, k)
		default:
			extraScalar = append(extraScalar, k)
		}
	}
	sort.Strings(declaredScalar)
	sort.Strings(declaredGist)
	sort.Strings(extraScalar)
	sort.Strings(extraGist)

	// The gist pool splits across declared gist keys so extras cannot
	// starve a write target. The share is what remains of the line
	// budget after scalar parts, key framing, and the elision note:
	// charging the whole line budget per gist let a few scalar
	// subfields push the rendered line past its allowance. When an
	// item has no gist keys the share is unused, and the pre-pass
	// below is the dominant cost for scalar-heavy items (a 20k-key
	// item paid a full render pass per key for a one-line output),
	// so it only runs when a gist pool exists.
	scalarBytes := 0
	gistFraming := 0
	gistPool := len(declaredGist)
	if gistPool == 0 {
		gistPool = len(extraGist)
	}
	gistShare := 0
	if gistPool > 0 {
		for _, k := range declaredScalar {
			scalarBytes += predictEscapedLen(fmt.Sprintf("%s: %s", renderKeyFull(k), compactJSON(obj[k])))
		}
		for _, k := range extraScalar {
			scalarBytes += predictEscapedLen(fmt.Sprintf("%s: %s", renderKeyFull(k), compactJSON(obj[k])))
		}
		for _, k := range declaredGist {
			gistFraming += predictEscapedLen(renderKeyFull(k)) + 2
		}
		for _, k := range extraGist {
			gistFraming += predictEscapedLen(renderKeyFull(k)) + 2
		}
		gistShare = (lineBudget - scalarBytes - gistFraming - 64) / gistPool
		if gistShare < elicitGistShareFloor {
			gistShare = elicitGistShareFloor
		}
	}
	scalarBytes = 0

	var parts []string
	usedLine := 0
	gistUsed := 0
	gistIndex := 0
	elidedKeys := 0
	elidedBytes := 0
	var protectedElided []string
	elide := func(k string, v json.RawMessage) {
		elidedKeys++
		elidedBytes += len(v)
		complete = false
		protectedElided = append(protectedElided, k)
	}
	keys := make([]string, 0, len(obj))
	keys = append(keys, declaredScalar...)
	keys = append(keys, declaredGist...)
	keys = append(keys, extraScalar...)
	keys = append(keys, extraGist...)
	for _, k := range keys {
		v := obj[k]
		if flat && len(parts) >= maxElicitObjectKeys {
			elide(k, v)
			continue
		}
		if flat && usedLine > lineBudget {
			elide(k, v)
			continue
		}
		if !flat && len(parts) >= elicitItemKeys {
			elide(k, v)
			continue
		}
		if sv, isGist := longValues[k]; isGist {
			// Gists draw from their cumulative share of the split pool.
			// Only the preview is charged to the share — key framing
			// and the truncation marker are bounded per part and are
			// accounted at the item level, so charging them to the
			// share let one key overspend and starve the keys after it.
			// An elided key advances the share counter too, so its
			// untouched share redistributes forward instead of being
			// stranded.
			budget := gistShare*(gistIndex+1) - gistUsed
			if budget <= 0 && len(parts) > 0 {
				elide(k, v)
				gistIndex++
				continue
			}
			if budget < 0 {
				budget = 0
			}
			preview, truncated := gistDecodedStringValue(sv, len(v), budget)
			part := preview
			if truncated {
				part += " … [truncated]"
			}
			part = fmt.Sprintf("%s: %s", renderKeyFull(k), part)
			partLen := predictEscapedLen(part) + 2
			if usedLine+partLen > lineBudget {
				elide(k, v)
				gistIndex++
				continue
			}
			parts = append(parts, part)
			usedLine += partLen
			gistUsed += predictEscapedLen(preview)
			gistIndex++
			continue
		}
		// Scalar subfields keep their own allowance: they carry the
		// write target and render in full up to elicitItemScalars.
		// Once the allowance is spent the key elides into the note
		// rather than emitting an unbudgeted placeholder: a decoy
		// item whose overflow rendered a price list of "key: …"
		// entries could spend its line budget many times over and
		// push every later array item behind the more-items marker.
		part := fmt.Sprintf("%s: %s", renderKeyFull(k), compactJSON(v))
		partLen := predictEscapedLen(part) + 2
		if !flat && scalarBytes+predictEscapedLen(part) > elicitItemScalars {
			elide(k, v)
			continue
		}
		if usedLine+partLen > lineBudget {
			elide(k, v)
			continue
		}
		parts = append(parts, part)
		usedLine += partLen
		scalarBytes += predictEscapedLen(part)
	}
	out := "{" + strings.Join(parts, ", ")
	if elidedKeys > 0 {
		// Every elided key executes, so each is named (a dropped one
		// blocks the write); the count-and-bytes suffix bounds the
		// note against long filler key lists.
		note := fmt.Sprintf(" … +%d more keys", elidedKeys)
		if len(protectedElided) > 0 {
			shown := protectedElided
			extra := 0
			if len(shown) > elicitItemKeys {
				extra = len(shown) - elicitItemKeys
				shown = shown[:elicitItemKeys]
			}
			// Names escape lazily: only the ≤elicitItemKeys shown keys
			// pay for rendering, not every elided filler key.
			names := make([]string, len(shown))
			for i, n := range shown {
				names[i] = truncateEscapedName(renderKey(n), 64)
			}
			note += fmt.Sprintf(" (%s)", strings.Join(names, ", "))
			if extra > 0 {
				note += fmt.Sprintf(" [+%d keys not named]", extra)
			}
		}
		note += fmt.Sprintf(" [%d bytes total]", elidedBytes)
		out += note
	}
	out += "}"
	if flat {
		// Flat-map object rendering is bounded by the field budget.
		// Keys beyond it are not shown, so the caller must block.
		marker := fmt.Sprintf(" … [truncated, %d bytes total]", len(item))
		if predictEscapedLen(out) > lineBudget {
			room := lineBudget - len(marker)
			if room < 0 {
				room = 0
			}
			// A truncated object is executing data: the approver
			// must know the render is partial, so the write blocks.
			return truncateEscapedBounded(out, room) + marker, false
		}
	}
	return out, complete
}

// truncateEscapedName cuts a quoted, escaped key name so its
// PREDICTED ESCAPED length fits maxEscaped, without splitting a
// backslash escape, re-quotes the cut so the rendered name stays a
// closed JSON string, and marks the cut with an ellipsis. Inputs are
// renderKey output (escaped, no newline); names carrying raw DEL/C1
// expand up to 6x at the escape pass, so the bound counts the
// post-escape size.
func truncateEscapedName(s string, maxEscaped int) string {
	if predictEscapedLen(s) <= maxEscaped {
		return s
	}
	// One pass over the escaped text, keeping complete \uXXXX escapes
	// and UTF-8 runes. The old loop decremented the cut byte by byte
	// and re-ran predictEscapedLen on every prefix, which was
	// quadratic in the key length (a 64 KiB key took tens of seconds).
	// The result is the opening quote, a bounded prefix, an ellipsis,
	// and a closing quote.
	limit := maxEscaped - 4 // ellipsis (3 bytes) + closing quote
	if limit < 1 {
		limit = 1
	}
	n := 1 // opening quote
	cut := 1
	for i := 1; i < len(s); {
		if s[i] == '"' && i == len(s)-1 {
			break
		}
		width := 0
		if s[i] == '\\' && i+6 <= len(s) && s[i+1] == 'u' {
			width = 6
			if i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
				width = 12
			}
		} else {
			_, size := utf8.DecodeRuneInString(s[i:])
			width = size
		}
		if n+width > limit {
			break
		}
		n += width
		i += width
		cut = i
	}
	return s[:cut] + "…\""
}

// gistStringValue renders a long string value as a normalized,
// escaped gist. A vacuous gist (whitespace, near-empty) renders as an
// anomaly marker instead of a blank-looking line.
// gistStringValue renders a long string value as a normalized,
// escaped gist, reporting whether the preview was clipped. The
// marker is the caller's to compose: only the preview is charged to
// the gist share, so marker bytes must not sit inside the charged
// value. A vacuous gist (whitespace, near-empty) renders as an
// anomaly marker instead of a blank-looking line.
func gistStringValue(raw json.RawMessage, budget int) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return gistCompactValue(raw, budget), false
	}
	return gistDecodedStringValue(s, len(raw), budget)
}

// gistDecodedStringValue is gistStringValue for a string the caller
// already decoded; rawLen is the original JSON value length used in
// the anomaly marker.
func gistDecodedStringValue(s string, rawLen, budget int) (string, bool) {
	// Bound the normalization work: a gist renders at most budget
	// bytes, so normalizing beyond a small multiple of it is wasted
	// allocation (a 10 MB string otherwise transiently allocates
	// ~10x its size on the synchronous confirmation path).
	limit := 4*budget + 64
	if limit < 256 {
		limit = 256
	}
	clipped := false
	if len(s) > limit {
		s = truncateUTF8(s, limit)
		clipped = true
	}
	normalized := normalizeGist(s)
	if len(normalized) < 8 {
		return fmt.Sprintf("[no preview, %d bytes]", rawLen), false
	}
	// The gist budget is charged in rendered bytes, and escaping
	// expands — control characters render six bytes, quotes and
	// backslashes two — so bounding the pre-marshal string let one
	// key overspend its share and starve the gist keys after it.
	// Bound the marshaled form instead, and mark any clip: an
	// unmarked shrink would look complete while content past the
	// cut is invisible.
	normalizedChanged := normalized != s
	preview := marshalString(normalized)
	escapedLen := predictEscapedLen(preview)
	truncated := clipped || escapedLen > budget
	if escapedLen > budget {
		preview = boundMarshalString(normalized, budget)
	}
	if normalizedChanged {
		preview += " [normalized]"
	}
	return preview, truncated
}

// boundMarshalString marshals s to its escaped JSON form truncated so
// its ESCAPED length fits maxLen. The shrink loop converges in a few
// passes: the first cut is proportional to the overflow, so only the
// still-overflowing tail gets trimmed on later passes. Bounding the
// marshaled form alone was not enough — invisible controls expand up
// to 6x at the escape pass — so the bound counts the post-escape size.
func boundMarshalString(s string, maxLen int) string {
	m := marshalString(s)
	if predictEscapedLen(m) <= maxLen {
		return m
	}
	// Find the largest rune-boundary prefix whose marshaled escaped
	// form fits. The old loop decremented a byte at a time and
	// re-marshaled on every step; under 6x escape expansion that was
	// quadratic in the budget.
	lo, hi := 1, len(s)
	best := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := marshalString(truncateUTF8(s, mid))
		if predictEscapedLen(candidate) <= maxLen {
			best = candidate
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best == "" {
		return marshalString(truncateUTF8(s, 1))
	}
	return best
}

// gistCompactValue renders a non-object item or fallback value,
// truncated so its escaped form fits the budget, with a per-item
// marker.
func gistCompactValue(raw json.RawMessage, budget int) string {
	compact := compactJSON(raw)
	if predictEscapedLen(compact) <= budget {
		return compact
	}
	return truncateEscapedBounded(compact, budget) + " … [truncated]"
}

// normalizeGist trims and collapses whitespace runs so a gist is a
// single readable line.
func normalizeGist(s string) string {
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// marshalString renders s as an escaped single-line JSON string.
func marshalString(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		return fmt.Sprintf("%q", s)
	}
	return string(encoded)
}

// compactJSON compacts a raw JSON value onto one line. An
// unparseable value renders as an anomaly marker rather than raw
// passthrough: raw bytes can contain newlines, which would let an
// item forge parameter lines in the confirmation message.
func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return fmt.Sprintf("[unparseable value, %d bytes total]", len(raw))
	}
	return buf.String()
}

// escapedRuneLen returns the rendered length of one invisible
// rune's escape text: 6 bytes for a BMP \uXXXX escape, 12 for an
// astral surrogate pair, 3 for the unencodable fallback.
func escapedRuneLen(r rune) int {
	if r <= 0xFFFF {
		return 6
	}
	r1, r2 := utf16.EncodeRune(r)
	if r1 == 0xFFFD && r2 == 0xFFFD {
		return len(string(utf8.RuneError))
	}
	return 12
}

// escapedWidthAt returns the rendered width of the rune or invalid
// UTF-8 run starting at s[i], and the index immediately after it.
// predictEscapedLen and truncateEscapedBounded share this one
// walker so their accounting cannot drift.
func escapedWidthAt(s string, i int) (width, next int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && size == 1 {
		j := i
		for j < len(s) {
			r2, sz := utf8.DecodeRuneInString(s[j:])
			if r2 != utf8.RuneError || sz != 1 {
				break
			}
			j += sz
		}
		return len(string(utf8.RuneError)), j
	}
	if isInvisibleControl(r) {
		return escapedRuneLen(r), i + size
	}
	return size, i + size
}

// predictEscapedLen computes len(escapeInvisibleControls(
// strings.ToValidUTF8(s))[0]) — the size the line will occupy after
// finalizeElicitMessage's repair-and-escape pass — without building
// the output: one pass over s, mirroring both transforms exactly.
// Invalid-byte runs collapse to a single U+FFFD (3 bytes), matching
// strings.ToValidUTF8's per-run replacement; invisible controls count
// their escape text (6 bytes, 12 for astral surrogate pairs). Section
// budgets charge this length so the escape pass cannot push a
// rendered line past a cap that admitted it.
func predictEscapedLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		width, next := escapedWidthAt(s, i)
		n += width
		i = next
	}
	return n
}

// truncateEscapedBounded returns the longest prefix of s whose
// predicted escaped length fits maxEscaped, cut at a rune boundary.
// It bounds what a rendered value will occupy after the escape pass,
// so a control-heavy value is cut before expansion instead of after.
func truncateEscapedBounded(s string, maxEscaped int) string {
	if maxEscaped <= 0 {
		return ""
	}
	n := 0
	cut := 0
	for i := 0; i < len(s); {
		width, next := escapedWidthAt(s, i)
		if n+width > maxEscaped {
			return s[:cut]
		}
		cut = next
		i = next
		n += width
	}
	return s[:cut]
}

// escapeInvisibleControls replaces invisible control characters in
// the confirmation message with their escape text and reports how
// many were replaced. See isInvisibleControl for the character
// policy. A builder loop rather than strings.Map: the replacer must
// emit the 12-byte surrogate-pair text for astral runes, which a
// one-rune-in-one-rune-out Map func cannot do.
func escapeInvisibleControls(s string) (string, int) {
	var b strings.Builder
	b.Grow(len(s))
	escaped := 0
	for _, r := range s {
		if isInvisibleControl(r) {
			writeEscapeRune(&b, r)
			escaped++
			continue
		}
		b.WriteRune(r)
	}
	return b.String(), escaped
}

// writeEscapeRune writes the JSON escape text for an invisible rune
// without a fmt.Sprintf temporary per rune. Astral runes are emitted
// as UTF-16 surrogate pairs; the unencodable fallback writes U+FFFD.
func writeEscapeRune(b *strings.Builder, r rune) {
	const hex = "0123456789ABCDEF"
	writeUnit := func(u rune) {
		b.WriteString(`\u`)
		b.WriteByte(hex[(u>>12)&0xF])
		b.WriteByte(hex[(u>>8)&0xF])
		b.WriteByte(hex[(u>>4)&0xF])
		b.WriteByte(hex[u&0xF])
	}
	if r <= 0xFFFF {
		writeUnit(r)
		return
	}
	r1, r2 := utf16.EncodeRune(r)
	if r1 == 0xFFFD && r2 == 0xFFFD {
		b.WriteRune(utf8.RuneError)
		return
	}
	writeUnit(r1)
	writeUnit(r2)
}

// isInvisibleControl reports whether r is invisible in most
// renderings and can therefore pad or reorder the values the
// approver relies on: all Unicode format characters (category Cf),
// the default-ignorable code points — the variation selectors and
// their supplement, the combining grapheme joiner, the Mongolian
// free variation selectors, the Khmer inherent vowels, the Hangul
// fillers, the halfwidth Hangul filler, and the unassigned
// default-ignorables (U+2065, U+FFF0–U+FFF8, the plane-14 tag
// range) — plus DEL and the C1 controls (encoding/json escapes
// everything below 0x20 but leaves U+007F and U+0080–U+009F raw in
// its output), and the Unicode line/paragraph separators. The
// Default_Ignorable coverage comes from the Unicode properties
// rather than a hand-maintained range list: the library tables also
// carry the unassigned code points a future Unicode version may
// promote, so the predicate cannot drift behind the standard. The
// separators are defense-in-depth: gate input is always
// json.Marshal output, which already renders U+2028/U+2029 as inert
// \u2028 escape text in values and keys alike, and ScrubJSON
// preserves that form, so they are unreachable today and merely
// guard a future producer that hands the gate raw JSON bytes.
// Unlike the tool-output sanitizer (stripFormatChars in sanitize.go),
// U+200D (zero-width joiner) is handled here: in the approval gate
// o\u200Drg must not display as org, and emoji readability is not
// worth invisible padding in a security decision. Legitimate
// combining marks (e.g. U+0301) are visible-enough text and stay.
func isInvisibleControl(r rune) bool {
	if unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Variation_Selector, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) {
		return true
	}
	switch {
	case r == 0x7F, // DEL: left raw by encoding/json
		r >= 0x80 && r <= 0x9F,   // C1 (NEL, CSI, ...): left raw too
		r == 0x2028, r == 0x2029: // separators, defense-in-depth
		return true
	}
	return false
}

// predictIndentLen computes len(json.Indent(dst, raw, prefix,
// indent)) without building the output: one pass over the input,
// no allocation proportional to the output size. Calibrated against
// encoding/json's scanner-driven indent loop (a newline insert after
// '{', '[', ',' and before '}', ']', suppressed for empty
// containers; one space after ':'). It lets the renderers discard a
// value that cannot fit the budget before pretty-printing it —
// json.Indent's output grows unboundedly with nesting depth (~(depth+3.5)x
// for single-element array chains), so a render-then-discard of a
// deeply-nested value allocates tens of MB for a message that
// renders as a marker line.
func predictIndentLen(raw string, prefix string) int {
	lp := len(prefix)
	const li = 2 // len(json.Indent's indent argument, "  " at every caller
	out := 0
	depth := 0
	inStr, esc := false, false
	inScalar := false // inside a number/true/false/null token
	var stack []bool  // per open container: nothing emitted yet?
	pending := false  // needIndent: newline insert before next value token

	emitValuePrefix := func() {
		if pending {
			out += 1 + lp + li*depth
			pending = false
		}
		inScalar = true
		if len(stack) > 0 {
			stack[len(stack)-1] = false
		}
	}

	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inStr {
			out++
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
				if len(stack) > 0 {
					stack[len(stack)-1] = false
				}
			}
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			emitValuePrefix()
			inScalar = false
			inStr = true
			out++
			if len(stack) > 0 {
				stack[len(stack)-1] = false
			}
		case '{', '[':
			emitValuePrefix()
			out++
			depth++
			stack = append(stack, true)
			pending = true
			inScalar = false
		case '}', ']':
			empty := len(stack) > 0 && stack[len(stack)-1]
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			depth--
			if !empty {
				out += 1 + lp + li*depth
			}
			out++
			pending = false
			inScalar = false
			if len(stack) > 0 {
				stack[len(stack)-1] = false
			}
		case ',':
			out++
			pending = true
			inScalar = false
			if len(stack) > 0 {
				stack[len(stack)-1] = false
			}
		case ':':
			out += 2 // colon + space
			inScalar = false
		default:
			if !inScalar {
				emitValuePrefix()
			}
			out++
			if len(stack) > 0 {
				stack[len(stack)-1] = false
			}
		}
	}
	return out
}

// indentValue pretty-prints a JSON value with the given prefix for
// continuation lines. On error it degrades to the single-line
// compact form rather than passing raw bytes through.
func indentValue(raw json.RawMessage, prefix string) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, prefix, "  "); err != nil {
		return compactJSON(raw)
	}
	return buf.String()
}

// truncateJSON pretty-prints JSON and truncates to maxLen bytes,
// backing off to the last valid UTF-8 rune boundary. Values that do
// not parse degrade to the single-line compact form, never to raw
// multi-line passthrough.
func truncateJSON(data json.RawMessage, maxLen int) string {
	// Same shape as renderContentValue: when the pretty form cannot
	// fit, truncate the compact form instead of pretty-printing the
	// whole input first. json.Indent's growth is unbounded in the
	// nesting depth, so this bounds the transient on the fuzz path.
	if predictIndentLen(string(data), "") > maxLen {
		s := compactJSON(data)
		if len(s) > maxLen {
			return truncateUTF8(s, maxLen) + "..."
		}
		return s
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, data, "", "  "); err != nil {
		s := compactJSON(data)
		if len(s) > maxLen {
			return truncateUTF8(s, maxLen) + "..."
		}
		return s
	}
	s := buf.String()
	if len(s) > maxLen {
		return truncateUTF8(s, maxLen) + "..."
	}
	return s
}
