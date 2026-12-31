package tokenest

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestO200KReference(t *testing.T) {
	// 参考值由离线 o200k_base.encode_ordinary 生成，覆盖代码、中文和跨分块文本。
	for _, tc := range []struct {
		text string
		want int
	}{
		{"你好，世界！", 4}, {"func main() {\n\tfmt.Println(\"你好🌍\")\n}", 12},
		{strings.Repeat("x = a+b\n", 1800), 9000}, {"antidisestablishmentarianism", 6},
	} {
		t.Run(tc.text[:min(6, len(tc.text))], func(t *testing.T) {
			t.Parallel()
			got, err := EstimateO200K(context.Background(), map[string]any{"input": tc.text})
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestO200KToolHistoryAndMedia(t *testing.T) {
	count := func(body map[string]any) int {
		t.Helper()
		n, err := EstimateO200K(context.Background(), body)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	long := strings.Repeat("foo__bar()", 100)
	for _, tc := range []map[string]any{
		{"input": []any{map[string]any{"type": "function_call", "arguments": long}, map[string]any{"type": "function_call_output", "output": long}}},
		{"messages": []any{map[string]any{"tool_calls": []any{map[string]any{"function": map[string]any{"arguments": long}}}}, message(long)}},
		{"messages": []any{message([]any{map[string]any{"type": "tool_use", "input": map[string]any{"code": long}}, map[string]any{"type": "tool_result", "content": []any{map[string]any{"type": "text", "text": long}}}})}},
		{"contents": []any{map[string]any{"parts": []any{map[string]any{"functionCall": map[string]any{"args": long}}, map[string]any{"functionResponse": map[string]any{"response": long}}}}}},
	} {
		if n := count(tc); n < 798 || n > 850 {
			t.Fatalf("参数和结果应分别计一次: %d", n)
		}
	}
	body := map[string]any{"tools": []any{map[string]any{"type": "image", "description": long}}, "instructions": "你好，世界！"}
	base := count(body)
	if base < 404 || base > 440 {
		t.Fatalf("schema 不应按图片处理: %d", base)
	}
	body["input"] = []any{map[string]any{"type": "input_image", "image_url": long}}
	if got := count(body) - base; got != perImageTokens {
		t.Fatalf("图片 = %d", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := EstimateO200K(ctx, body); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后仍继续计数: %v", err)
	}
}
