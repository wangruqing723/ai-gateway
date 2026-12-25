package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/redaction"
)

// ── 测试夹具与通用辅助 ───────────────────────────

type proxyRedactionFixture struct {
	vault  *redaction.Vault
	table  *redaction.RequestTable
	rawIP  string
	rawAPI string
	ipPH   string
	apiPH  string
	orphan string
	mask   string
}

func newProxyRedactionFixture(t *testing.T) *proxyRedactionFixture {
	t.Helper()
	vault, err := redaction.NewVaultWithSecret([]byte("proxy-redaction-test-secret"), 100, time.Minute)
	if err != nil {
		t.Fatalf("NewVaultWithSecret: %v", err)
	}
	table := redaction.NewRequestTable(vault)
	f := &proxyRedactionFixture{
		vault:  vault,
		table:  table,
		rawIP:  "10.9.8.7",
		rawAPI: "sk-proj-proxy-test-123",
		orphan: "__AIGW_IP_deadbeef__",
		mask:   redaction.FormatRedactedMask(redaction.KindAPIKey),
	}
	var hash string
	f.ipPH, hash = vault.Placeholder(redaction.KindIP, f.rawIP)
	table.Record(f.ipPH, hash, redaction.KindIP, f.rawIP)
	f.apiPH, hash = vault.Placeholder(redaction.KindAPIKey, f.rawAPI)
	table.Record(f.apiPH, hash, redaction.KindAPIKey, f.rawAPI)
	return f
}

type proxyStatsSink struct {
	mu    sync.Mutex
	items []redaction.RestoreStats
}

func (s *proxyStatsSink) onStats(st redaction.RestoreStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, st)
}

func (s *proxyStatsSink) snapshot() []redaction.RestoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]redaction.RestoreStats(nil), s.items...)
}

func (s *proxyStatsSink) single(t *testing.T) redaction.RestoreStats {
	t.Helper()
	items := s.snapshot()
	if len(items) != 1 {
		t.Fatalf("OnStats 调用次数 = %d, want 1: %+v", len(items), items)
	}
	return items[0]
}

func (f *proxyRedactionFixture) responseRedaction(action string, sink *proxyStatsSink) *ResponseRedaction {
	rr := &ResponseRedaction{
		Table:            f.table,
		Vault:            f.vault,
		OrphanToolAction: action,
	}
	if sink != nil {
		rr.OnStats = sink.onStats
	}
	return rr
}

type proxyRedactionRoundTripper func(*http.Request) (*http.Response, error)

func (f proxyRedactionRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// proxyRedactionChunkBody 每次 Read 只返回一个预切分块，确保跨 chunk 切碎场景
// 不依赖网络分包偶合。
type proxyRedactionChunkBody struct {
	chunks [][]byte
	idx    int
}

func (b *proxyRedactionChunkBody) Read(p []byte) (int, error) {
	for b.idx < len(b.chunks) {
		cur := b.chunks[b.idx]
		if len(cur) == 0 {
			b.idx++
			continue
		}
		n := copy(p, cur)
		b.chunks[b.idx] = cur[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (b *proxyRedactionChunkBody) Close() error { return nil }

func proxyRedactionOptions(
	t *testing.T,
	providerFormat, clientFormat string,
	streaming bool,
	chunks [][]byte,
	status int,
	contentType string,
	rr *ResponseRedaction,
) (*Options, *httptest.ResponseRecorder) {
	t.Helper()
	recorder := httptest.NewRecorder()
	header := make(http.Header)
	header.Set("Content-Type", contentType)
	resp := &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       &proxyRedactionChunkBody{chunks: chunks},
	}
	opts := &Options{
		ClientReq:             httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil),
		ClientRes:             recorder,
		UpstreamBody:          []byte(`{}`),
		Provider:              &config.Provider{BaseURL: "http://upstream.test", APIKey: "test-key", Format: providerFormat},
		ClientFormat:          clientFormat,
		OriginalModel:         "test-model",
		IsStreaming:           streaming,
		Log:                   func(string, ...any) {},
		StartTime:             time.Now(),
		TimeoutMs:             2_000,
		HeaderTimeoutMs:       2_000,
		StreamActivityTimeout: 2_000,
		HTTPClient: &http.Client{Transport: proxyRedactionRoundTripper(func(r *http.Request) (*http.Response, error) {
			resp.Request = r
			return resp, nil
		})},
		ResponseRedaction: rr,
	}
	return opts, recorder
}

type proxySSESpec struct {
	event string
	data  any
}

func proxyBuildSSE(t *testing.T, specs ...proxySSESpec) []byte {
	t.Helper()
	var b strings.Builder
	for _, sp := range specs {
		var payload string
		switch v := sp.data.(type) {
		case string:
			payload = v
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("序列化 SSE data 失败: %v", err)
			}
			payload = string(raw)
		}
		if sp.event != "" {
			b.WriteString("event: ")
			b.WriteString(sp.event)
			b.WriteByte('\n')
		}
		b.WriteString("data: ")
		b.WriteString(payload)
		b.WriteString("\n\n")
	}
	return []byte(b.String())
}

func proxySplitChunks(raw []byte, step int) [][]byte {
	if step <= 0 {
		step = len(raw)
	}
	if step <= 0 {
		return [][]byte{{}}
	}
	var chunks [][]byte
	for off := 0; off < len(raw); off += step {
		end := off + step
		if end > len(raw) {
			end = len(raw)
		}
		chunks = append(chunks, append([]byte(nil), raw[off:end]...))
	}
	return chunks
}

type proxySSEOut struct {
	event   string
	dataRaw string
	data    map[string]any
}

func proxyParseSSEOut(t *testing.T, raw []byte) []proxySSEOut {
	t.Helper()
	var out []proxySSEOut
	for _, part := range strings.Split(string(raw), "\n\n") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ev := proxySSEOut{}
		var dataLines []string
		for _, line := range strings.Split(part, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if strings.HasPrefix(line, "event:") {
				ev.event = strings.TrimSpace(line[len("event:"):])
			}
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				if strings.HasPrefix(rest, " ") {
					rest = rest[1:]
				}
				dataLines = append(dataLines, rest)
			}
		}
		ev.dataRaw = strings.Join(dataLines, "\n")
		if ev.dataRaw != "" && ev.dataRaw != "[DONE]" {
			if err := json.Unmarshal([]byte(ev.dataRaw), &ev.data); err != nil {
				t.Fatalf("SSE data 不是合法 JSON: %v\n原始=%q", err, ev.dataRaw)
			}
		}
		out = append(out, ev)
	}
	return out
}

func proxyAssertStreamRedactionFailure(t *testing.T, clientFormat string, raw []byte) []proxySSEOut {
	t.Helper()
	events := proxyParseSSEOut(t, raw)
	found := false
	var others []proxySSEOut
	for _, ev := range events {
		matched := false
		switch clientFormat {
		case "anthropic":
			if errObj, ok := ev.data["error"].(map[string]any); ok && errObj["type"] == "redaction_orphan_placeholder" {
				matched = true
			}
		case "openai-responses":
			if ev.data["type"] == "response.failed" {
				if resp, ok := ev.data["response"].(map[string]any); ok {
					if errObj, ok := resp["error"].(map[string]any); ok && errObj["code"] == "redaction_orphan_placeholder" {
						matched = true
					}
				}
			}
		default:
			if errObj, ok := ev.data["error"].(map[string]any); ok && errObj["type"] == "redaction_orphan_placeholder" {
				matched = true
			}
		}
		if matched {
			found = true
			continue
		}
		others = append(others, ev)
	}
	if !found {
		t.Fatalf("缺少 redaction_orphan_placeholder SSE 错误事件:\n%s", raw)
	}
	return others
}

func proxyAssertNoPollutedToolEvents(t *testing.T, others []proxySSEOut, residual string) {
	t.Helper()
	for _, ev := range others {
		if strings.Contains(ev.dataRaw, residual) {
			t.Fatalf("阻断后仍输出了含残余占位符/%s 的事件: %s", residual, ev.dataRaw)
		}
		for _, marker := range []string{"tool_use", "partial_json", "tool_calls", "function_call", `"arguments"`} {
			if strings.Contains(ev.dataRaw, marker) {
				t.Fatalf("阻断后仍输出了工具调用事件(%s): %s", marker, ev.dataRaw)
			}
		}
	}
}

// ── 非流式上游响应构造 ───────────────────────────

func proxyNonStreamBody(t *testing.T, providerFormat, text, toolArg string) []byte {
	t.Helper()
	argsRaw, err := json.Marshal(map[string]any{"key": toolArg})
	if err != nil {
		t.Fatalf("序列化工具参数失败: %v", err)
	}
	var body map[string]any
	switch providerFormat {
	case "anthropic":
		body = map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "test-model",
			"content": []any{
				map[string]any{"type": "text", "text": text},
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{"key": toolArg}},
			},
			"stop_reason": "tool_use",
			"usage":       map[string]any{"input_tokens": 1, "output_tokens": 2},
		}
	case "openai":
		body = map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion", "model": "test-model",
			"choices": []any{map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": text,
					"tool_calls": []any{map[string]any{
						"id": "call_1", "type": "function",
						"function": map[string]any{"name": "run", "arguments": string(argsRaw)},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 2, "total_tokens": 3},
		}
	case "openai-responses":
		body = map[string]any{
			"id": "resp_1", "object": "response", "status": "completed", "model": "test-model",
			"output": []any{
				map[string]any{
					"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
					"content": []any{map[string]any{"type": "output_text", "text": text}},
				},
				map[string]any{
					"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
					"arguments": string(argsRaw), "status": "completed",
				},
			},
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 2, "total_tokens": 3},
		}
	default:
		t.Fatalf("未知 providerFormat %q", providerFormat)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化上游响应失败: %v", err)
	}
	return raw
}

// ── 非流式测试 ───────────────────────────────────

func TestProxyNonStreamRedactionRestoresAcrossFormats(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH
	cases := []struct {
		name           string
		providerFormat string
		clientFormat   string
	}{
		{"anthropic_same", "anthropic", "anthropic"},
		{"anthropic_to_chat", "anthropic", "openai-chat"},
		{"anthropic_to_responses", "anthropic", "openai-responses"},
		{"openai_same", "openai", "openai-chat"},
		{"openai_to_anthropic", "openai", "anthropic"},
		{"openai_to_responses", "openai", "openai-responses"},
		{"responses_same", "openai-responses", "openai-responses"},
		{"responses_to_chat", "openai-responses", "openai-chat"},
		{"responses_to_anthropic", "openai-responses", "anthropic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &proxyStatsSink{}
			rr := f.responseRedaction("block", sink)
			body := proxyNonStreamBody(t, tc.providerFormat, text, f.apiPH)
			opts, recorder := proxyRedactionOptions(t, tc.providerFormat, tc.clientFormat, false,
				[][]byte{body}, http.StatusOK, "application/json", rr)
			if err := Forward(opts); err != nil {
				t.Fatalf("Forward() error = %v", err)
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
			}
			got := recorder.Body.String()
			if !json.Valid([]byte(got)) {
				t.Fatalf("响应体不是合法 JSON: %s", got)
			}
			if !strings.Contains(got, f.rawIP) || !strings.Contains(got, f.rawAPI) {
				t.Fatalf("响应未还原原值: %s", got)
			}
			if strings.Contains(got, f.ipPH) || strings.Contains(got, f.apiPH) || strings.Contains(got, "__AIGW_") {
				t.Fatalf("响应仍残留占位符: %s", got)
			}
			if v := recorder.Header().Get("x-ai-gateway-redaction-orphan"); v != "" {
				t.Fatalf("正常还原不应设置 orphan 头，got %q", v)
			}
			stats := sink.single(t)
			if stats.RestoredCount < 2 || stats.OrphanCount != 0 || stats.OrphanBlocked {
				t.Fatalf("stats = %+v, want RestoredCount>=2 且无孤儿", stats)
			}
		})
	}
}

func TestProxyNonStreamRedactionToolOrphanBlockAndWarn(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH
	combos := []struct {
		name           string
		providerFormat string
		clientFormat   string
	}{
		{"anthropic_same", "anthropic", "anthropic"},
		{"anthropic_to_chat", "anthropic", "openai-chat"},
		{"openai_same", "openai", "openai-chat"},
		{"openai_to_responses", "openai", "openai-responses"},
		{"responses_same", "openai-responses", "openai-responses"},
	}
	residuals := []struct {
		name  string
		token func() string
	}{
		{"orphan", func() string { return f.orphan }},
		{"irreversible_mask", func() string { return f.mask }},
	}
	actions := []struct {
		name      string
		action    string
		wantBlock bool
	}{
		{"default_block", "", true},
		{"explicit_block", "block", true},
		{"warn", "warn", false},
	}
	for _, combo := range combos {
		for _, residual := range residuals {
			for _, act := range actions {
				t.Run(combo.name+"_"+residual.name+"_"+act.name, func(t *testing.T) {
					token := residual.token()
					sink := &proxyStatsSink{}
					rr := f.responseRedaction(act.action, sink)
					body := proxyNonStreamBody(t, combo.providerFormat, text, token)
					opts, recorder := proxyRedactionOptions(t, combo.providerFormat, combo.clientFormat, false,
						[][]byte{body}, http.StatusOK, "application/json", rr)
					retryCalled := false
					statusSeen := 0
					opts.ShouldRetry = func(int, time.Duration, error) bool {
						retryCalled = true
						return true
					}
					opts.OnUpstreamStatus = func(code int) { statusSeen = code }

					err := Forward(opts)
					stats := sink.single(t)
					if retryCalled {
						t.Fatalf("脱敏阻断不应触发 ShouldRetry")
					}
					if statusSeen != http.StatusOK {
						t.Fatalf("OnUpstreamStatus = %d, want 200", statusSeen)
					}

					if act.wantBlock {
						var orphanErr *redaction.OrphanPlaceholderError
						if !errors.As(err, &orphanErr) {
							t.Fatalf("Forward() error = %T %v, want *redaction.OrphanPlaceholderError", err, err)
						}
						if recorder.Code != http.StatusBadGateway {
							t.Fatalf("status = %d, want 502", recorder.Code)
						}
						var payload map[string]any
						if jerr := json.Unmarshal(recorder.Body.Bytes(), &payload); jerr != nil {
							t.Fatalf("错误响应不是合法 JSON: %v\n%s", jerr, recorder.Body.String())
						}
						errObj, _ := payload["error"].(map[string]any)
						if errObj["type"] != "redaction_orphan_placeholder" {
							t.Fatalf("错误 type = %v, want redaction_orphan_placeholder", errObj["type"])
						}
						rawBody := recorder.Body.String()
						for _, marker := range []string{"tool_use", "tool_calls", "function_call", `"arguments"`} {
							if strings.Contains(rawBody, marker) {
								t.Fatalf("阻断错误响应不应包含污染响应体(%s): %s", marker, rawBody)
							}
						}
						if stats.OrphanCount < 1 || !stats.OrphanBlocked {
							t.Fatalf("stats = %+v, want OrphanCount>=1 且 OrphanBlocked", stats)
						}
						if v := recorder.Header().Get("x-ai-gateway-redaction-orphan"); v != "" {
							t.Fatalf("block 模式不应设置 orphan 告警头，got %q", v)
						}
					} else {
						if err != nil {
							t.Fatalf("warn 模式 Forward() error = %v", err)
						}
						if recorder.Code != http.StatusOK {
							t.Fatalf("status = %d, want 200", recorder.Code)
						}
						rawBody := recorder.Body.String()
						if !strings.Contains(rawBody, token) {
							t.Fatalf("warn 模式应放行并保留残余 token: %s", rawBody)
						}
						if !strings.Contains(rawBody, f.rawIP) {
							t.Fatalf("普通文本仍应还原: %s", rawBody)
						}
						if stats.OrphanCount < 1 || stats.OrphanBlocked {
							t.Fatalf("stats = %+v, want OrphanCount>=1 且未阻断", stats)
						}
						if v := recorder.Header().Get("x-ai-gateway-redaction-orphan"); v != strconv.Itoa(stats.OrphanCount) {
							t.Fatalf("orphan 头 = %q, want %q", v, strconv.Itoa(stats.OrphanCount))
						}
					}
				})
			}
		}
	}
}

func TestProxyNonStreamWithoutResponseRedactionUnchanged(t *testing.T) {
	f := newProxyRedactionFixture(t)
	body := proxyNonStreamBody(t, "anthropic", "host is "+f.ipPH, f.apiPH)
	opts, recorder := proxyRedactionOptions(t, "anthropic", "anthropic", false,
		[][]byte{body}, http.StatusOK, "application/json", nil)
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	got := recorder.Body.String()
	if !strings.Contains(got, f.ipPH) || !strings.Contains(got, f.apiPH) {
		t.Fatalf("ResponseRedaction 为 nil 时不应改动响应: %s", got)
	}
	if strings.Contains(got, f.rawIP) || strings.Contains(got, f.rawAPI) {
		t.Fatalf("ResponseRedaction 为 nil 时不应发生还原: %s", got)
	}
	if v := recorder.Header().Get("x-ai-gateway-redaction-orphan"); v != "" {
		t.Fatalf("不应设置 orphan 头，got %q", v)
	}
}

// ── 流式上游响应构造 ─────────────────────────────

func proxySplitAtPlaceholder(value string) int {
	if idx := strings.Index(value, "__AIGW_"); idx >= 0 {
		cut := idx + 5
		if cut < len(value) {
			return cut
		}
	}
	if len(value) < 2 {
		return len(value)
	}
	return len(value) / 2
}

func proxyAnthropicStream(t *testing.T, text, toolArg string) []byte {
	t.Helper()
	argsRaw, err := json.Marshal(map[string]any{"key": toolArg})
	if err != nil {
		t.Fatalf("序列化工具参数失败: %v", err)
	}
	args := string(argsRaw)
	textCut := proxySplitAtPlaceholder(text)
	argCut := proxySplitAtPlaceholder(args)
	specs := []proxySSESpec{
		{event: "message_start", data: map[string]any{
			"type": "message_start", "message": map[string]any{"id": "msg_1", "model": "m"},
		}},
		{event: "content_block_start", data: map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		}},
		{event: "content_block_delta", data: map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text[:textCut]},
		}},
		{event: "content_block_delta", data: map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text[textCut:]},
		}},
		{event: "content_block_stop", data: map[string]any{"type": "content_block_stop", "index": 0}},
		{event: "content_block_start", data: map[string]any{
			"type": "content_block_start", "index": 1,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{}},
		}},
		{event: "content_block_delta", data: map[string]any{
			"type": "content_block_delta", "index": 1,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args[:argCut]},
		}},
		{event: "content_block_delta", data: map[string]any{
			"type": "content_block_delta", "index": 1,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args[argCut:]},
		}},
		{event: "content_block_stop", data: map[string]any{"type": "content_block_stop", "index": 1}},
		{event: "message_delta", data: map[string]any{
			"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"},
		}},
		{event: "message_stop", data: map[string]any{"type": "message_stop"}},
	}
	return proxyBuildSSE(t, specs...)
}

func proxyChatStream(t *testing.T, text, toolArg string) []byte {
	t.Helper()
	argsRaw, err := json.Marshal(map[string]any{"key": toolArg})
	if err != nil {
		t.Fatalf("序列化工具参数失败: %v", err)
	}
	args := string(argsRaw)
	textCut := proxySplitAtPlaceholder(text)
	argCut := proxySplitAtPlaceholder(args)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": "chatcmpl_1", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	specs := []proxySSESpec{
		{data: chunk(map[string]any{"role": "assistant"}, nil)},
		{data: chunk(map[string]any{"content": text[:textCut]}, nil)},
		{data: chunk(map[string]any{"content": text[textCut:]}, nil)},
		{data: chunk(map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": "run", "arguments": args[:argCut]},
		}}}, nil)},
		{data: chunk(map[string]any{"tool_calls": []any{map[string]any{
			"index":    0,
			"function": map[string]any{"arguments": args[argCut:]},
		}}}, nil)},
		{data: chunk(map[string]any{}, "stop")},
		{data: "[DONE]"},
	}
	return proxyBuildSSE(t, specs...)
}

func proxyResponsesStream(t *testing.T, text, toolArg string) []byte {
	t.Helper()
	argsRaw, err := json.Marshal(map[string]any{"key": toolArg})
	if err != nil {
		t.Fatalf("序列化工具参数失败: %v", err)
	}
	args := string(argsRaw)
	textCut := proxySplitAtPlaceholder(text)
	argCut := proxySplitAtPlaceholder(args)
	textItem := map[string]any{
		"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text}},
	}
	fcItem := map[string]any{
		"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
		"arguments": args, "status": "completed",
	}
	ev := func(typ string, data map[string]any) proxySSESpec {
		data["type"] = typ
		return proxySSESpec{event: typ, data: data}
	}
	specs := []proxySSESpec{
		ev("response.created", map[string]any{
			"response": map[string]any{"id": "resp_1", "object": "response", "status": "in_progress", "model": "m", "output": []any{}},
		}),
		ev("response.output_item.added", map[string]any{
			"output_index": 0,
			"item": map[string]any{
				"type": "message", "id": "msg_1", "role": "assistant", "status": "in_progress", "content": []any{},
			},
		}),
		ev("response.output_text.delta", map[string]any{
			"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": text[:textCut],
		}),
		ev("response.output_text.delta", map[string]any{
			"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": text[textCut:],
		}),
		ev("response.output_text.done", map[string]any{
			"item_id": "msg_1", "output_index": 0, "content_index": 0, "text": text,
		}),
		ev("response.content_part.done", map[string]any{
			"item_id": "msg_1", "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": text},
		}),
		ev("response.output_item.done", map[string]any{"output_index": 0, "item": textItem}),
		ev("response.output_item.added", map[string]any{
			"output_index": 1,
			"item": map[string]any{
				"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
				"arguments": "", "status": "in_progress",
			},
		}),
		ev("response.function_call_arguments.delta", map[string]any{
			"item_id": "fc_1", "output_index": 1, "delta": args[:argCut],
		}),
		ev("response.function_call_arguments.delta", map[string]any{
			"item_id": "fc_1", "output_index": 1, "delta": args[argCut:],
		}),
		ev("response.function_call_arguments.done", map[string]any{
			"item_id": "fc_1", "output_index": 1, "name": "run", "arguments": args,
		}),
		ev("response.output_item.done", map[string]any{"output_index": 1, "item": fcItem}),
		ev("response.completed", map[string]any{
			"response": map[string]any{
				"id": "resp_1", "object": "response", "status": "completed", "model": "m",
				"output": []any{textItem, fcItem},
			},
		}),
	}
	return proxyBuildSSE(t, specs...)
}

// ── 流式测试 ─────────────────────────────────────

func TestProxyStreamRedactionRestoresAcrossFormats(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH
	cases := []struct {
		name           string
		providerFormat string
		clientFormat   string
		build          func(*testing.T, string, string) []byte
	}{
		{"anthropic_same", "anthropic", "anthropic", proxyAnthropicStream},
		{"openai_chat_same", "openai", "openai-chat", proxyChatStream},
		{"openai_responses_same", "openai-responses", "openai-responses", proxyResponsesStream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &proxyStatsSink{}
			rr := f.responseRedaction("block", sink)
			raw := tc.build(t, text, f.apiPH)
			opts, recorder := proxyRedactionOptions(t, tc.providerFormat, tc.clientFormat, true,
				proxySplitChunks(raw, 11), http.StatusOK, "text/event-stream", rr)
			if err := Forward(opts); err != nil {
				t.Fatalf("Forward() error = %v", err)
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", recorder.Code)
			}
			got := recorder.Body.String()
			if !strings.Contains(got, f.rawIP) || !strings.Contains(got, f.rawAPI) {
				t.Fatalf("流式响应未还原原值:\n%s", got)
			}
			if strings.Contains(got, f.ipPH) || strings.Contains(got, f.apiPH) || strings.Contains(got, "__AIGW_") {
				t.Fatalf("流式响应仍残留占位符:\n%s", got)
			}
			// 输出必须是协议合规 SSE（每个 data 载荷都是合法 JSON）。
			proxyParseSSEOut(t, recorder.Body.Bytes())
			stats := sink.single(t)
			if stats.RestoredCount < 2 || stats.OrphanCount != 0 || stats.OrphanBlocked {
				t.Fatalf("stats = %+v, want RestoredCount>=2 且无孤儿", stats)
			}
		})
	}
}

func TestProxyStreamRedactionToolOrphanAndMaskBlocked(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH
	cases := []struct {
		name           string
		providerFormat string
		clientFormat   string
		build          func(*testing.T, string, string) []byte
	}{
		{"anthropic_same", "anthropic", "anthropic", proxyAnthropicStream},
		{"openai_chat_same", "openai", "openai-chat", proxyChatStream},
		{"openai_responses_same", "openai-responses", "openai-responses", proxyResponsesStream},
	}
	residuals := []struct {
		name  string
		token string
	}{
		{"orphan", f.orphan},
		{"irreversible_mask", f.mask},
	}
	for _, tc := range cases {
		for _, residual := range residuals {
			t.Run(tc.name+"_"+residual.name, func(t *testing.T) {
				sink := &proxyStatsSink{}
				rr := f.responseRedaction("block", sink)
				raw := tc.build(t, text, residual.token)
				opts, recorder := proxyRedactionOptions(t, tc.providerFormat, tc.clientFormat, true,
					proxySplitChunks(raw, 11), http.StatusOK, "text/event-stream", rr)
				err := Forward(opts)
				var orphanErr *redaction.OrphanPlaceholderError
				if !errors.As(err, &orphanErr) {
					t.Fatalf("Forward() error = %T %v, want *redaction.OrphanPlaceholderError", err, err)
				}
				if recorder.Code != http.StatusOK {
					t.Fatalf("流式已提交后应保持 200 并写 SSE 错误事件，got %d", recorder.Code)
				}
				others := proxyAssertStreamRedactionFailure(t, tc.clientFormat, recorder.Body.Bytes())
				proxyAssertNoPollutedToolEvents(t, others, residual.token)
				stats := sink.single(t)
				if stats.OrphanCount < 1 || !stats.OrphanBlocked {
					t.Fatalf("stats = %+v, want OrphanCount>=1 且 OrphanBlocked", stats)
				}
			})
		}
	}
}

func TestProxyStreamRedactionCrossFormatChatToAnthropic(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH

	t.Run("restore", func(t *testing.T) {
		sink := &proxyStatsSink{}
		rr := f.responseRedaction("block", sink)
		raw := proxyChatStream(t, text, f.apiPH)
		opts, recorder := proxyRedactionOptions(t, "openai", "anthropic", true,
			proxySplitChunks(raw, 13), http.StatusOK, "text/event-stream", rr)
		if err := Forward(opts); err != nil {
			t.Fatalf("Forward() error = %v", err)
		}
		got := recorder.Body.String()
		if !strings.Contains(got, f.rawIP) || !strings.Contains(got, f.rawAPI) {
			t.Fatalf("跨格式流式转换未还原原值:\n%s", got)
		}
		if strings.Contains(got, f.ipPH) || strings.Contains(got, f.apiPH) || strings.Contains(got, "__AIGW_") {
			t.Fatalf("跨格式流式输出仍残留占位符:\n%s", got)
		}
		events := proxyParseSSEOut(t, recorder.Body.Bytes())
		sawToolUse := false
		var toolArgs strings.Builder
		for _, ev := range events {
			if ev.data == nil {
				continue
			}
			switch ev.data["type"] {
			case "content_block_start":
				if cb, ok := ev.data["content_block"].(map[string]any); ok && cb["type"] == "tool_use" {
					sawToolUse = true
				}
			case "content_block_delta":
				if delta, ok := ev.data["delta"].(map[string]any); ok && delta["type"] == "input_json_delta" {
					if s, ok := delta["partial_json"].(string); ok {
						toolArgs.WriteString(s)
					}
				}
			}
		}
		if !sawToolUse {
			t.Fatalf("跨格式转换应产出 Anthropic tool_use 事件:\n%s", got)
		}
		var argMap map[string]any
		if err := json.Unmarshal([]byte(toolArgs.String()), &argMap); err != nil {
			t.Fatalf("工具参数不是合法 JSON: %v\n%s", err, toolArgs.String())
		}
		if argMap["key"] != f.rawAPI {
			t.Fatalf("工具参数未还原: %#v", argMap)
		}
		stats := sink.single(t)
		if stats.RestoredCount < 2 || stats.OrphanCount != 0 || stats.OrphanBlocked {
			t.Fatalf("stats = %+v", stats)
		}
	})

	t.Run("orphan_block", func(t *testing.T) {
		sink := &proxyStatsSink{}
		rr := f.responseRedaction("block", sink)
		raw := proxyChatStream(t, text, f.orphan)
		opts, recorder := proxyRedactionOptions(t, "openai", "anthropic", true,
			proxySplitChunks(raw, 13), http.StatusOK, "text/event-stream", rr)
		err := Forward(opts)
		var orphanErr *redaction.OrphanPlaceholderError
		if !errors.As(err, &orphanErr) {
			t.Fatalf("Forward() error = %T %v, want *redaction.OrphanPlaceholderError", err, err)
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", recorder.Code)
		}
		others := proxyAssertStreamRedactionFailure(t, "anthropic", recorder.Body.Bytes())
		proxyAssertNoPollutedToolEvents(t, others, f.orphan)
		stats := sink.single(t)
		if stats.OrphanCount < 1 || !stats.OrphanBlocked {
			t.Fatalf("stats = %+v", stats)
		}
	})
}

func TestProxySynthesizedStreamRedaction(t *testing.T) {
	f := newProxyRedactionFixture(t)
	text := "host is " + f.ipPH
	combos := []struct {
		name           string
		providerFormat string
		clientFormat   string
	}{
		{"anthropic_same", "anthropic", "anthropic"},
		{"openai_chat_same", "openai", "openai-chat"},
		{"openai_responses_same", "openai-responses", "openai-responses"},
	}

	for _, combo := range combos {
		t.Run(combo.name+"_restore", func(t *testing.T) {
			sink := &proxyStatsSink{}
			rr := f.responseRedaction("block", sink)
			body := proxyNonStreamBody(t, combo.providerFormat, text, f.apiPH)
			opts, recorder := proxyRedactionOptions(t, combo.providerFormat, combo.clientFormat, true,
				[][]byte{body}, http.StatusOK, "application/json", rr)
			opts.ForceNonStream = true
			if err := Forward(opts); err != nil {
				t.Fatalf("Forward() error = %v", err)
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", recorder.Code)
			}
			if ct := recorder.Header().Get("content-type"); !strings.Contains(ct, "text/event-stream") {
				t.Fatalf("content-type = %q, want text/event-stream", ct)
			}
			got := recorder.Body.String()
			if !strings.Contains(got, f.rawIP) || !strings.Contains(got, f.rawAPI) {
				t.Fatalf("合成流未还原原值:\n%s", got)
			}
			if strings.Contains(got, f.ipPH) || strings.Contains(got, f.apiPH) || strings.Contains(got, "__AIGW_") {
				t.Fatalf("合成流仍残留占位符:\n%s", got)
			}
			proxyParseSSEOut(t, recorder.Body.Bytes())
			stats := sink.single(t)
			if stats.RestoredCount < 2 || stats.OrphanCount != 0 || stats.OrphanBlocked {
				t.Fatalf("stats = %+v", stats)
			}
		})
	}

	t.Run("orphan_block", func(t *testing.T) {
		sink := &proxyStatsSink{}
		rr := f.responseRedaction("block", sink)
		body := proxyNonStreamBody(t, "anthropic", text, f.orphan)
		opts, recorder := proxyRedactionOptions(t, "anthropic", "anthropic", true,
			[][]byte{body}, http.StatusOK, "application/json", rr)
		opts.ForceNonStream = true
		err := Forward(opts)
		var orphanErr *redaction.OrphanPlaceholderError
		if !errors.As(err, &orphanErr) {
			t.Fatalf("Forward() error = %T %v, want *redaction.OrphanPlaceholderError", err, err)
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", recorder.Code)
		}
		others := proxyAssertStreamRedactionFailure(t, "anthropic", recorder.Body.Bytes())
		proxyAssertNoPollutedToolEvents(t, others, f.orphan)
		stats := sink.single(t)
		if stats.OrphanCount < 1 || !stats.OrphanBlocked {
			t.Fatalf("stats = %+v", stats)
		}
	})
}

func TestProxyStreamWithoutResponseRedactionUnchanged(t *testing.T) {
	f := newProxyRedactionFixture(t)
	raw := proxyChatStream(t, "host is "+f.ipPH, f.apiPH)
	opts, recorder := proxyRedactionOptions(t, "openai", "openai-chat", true,
		proxySplitChunks(raw, 64), http.StatusOK, "text/event-stream", nil)
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Body.String(); got != string(raw) {
		t.Fatalf("ResponseRedaction 为 nil 时透传流必须字节不变:\nwant=%q\ngot =%q", raw, got)
	}
	if !bytes.Contains(recorder.Body.Bytes(), []byte("__AIG")) {
		t.Fatalf("ResponseRedaction 为 nil 时不应还原占位符")
	}
}
