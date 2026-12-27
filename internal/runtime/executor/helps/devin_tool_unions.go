package helps

import (
	"bytes"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// NormalizeDevinFlashToolSchemas preserves input schemas while avoiding the
// scoped Devin Google MCP parsers' unsupported schema forms.
func NormalizeDevinFlashToolSchemas(uid string, headers http.Header, tools []DevinTool) {
	completeRequired := false
	carbon := false
	switch uid {
	case "gemini-3-8-flash", "gemini-3-8-flash-low", "gemini-3-8-flash-medium", "gemini-3-8-flash-high":
	case "gemini-3-5-flash", "gemini-3-5-flash-minimal", "gemini-3-5-flash-low", "gemini-3-5-flash-medium", "gemini-3-5-flash-high":
	case "gemini-3-6-flash", "gemini-3-6-flash-minimal", "gemini-3-6-flash-low", "gemini-3-6-flash-medium", "gemini-3-6-flash-high":
	case "gemini-3-7-flash", "gemini-3-7-flash-low", "gemini-3-7-flash-medium", "gemini-3-7-flash-high":
		completeRequired = true
	case "gemini-4-argon", "gemini-4-argon-low", "gemini-4-argon-medium", "gemini-4-argon-high":
	case "gemini-4-carbon", "gemini-4-carbon-low", "gemini-4-carbon-medium", "gemini-4-carbon-high":
		carbon = true
	case "gemini-4-hydrogen", "gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh":
	case "gemini-4-neon", "gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-high", "gemini-4-neon-xhigh":
	default:
		return
	}
	// Only Carbon tool schemas may use the host's runtime binding. An
	// explicit setting replaces the compiled binding, never adds a second one.
	digest := devinJSONPrefixGuardDigest
	source := "build"
	if carbon {
		if value, ok := os.LookupEnv("APORTO_DEVIN_CARBON_GUARD_SHA256"); ok {
			digest, source = value, "runtime"
		}
	}
	status := devinGuardStatus(headers, digest)
	diagnose := carbon && os.Getenv("APORTO_DEVIN_CARBON_SCHEMA_DIAGNOSTICS") == "1"
	changed, candidates := 0, 0
	if status == "matched" {
		for i := range tools {
			raw := tools[i].Parameters
			tools[i].Parameters = normalizeDevinToolUnions(raw)
			if diagnose && !bytes.Equal(raw, tools[i].Parameters) {
				changed++
			}
			if completeRequired {
				tools[i].Parameters = completeDevinRequiredProperties(tools[i].Parameters)
			}
		}
	}
	if diagnose {
		for i := range tools {
			if devinToolHasTypeArray(tools[i].Parameters) {
				candidates++
			}
		}
		log.WithFields(log.Fields{
			"source":                     source,
			"guard":                      status,
			"build_guard":                devinGuardStatus(headers, devinJSONPrefixGuardDigest),
			"tools":                      len(tools),
			"changed_tools":              changed,
			"remaining_type_array_hints": candidates,
		}).Info("Devin Carbon tool schemas before payload rules")
	}
}

type devinToolSchemaNode struct {
	path  string
	value ojson.Result
}

func normalizeDevinToolUnions(raw []byte) []byte {
	// shortcut: bound local normalization; larger/deeper schemas stay untouched.
	if len(raw) > 64<<10 || !devinToolHasTypeArray(raw) || !ojson.ValidBytes(raw) {
		return raw
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() {
		return raw
	}
	nodes := []devinToolSchemaNode{{value: root}}
	hasUnion := false
	for i := 0; i < len(nodes); i++ {
		if len(nodes) > 512 {
			return raw
		}
		node := nodes[i]
		hasUnion = hasUnion || node.value.Get("type").IsArray()
		safe := true
		seenKeys := map[string]bool{}
		node.value.ForEach(func(key, value ojson.Result) bool {
			name := key.String()
			if seenKeys[name] {
				safe = false
				return false
			}
			seenKeys[name] = true
			switch name {
			case "$ref", "$dynamicRef", "$recursiveRef", "$id", "id", "$anchor", "$dynamicAnchor", "$recursiveAnchor", "$schema", "$vocabulary":
				safe = false
				return false
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
				if value.IsObject() {
					seenNames := map[string]bool{}
					value.ForEach(func(key, child ojson.Result) bool {
						if !devinToolSchemaNameSafe(key.String()) || seenNames[key.String()] {
							safe = false
							return false
						}
						seenNames[key.String()] = true
						if child.IsObject() {
							nodes = append(nodes, devinToolSchemaNode{path: devinToolSchemaPath(node.path, name) + "." + key.String(), value: child})
						}
						return true
					})
				}
			case "allOf", "anyOf", "oneOf", "prefixItems":
				if value.IsArray() {
					index := 0
					value.ForEach(func(_, child ojson.Result) bool {
						if child.IsObject() {
							nodes = append(nodes, devinToolSchemaNode{path: devinToolSchemaPath(node.path, name) + "." + strconv.Itoa(index), value: child})
						}
						index++
						return true
					})
				}
			case "items", "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems", "contains", "propertyNames", "if", "then", "else", "not", "contentSchema":
				if value.IsObject() {
					nodes = append(nodes, devinToolSchemaNode{path: devinToolSchemaPath(node.path, name), value: value})
				} else if name == "items" && value.IsArray() {
					index := 0
					value.ForEach(func(_, child ojson.Result) bool {
						if child.IsObject() {
							nodes = append(nodes, devinToolSchemaNode{path: devinToolSchemaPath(node.path, name) + "." + strconv.Itoa(index), value: child})
						}
						index++
						return true
					})
				}
			case "type", "$comment", "title", "description", "default", "const", "enum", "examples", "required", "dependentRequired", "readOnly", "writeOnly", "deprecated", "format", "contentEncoding", "contentMediaType", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "pattern", "minItems", "maxItems", "uniqueItems", "minContains", "maxContains", "minProperties", "maxProperties":
				// Annotation and literal values are never schema traversal targets.
			default:
				safe = false
			}
			return safe
		})
		if !safe {
			return raw
		}
	}
	if !hasUnion {
		return raw
	}
	// Normalize children before moving an items schema into its array branch.
	doc := ojson.NewDoc(raw)
	changed := false
	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		current := doc.Get(node.path)
		if node.path == "" {
			current = ojson.ParseBytes(doc.Bytes())
		}
		if !current.Get("type").IsArray() {
			continue
		}
		normalized, ok := devinToolUnionNode(current)
		if !ok {
			return raw
		}
		if node.path == "" {
			doc = ojson.NewDoc(normalized)
		} else if err := doc.SetRaw(node.path, string(normalized)); err != nil {
			return raw
		}
		changed = true
	}
	if !changed {
		return raw
	}
	return doc.Bytes()
}

func devinToolSchemaPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

// A conservative skip avoids turning arbitrary user keys into JSON paths.
func devinToolSchemaNameSafe(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && ((c >= '0' && c <= '9') || c == '-'))) {
			return false
		}
	}
	return true
}

func devinToolHasTypeArray(raw []byte) bool {
	const token = `"type"`
	for {
		index := bytes.Index(raw, []byte(token))
		if index < 0 {
			return false
		}
		raw = raw[index+len(token):]
		next := bytes.TrimLeft(raw, " \r\n\t")
		if len(next) == 0 || next[0] != ':' {
			continue
		}
		next = bytes.TrimLeft(next[1:], " \r\n\t")
		if len(next) > 0 && next[0] == '[' {
			return true
		}
	}
}

// Only the combinations verified with Devin are rewritten. Unknown assertions
// and conjunctions keep the entire tool unchanged rather than weakening it.
func devinToolUnionNode(node ojson.Result) ([]byte, bool) {
	kinds := []string{}
	seen := map[string]bool{}
	safe := true
	node.Get("type").ForEach(func(_, kind ojson.Result) bool {
		if kind.Type != ojson.String {
			safe = false
			return false
		}
		name := kind.String()
		switch name {
		case "string", "integer", "number", "boolean", "array", "object", "null":
		default:
			safe = false
			return false
		}
		if seen[name] {
			safe = false
			return false
		}
		seen[name] = true
		kinds = append(kinds, name)
		return true
	})
	if !safe || len(kinds) == 0 {
		return nil, false
	}
	node.ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "type", "enum", "default", "description", "title", "examples":
		case "items":
			safe = seen["array"] && (value.IsObject() || value.Type == ojson.True || value.Type == ojson.False)
		case "minItems":
			integer, ok := devinToolInteger(value.Raw)
			safe = seen["array"] && value.Type == ojson.Number && ok && integer && !strings.HasPrefix(value.Raw, "-")
		default:
			safe = false
		}
		return safe
	})
	if !safe {
		return nil, false
	}
	enum := node.Get("enum")
	if enum.Exists() && !enum.IsArray() {
		return nil, false
	}
	enumByType := map[string][]string{}
	if enum.Exists() {
		enum.ForEach(func(_, value ojson.Result) bool {
			if value.IsObject() || value.IsArray() {
				safe = false
				return false
			}
			for _, kind := range kinds {
				match, ok := devinToolEnumType(value, kind)
				if !ok {
					safe = false
					return false
				}
				if match {
					enumByType[kind] = append(enumByType[kind], value.Raw)
				}
			}
			return true
		})
	}
	if !safe {
		return nil, false
	}
	branches := []string{}
	for _, kind := range kinds {
		if enum.Exists() && len(enumByType[kind]) == 0 {
			continue
		}
		branch := ojson.NewDocString(`{}`)
		if err := branch.Set("type", kind); err != nil {
			return nil, false
		}
		if enum.Exists() {
			if err := branch.SetRaw("enum", "["+strings.Join(enumByType[kind], ",")+"]"); err != nil {
				return nil, false
			}
		}
		if kind == "array" {
			for _, key := range []string{"items", "minItems"} {
				if value := node.Get(key); value.Exists() {
					if err := branch.SetRaw(key, value.Raw); err != nil {
						return nil, false
					}
				}
			}
		}
		branches = append(branches, branch.String())
	}
	if len(branches) == 0 {
		return nil, false
	}
	out := ojson.NewDocString(node.Raw)
	for _, key := range []string{"type", "enum", "items", "minItems"} {
		if node.Get(key).Exists() {
			if err := out.Delete(key); err != nil {
				return nil, false
			}
		}
	}
	if len(branches) == 1 {
		branch := ojson.Parse(branches[0])
		branch.ForEach(func(key, value ojson.Result) bool {
			if err := out.SetRaw(key.String(), value.Raw); err != nil {
				safe = false
			}
			return safe
		})
	} else {
		if err := out.SetRaw("anyOf", "["+strings.Join(branches, ",")+"]"); err != nil {
			return nil, false
		}
	}
	return out.Bytes(), safe
}

func devinToolEnumType(value ojson.Result, kind string) (bool, bool) {
	switch value.Type {
	case ojson.String:
		return kind == "string", true
	case ojson.Null:
		return kind == "null", true
	case ojson.True, ojson.False:
		return kind == "boolean", true
	case ojson.Number:
		if kind == "number" {
			return true, true
		}
		if kind != "integer" {
			return false, true
		}
		return devinToolInteger(value.Raw)
	}
	return false, false
}

// JSON Schema integer is mathematical: 1.0 and 10e-1 are integers. Work on
// decimal digits, never float64, so large enum values keep their exact meaning.
func devinToolInteger(raw string) (bool, bool) {
	mantissa := raw
	var exponent int64
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		mantissa = raw[:i]
		value, err := strconv.ParseInt(raw[i+1:], 10, 64)
		if err != nil {
			return false, false
		}
		exponent = value
	}
	if strings.Trim(mantissa, "-0.") == "" {
		return true, true
	}
	fractional := 0
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		fractional = len(mantissa) - i - 1
	}
	zeros := 0
	for i := len(mantissa) - 1; i >= 0; i-- {
		if mantissa[i] == '.' {
			continue
		}
		if mantissa[i] != '0' {
			break
		}
		zeros++
	}
	return exponent >= int64(fractional-zeros), true
}
