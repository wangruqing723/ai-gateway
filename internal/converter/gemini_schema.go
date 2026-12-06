package converter

import "strings"

var geminiSchemaKeywords = map[string]bool{
	"type": true, "description": true, "enum": true, "nullable": true, "format": true,
	"properties": true, "required": true, "items": true, "minimum": true, "maximum": true,
	"minItems": true, "maxItems": true, "minLength": true, "maxLength": true, "anyOf": true,
}

// SanitizeGeminiSchema 复制并清洗 Schema；递归引用按访问栈截断，不修改调用方数据。
func SanitizeGeminiSchema(raw any) map[string]any {
	root, _ := raw.(map[string]any)
	if root == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var clean func(map[string]any, map[string]bool, int) map[string]any
	clean = func(node map[string]any, visited map[string]bool, depth int) map[string]any {
		if depth > 64 {
			return map[string]any{}
		}
		out := map[string]any{}
		if ref := getString(node, "$ref"); ref != "" && !visited[ref] {
			if strings.HasPrefix(ref, "#/$defs/") || strings.HasPrefix(ref, "#/definitions/") {
				var target any = root
				for _, token := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
					token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
					m, _ := target.(map[string]any)
					target = m[token]
				}
				if m, ok := target.(map[string]any); ok {
					next := make(map[string]bool, len(visited)+1)
					for k, v := range visited {
						next[k] = v
					}
					next[ref] = true
					// 合并原始声明后再清洗，保留引用和局部的字段及必填约束。
					merged := make(map[string]any, len(m)+len(node))
					for k, v := range m {
						merged[k] = v
					}
					for k, v := range node {
						if k == "$ref" {
							continue
						}
						switch k {
						case "properties":
							props := map[string]any{}
							base, _ := m[k].(map[string]any)
							local, _ := v.(map[string]any)
							for name, schema := range base {
								props[name] = schema
							}
							for name, schema := range local {
								props[name] = schema
							}
							merged[k] = props
						case "required":
							base, _ := m[k].([]any)
							local, _ := v.([]any)
							merged[k] = append(append([]any{}, base...), local...)
						default:
							merged[k] = v
						}
					}
					return clean(merged, next, depth+1)
				}
			}
		}
		for key, value := range node {
			if geminiSchemaKeywords[key] {
				out[key] = value
			}
		}
		if c, ok := node["const"]; ok {
			out["enum"] = []any{c}
		}
		if arr, ok := node["type"].([]any); ok {
			delete(out, "type")
			types := []string{}
			seen := map[string]bool{}
			for _, v := range arr {
				name, ok := v.(string)
				if !ok || seen[name] {
					continue
				}
				seen[name] = true
				if name == "null" {
					out["nullable"] = true
				} else {
					types = append(types, name)
				}
			}
			if len(types) == 1 {
				out["type"] = types[0]
			}
			if len(types) > 1 {
				// 每个类型分别清洗，保留各分支的字段、数组元素和组合约束。
				branches := make([]any, 0, len(types))
				for _, name := range types {
					branch := make(map[string]any, len(node))
					for k, v := range node {
						branch[k] = v
					}
					branch["type"] = name
					branches = append(branches, clean(branch, visited, depth+1))
				}
				result := map[string]any{"anyOf": branches}
				if out["nullable"] == true {
					result["nullable"] = true
				}
				return result
			}
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			arr, ok := node[key].([]any)
			if !ok {
				continue
			}
			nullIndex := -1
			if len(arr) == 2 {
				for i, v := range arr {
					m, _ := v.(map[string]any)
					if getString(m, "type") == "null" {
						nullIndex = i
					}
				}
			}
			if nullIndex >= 0 {
				if base, ok := arr[1-nullIndex].(map[string]any); ok {
					for k, v := range clean(base, visited, depth+1) {
						out[k] = v
					}
					out["nullable"] = true
					delete(out, "anyOf")
					continue
				}
			}
			branches := []any{}
			for _, v := range arr {
				if m, ok := v.(map[string]any); ok {
					branches = append(branches, clean(m, visited, depth+1))
				}
			}
			out["anyOf"] = branches
		}
		if props, ok := out["properties"].(map[string]any); ok {
			copied := map[string]any{}
			for k, v := range props {
				if m, ok := v.(map[string]any); ok {
					copied[k] = clean(m, visited, depth+1)
				} else {
					copied[k] = map[string]any{}
				}
			}
			out["properties"] = copied
		} else if strings.EqualFold(getString(out, "type"), "object") {
			out["properties"] = map[string]any{}
		}
		if req, ok := out["required"].([]any); ok {
			props, _ := out["properties"].(map[string]any)
			filtered := []any{}
			seen := map[string]bool{}
			for _, v := range req {
				if s, ok := v.(string); ok && !seen[s] {
					if _, exists := props[s]; exists {
						filtered = append(filtered, s)
						seen[s] = true
					}
				}
			}
			out["required"] = filtered
		}
		if item, ok := out["items"].(map[string]any); ok {
			out["items"] = clean(item, visited, depth+1)
		}
		if f := getString(out, "format"); f != "enum" && f != "date-time" {
			delete(out, "format")
		}
		return out
	}
	return clean(root, map[string]bool{}, 0)
}
