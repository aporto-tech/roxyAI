package helps

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// Devin requires each required name to be declared in properties. An undeclared
// name inherits the same constraint it already had under additionalProperties.
func completeDevinRequiredProperties(raw []byte) []byte {
	const maxBytes = 64 << 10
	if len(raw) > maxBytes || !bytes.Contains(raw, []byte(`"required"`)) || !ojson.ValidBytes(raw) {
		return raw
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() {
		return raw
	}

	nodes := []devinToolSchemaNode{{value: root}}
	for i := 0; i < len(nodes); i++ {
		if len(nodes) > 512 {
			return raw
		}
		seen := make(map[string]bool)
		safe := true
		nodes[i].value.ForEach(func(key, value ojson.Result) bool {
			name := key.String()
			if seen[name] {
				safe = false
				return false
			}
			seen[name] = true
			path := devinToolSchemaPath(nodes[i].path, name)
			switch name {
			case "id", "$id", "$schema", "$vocabulary", "$anchor", "$dynamicRef", "$dynamicAnchor",
				"$recursiveRef", "$recursiveAnchor", "unevaluatedProperties":
				safe = false
			case "$ref":
				// References to existing root definitions keep the same target.
				group, target, ok := strings.Cut(strings.TrimPrefix(value.String(), "#/"), "/")
				safe = ok && strings.HasPrefix(value.String(), "#/") && (group == "$defs" || group == "definitions") &&
					devinToolSchemaNameSafe(target) && root.Get(group+"."+target).Exists()
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
				members := make(map[string]bool)
				value.ForEach(func(key, child ojson.Result) bool {
					name := key.String()
					if name == "" || members[name] {
						safe = false
						return false
					}
					members[name] = true
					if child.IsObject() {
						nodes = append(nodes, devinToolSchemaNode{path: path + "." + ojson.Escape(name), value: child})
					}
					return true
				})
			case "allOf", "anyOf", "oneOf", "prefixItems", "items":
				if value.IsArray() {
					index := 0
					value.ForEach(func(_, child ojson.Result) bool {
						if child.IsObject() {
							nodes = append(nodes, devinToolSchemaNode{path: path + "." + strconv.Itoa(index), value: child})
						}
						index++
						return true
					})
				} else if name == "items" && value.IsObject() {
					nodes = append(nodes, devinToolSchemaNode{path: path, value: value})
				}
			case "additionalProperties", "additionalItems", "contains", "propertyNames", "if", "then", "else", "not":
				if value.IsObject() {
					nodes = append(nodes, devinToolSchemaNode{path: path, value: value})
				}
			}
			return safe
		})
		if !safe {
			return raw
		}
	}

	var doc *ojson.Doc
	// Complete descendants first so copied additionalProperties keep their
	// normalized child constraints as well.
	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		required := node.value.Get("required")
		properties := node.value.Get("properties")
		additional := node.value.Get("additionalProperties")
		if !required.IsArray() || (properties.Exists() && !properties.IsObject()) ||
			(additional.Exists() && additional.Type != ojson.True && !additional.IsObject()) ||
			node.value.Get("patternProperties").Exists() {
			continue
		}
		var missing []string
		seen := make(map[string]bool)
		safe := true
		required.ForEach(func(_, item ojson.Result) bool {
			name := item.String()
			if item.Type != ojson.String || name == "" || seen[name] {
				safe = false
				return false
			}
			seen[name] = true
			if !properties.Get(ojson.Escape(name)).Exists() {
				missing = append(missing, ojson.Escape(name))
			}
			return true
		})
		if !safe || len(missing) == 0 {
			continue
		}
		if doc == nil {
			doc = ojson.NewDoc(raw)
		}
		path := devinToolSchemaPath(node.path, "properties")
		if !properties.Exists() {
			if err := doc.SetRaw(path, "{}"); err != nil {
				return raw
			}
		}
		schema := "{}"
		if additional.IsObject() {
			schema = doc.Get(devinToolSchemaPath(node.path, "additionalProperties")).Raw
		}
		for _, name := range missing {
			if err := doc.SetRaw(path+"."+name, schema); err != nil || doc.Len() > maxBytes {
				return raw
			}
		}
	}
	if doc == nil {
		return raw
	}
	return doc.Bytes()
}
