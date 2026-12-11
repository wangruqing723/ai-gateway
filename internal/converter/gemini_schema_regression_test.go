package converter

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestGeminiSchemaUnionBranches(t *testing.T) {
	for _, types := range [][]any{{"string", "integer", "null"}, {"integer", "string"}, {"object", "array", "null"}} {
		raw := map[string]any{"type": types, "description": "联合参数", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "items": map[string]any{"type": "integer"}}
		before, _ := json.Marshal(raw)
		got := SanitizeGeminiSchema(raw)
		branches, _ := got["anyOf"].([]any)
		if len(branches) != 2 {
			t.Fatalf("联合分支丢失：%v", got)
		}
		for i, branch := range branches {
			if branch.(map[string]any)["type"] != types[i] {
				t.Fatalf("分支错误：%v", got)
			}
		}
		if len(types) == 3 && got["nullable"] != true {
			t.Fatalf("可空属性丢失：%v", got)
		}
		after, _ := json.Marshal(raw)
		if string(before) != string(after) {
			t.Fatal("修改了原始 Schema")
		}
	}
}

func TestGeminiSchemaRefSiblingProperties(t *testing.T) {
	raw := map[string]any{
		"$defs": map[string]any{"base": map[string]any{"type": "object", "properties": map[string]any{"original": map[string]any{"type": "string"}}, "required": []any{"original"}}},
		"$ref":  "#/$defs/base", "properties": map[string]any{"extra": map[string]any{"type": "integer"}}, "required": []any{"extra"},
	}
	before, _ := json.Marshal(raw)
	got := SanitizeGeminiSchema(raw)
	props := got["properties"].(map[string]any)
	if props["original"] == nil || props["extra"] == nil {
		t.Fatalf("引用或局部字段丢失：%v", got)
	}
	if !reflect.DeepEqual(got["required"], []any{"original", "extra"}) {
		t.Fatalf("必填约束丢失：%v", got)
	}
	after, _ := json.Marshal(raw)
	if string(before) != string(after) {
		t.Fatal("修改了原始 Schema")
	}
	// 工具参数与结构化输出必须经真实构建入口使用同一份修复；因 Gemini 不允许同时开启 tools 与 responseSchema，分开验证。
	toolIn := FromAnthropic(map[string]any{"messages": []any{}, "tools": []any{map[string]any{"name": "run", "input_schema": raw}}})
	toolBody, err := ToGeminiBodyChecked(toolIn, "gemini-model")
	if err != nil {
		t.Fatal(err)
	}
	params := toolBody["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)["parameters"]

	schemaIn := FromAnthropic(map[string]any{"messages": []any{}, "response_format": map[string]any{"type": "json_schema", "schema": raw}})
	schemaBody, err := ToGeminiBodyChecked(schemaIn, "gemini-model")
	if err != nil {
		t.Fatal(err)
	}
	output := schemaBody["generationConfig"].(map[string]any)["responseSchema"]
	if !reflect.DeepEqual(params, got) || !reflect.DeepEqual(output, got) {
		t.Fatal("构建入口未保留 Schema")
	}
}
