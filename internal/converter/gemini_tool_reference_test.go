package converter

import (
	"encoding/json"
	"fmt"
	"testing"
)

// 从客户端规范化入口覆盖工具搜索结果，避免只测辅助函数而漏掉兼容性校验。
func TestGeminiToolReferenceResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		block  any
		want   string
		reject bool
	}{
		{"toolName", map[string]any{"type": "tool_reference", "toolName": "lookup"}, "[tool_reference: lookup]", false},
		{"tool_name", map[string]any{"type": "tool_reference", "tool_name": "lookup"}, "[tool_reference: lookup]", false},
		{"name", map[string]any{"type": "tool_reference", "name": "lookup"}, "[tool_reference: lookup]", false},
		{"hyphen", map[string]any{"type": "tool-reference", "name": "lookup"}, "[tool_reference: lookup]", false},
		{"missing_name", map[string]any{"type": "tool_reference"}, "[tool_reference]", false},
		{"invalid_name", map[string]any{"type": "tool_reference", "name": 123}, "[tool_reference]", false},
		{"unknown", map[string]any{"type": "unknown_block"}, "", true},
		{"invalid_block", 123, "", true},
	} {
		for _, mixed := range []bool{false, true} {
			for _, isError := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/mixed=%t/error=%t", tc.name, mixed, isError), func(t *testing.T) {
					content := []any{tc.block}
					want := tc.want
					if mixed {
						content = append([]any{map[string]any{"type": "text", "text": "found"}}, content...)
						want = "found\n" + want
					}
					input := map[string]any{"model": "client-model", "max_tokens": 1024, "tools": []any{
						map[string]any{"name": "search", "input_schema": map[string]any{"type": "object"}},
						map[string]any{"name": "lookup", "description": "查询工具", "input_schema": map[string]any{"type": "object"}},
					}, "messages": []any{
						map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_search", "name": "search", "input": map[string]any{}}}},
						map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_search", "is_error": isError, "content": content}}},
					}}
					before, _ := json.Marshal(input)
					body, err := ToGeminiBodyChecked(FromAnthropic(input), "gemini-model")
					if tc.reject {
						if err == nil {
							t.Fatal("非法内容块应被拒绝")
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					contents := body["contents"].([]any)
					response := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
					key := "result"
					if isError {
						key = "error"
					}
					if response["id"] != "call_search" || response["name"] != "search" || response["response"].(map[string]any)[key] != want {
						t.Fatalf("工具结果未保留：%v", response)
					}
					declarations := body["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)
					if len(declarations) != 2 || declarations[1].(map[string]any)["name"] != "lookup" || declarations[1].(map[string]any)["parameters"] == nil {
						t.Fatalf("引用工具定义丢失：%v", declarations)
					}
					after, _ := json.Marshal(input)
					if string(before) != string(after) {
						t.Fatal("转换修改了共享客户端请求")
					}
				})
			}
		}
	}
}
