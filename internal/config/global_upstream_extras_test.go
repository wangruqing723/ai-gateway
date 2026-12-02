package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestGlobalUpstreamExtrasDecodeAndRoundTrip(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), "cache:\n", `globalUserAgent:
  anthropic: "gateway-anthropic/1.0"
  openai: "gateway-openai/1.0"
  openai-responses: "gateway-responses/1.0"
globalUpstreamExtras:
  anthropic:
    headers:
      anthropic-beta: prompt-caching-2024-07-31
    body:
      cache_control:
        type: ephemeral
  openai:
    headers:
      x-openai-default: chat
    body:
      enable_thinking: true
  openai-responses:
    headers:
      x-responses-default: responses
    body:
      reasoning:
        effort: high
cache:
`, 1)

	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeAndValidate() error = %v", err)
	}
	for format, want := range map[string]string{
		"anthropic": "gateway-anthropic/1.0", "openai": "gateway-openai/1.0", "openai-responses": "gateway-responses/1.0",
	} {
		if got := cfg.GlobalUserAgent.ForFormat(format); got != want {
			t.Errorf("GlobalUserAgent.ForFormat(%q) = %q, want %q", format, got, want)
		}
		if got := cfg.GlobalUserAgentForFormat(format); got != want {
			t.Errorf("GlobalUserAgentForFormat(%q) = %q, want legacy config to remain enabled with %q", format, got, want)
		}
	}

	for _, tt := range []struct {
		format    string
		headerKey string
		bodyKey   string
	}{
		{format: "anthropic", headerKey: "anthropic-beta", bodyKey: "cache_control"},
		{format: "openai", headerKey: "x-openai-default", bodyKey: "enable_thinking"},
		{format: "openai-responses", headerKey: "x-responses-default", bodyKey: "reasoning"},
	} {
		extra := cfg.GlobalUpstreamExtras.ForFormat(tt.format)
		if extra == nil {
			t.Fatalf("ForFormat(%q) = nil", tt.format)
		}
		if extra.Headers[tt.headerKey] == "" {
			t.Errorf("ForFormat(%q).Headers = %#v, 缺少 %q", tt.format, extra.Headers, tt.headerKey)
		}
		if _, ok := extra.Body[tt.bodyKey]; !ok {
			t.Errorf("ForFormat(%q).Body = %#v, 缺少 %q", tt.format, extra.Body, tt.bodyKey)
		}
	}
	if got := cfg.GlobalUpstreamExtras.ForFormat("unknown"); got != nil {
		t.Fatalf("ForFormat(unknown) = %#v, want nil", got)
	}

	marshaled, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	if !strings.Contains(string(marshaled), "globalUpstreamExtras:") || !strings.Contains(string(marshaled), "globalUserAgent:") {
		t.Fatalf("全局默认项未写回 YAML:\n%s", marshaled)
	}
	reloaded, err := DecodeAndValidate(marshaled)
	if err != nil {
		t.Fatalf("写回后的 DecodeAndValidate() error = %v", err)
	}
	if got := reloaded.GlobalUpstreamExtras.ForFormat("openai").Body["enable_thinking"]; got != true {
		t.Fatalf("round-trip openai body = %#v, want true", got)
	}
}

func TestGlobalUpstreamExtrasRejectInvalidEntries(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		wantErr string
	}{
		{
			name: "unknown format is rejected by strict decode",
			block: `globalUpstreamExtras:
  mistral:
    body:
      parallel_tool_calls: true
`,
			wantErr: "mistral",
		},
		{
			name: "unknown nested field is rejected",
			block: `globalUpstreamExtras:
  openai:
    unexpected: true
`,
			wantErr: "unexpected",
		},
		{
			name: "managed user agent requires dedicated global field",
			block: `globalUpstreamExtras:
  openai:
    headers:
      User-Agent: hijacked
`,
			wantErr: "globalUserAgent",
		},
		{
			name: "managed body fields stay blocked",
			block: `globalUpstreamExtras:
  openai-responses:
    body:
      model: hijacked
`,
			wantErr: "globalUpstreamExtras.openai-responses.body",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeAndValidate([]byte(tt.block + validConfigYAML()))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("DecodeAndValidate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestGlobalUpstreamExtrasAndUserAgentKeepEmptyConfigClean(t *testing.T) {
	raw := "globalUpstreamExtras:\n  openai: {}\n" + validConfigYAML()
	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeAndValidate() error = %v", err)
	}
	if cfg.GlobalUpstreamExtras != nil {
		t.Fatalf("空 globalUpstreamExtras = %#v, want nil", cfg.GlobalUpstreamExtras)
	}
	if cfg.GlobalUserAgent != nil {
		t.Fatalf("未配置 GlobalUserAgent = %#v, want nil", cfg.GlobalUserAgent)
	}

	marshaled, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	if strings.Contains(string(marshaled), "globalUpstreamExtras") || strings.Contains(string(marshaled), "globalUserAgent") {
		t.Fatalf("空全局项不应写回 YAML:\n%s", marshaled)
	}

	cfg.GlobalUserAgent = &GlobalUserAgents{OpenAI: strings.Repeat("名", maxProviderUserAgentRunes+1)}
	if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "globalUserAgent.openai 长度应不超过") {
		t.Fatalf("超长 globalUserAgent 校验错误 = %v", err)
	}
	cfg.GlobalUserAgent = &GlobalUserAgents{Anthropic: "bad\nagent"}
	if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "globalUserAgent.anthropic 不能包含 ASCII 控制字符") {
		t.Fatalf("非法 globalUserAgent 校验错误 = %v", err)
	}
}

func TestGlobalUpstreamDefaultsCanDisableIndividualItems(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), "cache:\n", `globalUserAgent:
  openai: "global-openai-agent/1.0"
globalUserAgentEnabled:
  openai: false
globalUpstreamExtras:
  openai:
    headers:
      X-Disabled: omit
      X-Enabled: keep
    disabledHeaders:
      - x-disabled
    body:
      disabled_field: omit
      enabled_field: keep
    disabledBody:
      - disabled_field
cache:
`, 1)

	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeAndValidate() error = %v", err)
	}
	if got := cfg.GlobalUserAgentForFormat("openai"); got != "" {
		t.Errorf("disabled global User-Agent = %q, want empty", got)
	}
	extra := cfg.GlobalUpstreamExtras.ForFormat("openai")
	if got := extra.ActiveHeaders(); len(got) != 1 || got["X-Enabled"] != "keep" {
		t.Errorf("ActiveHeaders() = %#v, want only X-Enabled", got)
	}
	if got := extra.ActiveBody(); len(got) != 1 || got["enabled_field"] != "keep" {
		t.Errorf("ActiveBody() = %#v, want only enabled_field", got)
	}

	marshaled, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	reloaded, err := DecodeAndValidate(marshaled)
	if err != nil {
		t.Fatalf("round-trip DecodeAndValidate() error = %v", err)
	}
	if reloaded.GlobalUserAgentEnabled == nil || reloaded.GlobalUserAgentEnabled.IsEnabled("openai") {
		t.Fatalf("disabled User-Agent state was not preserved: %#v", reloaded.GlobalUserAgentEnabled)
	}
	reloadedExtra := reloaded.GlobalUpstreamExtras.ForFormat("openai")
	if len(reloadedExtra.DisabledHeaders) != 1 || len(reloadedExtra.DisabledBody) != 1 {
		t.Fatalf("disabled entry state was not preserved: %#v", reloadedExtra)
	}
}

func TestGlobalUpstreamExtrasRejectUnknownDisabledKeys(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), "cache:\n", `globalUpstreamExtras:
  openai:
    headers:
      X-Enabled: keep
    disabledHeaders:
      - X-Missing
cache:
`, 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "disabledHeaders") {
		t.Fatalf("unknown disabled header error = %v, want disabledHeaders validation error", err)
	}
}

func TestGeminiGlobalDefaultsRoundTrip(t *testing.T) {
	raw := `globalUserAgent:
  gemini: "gateway-gemini/1.0"
globalUserAgentEnabled:
  gemini: false
globalUpstreamExtras:
  gemini:
    headers:
      X-Gemini: default
    disabledHeaders: [X-Gemini]
    body:
      generationConfig:
        temperature: 0.5
    disabledBody: [generationConfig]
` + validConfigYAML()
	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("配置解析失败：%v", err)
	}
	if got := cfg.GlobalUserAgent.ForFormat("gemini"); got != "gateway-gemini/1.0" {
		t.Fatalf("Gemini 全局 UA 不匹配：%q", got)
	}
	if cfg.GlobalUserAgentForFormat("gemini") != "" || cfg.GlobalUserAgentEnabled.IsEnabled("gemini") {
		t.Fatal("Gemini 全局 UA 未禁用")
	}
	extra := cfg.GlobalUpstreamExtras.ForFormat("gemini")
	if extra == nil || extra.Headers["X-Gemini"] != "default" || len(extra.Body) != 1 || len(extra.ActiveHeaders()) != 0 || len(extra.ActiveBody()) != 0 {
		t.Fatalf("Gemini 全局扩展不匹配：%#v", extra)
	}
	encodedYAML, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("YAML 序列化失败：%v", err)
	}
	reloadedYAML, err := DecodeAndValidate(encodedYAML)
	if err != nil {
		t.Fatalf("YAML 重新加载失败：%v", err)
	}
	if !reflect.DeepEqual(reloadedYAML.GlobalUserAgent, cfg.GlobalUserAgent) || !reflect.DeepEqual(reloadedYAML.GlobalUserAgentEnabled, cfg.GlobalUserAgentEnabled) || !reflect.DeepEqual(reloadedYAML.GlobalUpstreamExtras, cfg.GlobalUpstreamExtras) {
		t.Fatal("Gemini 全局配置 YAML 往返后发生变化")
	}

	encodedJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("JSON 序列化失败：%v", err)
	}
	var reloadedJSON Config
	if err := json.Unmarshal(encodedJSON, &reloadedJSON); err != nil {
		t.Fatalf("JSON 反序列化失败：%v", err)
	}
	if !reflect.DeepEqual(reloadedJSON.GlobalUserAgent, cfg.GlobalUserAgent) || !reflect.DeepEqual(reloadedJSON.GlobalUserAgentEnabled, cfg.GlobalUserAgentEnabled) || !reflect.DeepEqual(reloadedJSON.GlobalUpstreamExtras, cfg.GlobalUpstreamExtras) {
		t.Fatal("Gemini 全局配置 JSON 往返后发生变化")
	}
}

func TestGeminiGlobalDefaultsNormalize(t *testing.T) {
	for _, block := range []string{
		"globalUserAgent: {gemini: ''}\n",
		"globalUserAgentEnabled: {gemini: true}\n",
		"globalUpstreamExtras: {gemini: {headers: {}, body: {}, disabledHeaders: [], disabledBody: []}}\n",
	} {
		cfg, err := DecodeAndValidate([]byte(block + validConfigYAML()))
		if err != nil {
			t.Fatalf("空配置解析失败：%v", err)
		}
		if cfg.GlobalUserAgent != nil || cfg.GlobalUserAgentEnabled != nil || cfg.GlobalUpstreamExtras != nil {
			t.Fatalf("空 Gemini 全局项未归一化：%s", block)
		}
		if !cfg.GlobalUserAgentEnabled.IsEnabled("gemini") {
			t.Fatal("未配置 Gemini UA 开关时应默认启用")
		}
	}
	cfg, err := DecodeAndValidate([]byte("globalUserAgent: legacy-agent\n" + validConfigYAML()))
	if err != nil {
		t.Fatalf("旧 UA 配置解析失败：%v", err)
	}
	for _, format := range []string{"anthropic", "openai", "openai-responses", "gemini"} {
		if cfg.GlobalUserAgentForFormat(format) != "legacy-agent" {
			t.Errorf("旧 UA 未迁移到 %s", format)
		}
	}
}

func TestGeminiGlobalDefaultsValidation(t *testing.T) {
	for _, tt := range []struct{ name, block, want string }{
		{"UA 超长", "globalUserAgent: {gemini: '" + strings.Repeat("名", maxProviderUserAgentRunes+1) + "'}\n", "globalUserAgent.gemini 长度"},
		{"UA 控制字符", "globalUserAgent: {gemini: \"bad\\nagent\"}\n", "globalUserAgent.gemini 不能包含"},
		{"UA 值类型", "globalUserAgent: {gemini: []}\n", "globalUserAgent.gemini 应为字符串"},
		{"UA 容器类型", "globalUserAgent: []\n", "gemini"},
		{"UA 未知格式", "globalUserAgent: {geminii: agent}\n", "未知上游格式"},
		{"开关类型", "globalUserAgentEnabled: {gemini: []}\n", "配置解析失败"},
		{"扩展未知字段", "globalUpstreamExtras: {gemini: {unknown: true}}\n", "unknown"},
		{"受保护鉴权头", "globalUpstreamExtras: {gemini: {headers: {X-Goog-Api-Key: secret}}}\n", "globalUpstreamExtras.gemini.headers"},
		{"受保护正文", "globalUpstreamExtras: {gemini: {body: {contents: []}}}\n", "globalUpstreamExtras.gemini.body"},
		{"受保护输出预算", "globalUpstreamExtras: {gemini: {body: {generationConfig: {maxOutputTokens: 1}}}}\n", "generationConfig.maxOutputTokens"},
		{"不存在的禁用头", "globalUpstreamExtras: {gemini: {disabledHeaders: [X-Missing]}}\n", "disabledHeaders"},
		{"不存在的禁用正文", "globalUpstreamExtras: {gemini: {disabledBody: [missing]}}\n", "disabledBody"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeAndValidate([]byte(tt.block + validConfigYAML()))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("校验错误 = %v，应包含 %q", err, tt.want)
			}
		})
	}
}

func TestGeminiProviderFormatValidation(t *testing.T) {
	for _, format := range []string{"anthropic", "openai", "openai-responses", "gemini"} {
		t.Run(format, func(t *testing.T) {
			p := &Provider{BaseURL: "https://example.invalid", Format: format}
			if err := ValidateProbeProvider("test", p); err != nil {
				t.Fatalf("合法格式被拒绝：%v", err)
			}
			p.AuthType = "chatgptOAuth"
			p.BaseURL = "https://chatgpt.com/backend-api/codex"
			p.AccountID = "test-account"
			err := ValidateProbeProvider("test", p)
			if format == "openai-responses" {
				if err != nil {
					t.Fatalf("Responses OAuth 被拒绝：%v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "必须为 openai-responses") {
				t.Fatalf("非 Responses OAuth 校验错误：%v", err)
			}
		})
	}
	if err := ValidateProbeProvider("test", &Provider{BaseURL: "https://example.invalid", Format: "unknown"}); err == nil || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("未知格式错误应列出 Gemini：%v", err)
	}
	cfg, err := DecodeAndValidate([]byte(strings.ReplaceAll(validConfigYAML(), "format: openai", "format: gemini")))
	if err != nil {
		t.Fatalf("Gemini 配置加载失败：%v", err)
	}
	found := false
	for _, provider := range cfg.Providers {
		if provider.Format == "gemini" {
			found = true
		}
	}
	if !found {
		t.Fatal("配置未保留 Gemini 格式")
	}
}

func TestGeminiExtraBodyProtectedFields(t *testing.T) {
	for _, key := range []string{"maxOutputTokens", "MAXOUTPUTTOKENS", " maxOutputTokens ", "\tMaxOutputTokens\n"} {
		if !ExtraBodyGenerationConfigBlocked(key) {
			t.Errorf("未阻止受保护子字段 %q", key)
		}
		for _, parent := range []string{"generationConfig", "GENERATIONCONFIG", " generationConfig "} {
			err := validateExtraBody("test.extraBody", map[string]any{parent: map[string]any{key: 1}})
			if err == nil || !strings.Contains(err.Error(), "test.extraBody") || !strings.Contains(err.Error(), "generationConfig.maxOutputTokens") {
				t.Errorf("未阻止嵌套字段 %q.%q：%v", parent, key, err)
			}
		}
	}
	for _, key := range []string{"temperature", "maxOutputTokensExtra", ""} {
		if ExtraBodyGenerationConfigBlocked(key) {
			t.Errorf("错误阻止非保护子字段 %q", key)
		}
	}
	for _, value := range []any{map[string]any{"temperature": 0.5}, map[string]any{}, nil, "custom", []any{1}} {
		if err := validateExtraBody("test.extraBody", map[string]any{"generationConfig": value}); err != nil {
			t.Errorf("非受保护值被拒绝：%#v，%v", value, err)
		}
	}
	for _, key := range []string{"contents", "CONTENTS", " contents "} {
		if !ExtraBodyBlocked(key) {
			t.Errorf("未阻止正文 %q", key)
		}
		if err := validateExtraBody("test.extraBody", map[string]any{key: []any{}}); err == nil {
			t.Errorf("未校验正文 %q", key)
		}
	}
	for _, key := range []string{"x-goog-api-key", "X-Goog-Api-Key", " x-goog-api-key "} {
		if !ExtraHeaderBlocked(key) {
			t.Errorf("未阻止鉴权头 %q", key)
		}
		if err := validateExtraHeaders("test", map[string]string{key: "secret"}); err == nil {
			t.Errorf("未校验鉴权头 %q", key)
		}
	}
	for _, scope := range []string{"provider", "route", "target"} {
		t.Run(scope, func(t *testing.T) {
			cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
			if err != nil {
				t.Fatal(err)
			}
			blocked := map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 1}}
			switch scope {
			case "provider":
				for _, p := range cfg.Providers {
					p.ExtraBody = blocked
					break
				}
			case "route":
				cfg.Routes[0].ExtraBody = blocked
			case "target":
				route := &cfg.Routes[0]
				route.Targets = route.TargetList()
				route.Provider, route.Model = "", ""
				route.Targets[0].ExtraBody = blocked
			}
			if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "generationConfig.maxOutputTokens") {
				t.Fatalf("未阻止 %s 扩展：%v", scope, err)
			}
		})
	}
}
