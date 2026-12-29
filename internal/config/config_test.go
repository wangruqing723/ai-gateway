package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func validConfigYAML() string {
	return `port: 7789
host: 127.0.0.1
timeout: 120000
streamActivityTimeout: 60000
directMode: false
directTimeoutNoStream: 60000
directTimeoutStreamHeader: 60000
directTimeoutStreamActive: 120000
cache:
  maxAgeDays: 7
  maxRecords: 1000
providers:
  primary:
    baseUrl: https://api.example.com
    apiKey: ""
    format: openai
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "*"
    provider: primary
    model: upstream-model
`
}

func TestDecodeAndValidateRejectsNilProvider(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), `    baseUrl: https://api.example.com
    apiKey: ""
    format: openai
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000`, "", 1)

	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "providers.primary") {
		t.Fatalf("DecodeAndValidate() error = %v, want nil provider error", err)
	}
}

func TestDecodeAndValidateRejectsUnknownFields(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), "timeout: 120000", "timeout: 120000\nunknownOption: true", 1)

	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "unknownOption") {
		t.Fatalf("DecodeAndValidate() error = %v, want unknown field error", err)
	}
}

func TestDecodeAndValidateRejectsTrailingDocument(t *testing.T) {
	raw := validConfigYAML() + "---\nport: 7789\n"

	if _, err := DecodeAndValidate([]byte(raw)); err == nil {
		t.Fatal("DecodeAndValidate() error = nil, want trailing document error")
	}
}

func TestDecodeAndValidateAppliesDefaults(t *testing.T) {
	raw := `providers:
  primary:
    baseUrl: https://api.example.com
    format: openai
routes:
  - match: "*"
    provider: primary
    model: upstream-model
`

	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeAndValidate() error = %v", err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 7789 || cfg.Timeout != 120000 || cfg.StreamActivityTimeout != 60000 {
		t.Fatalf("global defaults = %#v", cfg)
	}
	if cfg.Cache.MaxAgeDays != 7 || cfg.Cache.MaxRecords != 1000 {
		t.Fatalf("cache defaults = %#v", cfg.Cache)
	}
	p := cfg.Providers["primary"]
	if p.Name != "primary" || p.MaxConcurrent != 5 || p.MaxQueueWait != 30000 {
		t.Fatalf("provider defaults = %#v", p)
	}
}

func TestDecodeAndValidateNumericBounds(t *testing.T) {
	tests := []struct {
		name string
		old  string
		bad  string
		want string
	}{
		{name: "blank host", old: "host: 127.0.0.1", bad: `host: "   "`, want: "host"},
		{name: "host with port", old: "host: 127.0.0.1", bad: `host: "127.0.0.1:9000"`, want: "host"},
		{name: "bracketed ipv6", old: "host: 127.0.0.1", bad: `host: "[::1]"`, want: "host"},
		{name: "invalid colon", old: "host: 127.0.0.1", bad: `host: ":"`, want: "host"},
		{name: "port below", old: "port: 7789", bad: "port: -1", want: "port"},
		{name: "port above", old: "port: 7789", bad: "port: 65536", want: "port"},
		{name: "timeout below", old: "timeout: 120000", bad: "timeout: 999", want: "timeout"},
		{name: "timeout above", old: "timeout: 120000", bad: "timeout: 300001", want: "timeout"},
		{name: "activity below", old: "streamActivityTimeout: 60000", bad: "streamActivityTimeout: 4999", want: "streamActivityTimeout"},
		{name: "activity above", old: "streamActivityTimeout: 60000", bad: "streamActivityTimeout: 600001", want: "streamActivityTimeout"},
		{name: "direct no stream below", old: "directTimeoutNoStream: 60000", bad: "directTimeoutNoStream: 999", want: "directTimeoutNoStream"},
		{name: "direct no stream above", old: "directTimeoutNoStream: 60000", bad: "directTimeoutNoStream: 300001", want: "directTimeoutNoStream"},
		{name: "direct header below", old: "directTimeoutStreamHeader: 60000", bad: "directTimeoutStreamHeader: 999", want: "directTimeoutStreamHeader"},
		{name: "direct header above", old: "directTimeoutStreamHeader: 60000", bad: "directTimeoutStreamHeader: 300001", want: "directTimeoutStreamHeader"},
		{name: "direct active below", old: "directTimeoutStreamActive: 120000", bad: "directTimeoutStreamActive: 4999", want: "directTimeoutStreamActive"},
		{name: "direct active above", old: "directTimeoutStreamActive: 120000", bad: "directTimeoutStreamActive: 600001", want: "directTimeoutStreamActive"},
		{name: "cache age below", old: "maxAgeDays: 7", bad: "maxAgeDays: -1", want: "cache.maxAgeDays"},
		{name: "cache age above", old: "maxAgeDays: 7", bad: "maxAgeDays: 3651", want: "cache.maxAgeDays"},
		{name: "cache records below", old: "maxRecords: 1000", bad: "maxRecords: -1", want: "cache.maxRecords"},
		{name: "cache records above", old: "maxRecords: 1000", bad: "maxRecords: 1000001", want: "cache.maxRecords"},
		{name: "concurrency below", old: "maxConcurrent: 5", bad: "maxConcurrent: -1", want: "maxConcurrent"},
		{name: "concurrency above", old: "maxConcurrent: 5", bad: "maxConcurrent: 101", want: "maxConcurrent"},
		{name: "rate below", old: "maxPerSecond: 0", bad: "maxPerSecond: -1", want: "maxPerSecond"},
		{name: "rate above", old: "maxPerSecond: 0", bad: "maxPerSecond: 101", want: "maxPerSecond"},
		{name: "queue wait below", old: "maxQueueWait: 30000", bad: "maxQueueWait: -1", want: "maxQueueWait"},
		{name: "queue wait above", old: "maxQueueWait: 30000", bad: "maxQueueWait: 600001", want: "maxQueueWait"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), tt.old, tt.bad, 1)
			if raw == validConfigYAML() {
				t.Fatalf("test replacement %q did not match", tt.old)
			}
			_, err := DecodeAndValidate([]byte(raw))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeAndValidate() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestDecodeAndValidateProviderHealthInterval(t *testing.T) {
	tests := []struct {
		name    string
		value   int
		wantErr bool
	}{
		{name: "default", value: 0},
		{name: "minimum", value: 0},
		{name: "maximum", value: 86400},
		{name: "negative", value: -1, wantErr: true},
		{name: "above maximum", value: 86401, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validConfigYAML() + fmt.Sprintf("\nproviderHealth:\n  checkIntervalSeconds: %d\n", tt.value)
			cfg, err := DecodeAndValidate([]byte(raw))
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "providerHealth.checkIntervalSeconds") {
					t.Fatalf("DecodeAndValidate() error = %v, want interval validation error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("DecodeAndValidate() error = %v", err)
			}
			if cfg.ProviderHealth.CheckIntervalSeconds != tt.value {
				t.Fatalf("interval = %d, want %d", cfg.ProviderHealth.CheckIntervalSeconds, tt.value)
			}
		})
	}
}

func TestDecodeAndValidateAcceptsExactNumericBounds(t *testing.T) {
	tests := []struct {
		name string
		old  string
		good string
	}{
		{name: "port min", old: "port: 7789", good: "port: 1"},
		{name: "port max", old: "port: 7789", good: "port: 65535"},
		{name: "timeout min", old: "timeout: 120000", good: "timeout: 1000"},
		{name: "timeout max", old: "timeout: 120000", good: "timeout: 300000"},
		{name: "activity min", old: "streamActivityTimeout: 60000", good: "streamActivityTimeout: 5000"},
		{name: "activity max", old: "streamActivityTimeout: 60000", good: "streamActivityTimeout: 600000"},
		{name: "direct no stream min", old: "directTimeoutNoStream: 60000", good: "directTimeoutNoStream: 1000"},
		{name: "direct no stream max", old: "directTimeoutNoStream: 60000", good: "directTimeoutNoStream: 300000"},
		{name: "direct header min", old: "directTimeoutStreamHeader: 60000", good: "directTimeoutStreamHeader: 1000"},
		{name: "direct header max", old: "directTimeoutStreamHeader: 60000", good: "directTimeoutStreamHeader: 300000"},
		{name: "direct active min", old: "directTimeoutStreamActive: 120000", good: "directTimeoutStreamActive: 5000"},
		{name: "direct active max", old: "directTimeoutStreamActive: 120000", good: "directTimeoutStreamActive: 600000"},
		{name: "cache age min", old: "maxAgeDays: 7", good: "maxAgeDays: 1"},
		{name: "cache age max", old: "maxAgeDays: 7", good: "maxAgeDays: 3650"},
		{name: "cache records min", old: "maxRecords: 1000", good: "maxRecords: 1"},
		{name: "cache records max", old: "maxRecords: 1000", good: "maxRecords: 1000000"},
		{name: "concurrency min", old: "maxConcurrent: 5", good: "maxConcurrent: 1"},
		{name: "concurrency max", old: "maxConcurrent: 5", good: "maxConcurrent: 100"},
		{name: "rate min", old: "maxPerSecond: 0", good: "maxPerSecond: 0"},
		{name: "rate max", old: "maxPerSecond: 0", good: "maxPerSecond: 100"},
		{name: "queue wait min", old: "maxQueueWait: 30000", good: "maxQueueWait: 1"},
		{name: "queue wait max", old: "maxQueueWait: 30000", good: "maxQueueWait: 600000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), tt.old, tt.good, 1)
			if _, err := DecodeAndValidate([]byte(raw)); err != nil {
				t.Fatalf("DecodeAndValidate() error = %v", err)
			}
		})
	}
}

func TestDecodeAndValidateListenHosts(t *testing.T) {
	for _, host := range []string{"localhost", "0.0.0.0", "127.0.0.1", "::", "::1", "host.docker.internal"} {
		t.Run(host, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), "host: 127.0.0.1", fmt.Sprintf("host: %q", host), 1)
			if _, err := DecodeAndValidate([]byte(raw)); err != nil {
				t.Fatalf("host %q rejected: %v", host, err)
			}
		})
	}
}

func TestDecodeAndValidateProviderAndRouteFields(t *testing.T) {
	tests := []struct {
		name string
		old  string
		bad  string
		want string
	}{
		{name: "invalid base URL", old: "baseUrl: https://api.example.com", bad: "baseUrl: not-a-url", want: "baseUrl"},
		{name: "invalid format", old: "format: openai", bad: "format: custom", want: "format"},
		{name: "blank match", old: `match: "*"`, bad: `match: "   "`, want: "match"},
		{name: "blank provider", old: "provider: primary", bad: `provider: "   "`, want: "provider"},
		{name: "unknown provider", old: "provider: primary", bad: "provider: missing", want: "未定义"},
		{name: "missing model", old: "model: upstream-model", bad: `model: ""`, want: "model"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), tt.old, tt.bad, 1)
			_, err := DecodeAndValidate([]byte(raw))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeAndValidate() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestOneMContextValidation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "strip 合法", value: "strip"},
		{name: "preserve 合法", value: "preserve"},
		{name: "拼错的值必须报错", value: "preserved", wantErr: "providers.primary.oneMContext"},
		{name: "大写不接受", value: "Preserve", wantErr: "providers.primary.oneMContext"},
		{name: "无关值报错", value: "yes", wantErr: "providers.primary.oneMContext"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), "    format: openai",
				"    format: openai\n    oneMContext: "+tt.value, 1)
			_, err := DecodeAndValidate([]byte(raw))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("oneMContext=%q 应合法，实际报错 %v", tt.value, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("oneMContext=%q 校验错误 = %v，期望含 %q", tt.value, err, tt.wantErr)
			}
		})
	}
}

// TestOneMContextOmitEmptyYAML 锁住零值语义：未配置的 oneMContext 不能被
// applyDefaults 物化成 "strip" 写回配置文件。
func TestOneMContextOmitEmptyYAML(t *testing.T) {
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatalf("DecodeAndValidate 失败: %v", err)
	}
	if got := cfg.Providers["primary"].OneMContext; got != "" {
		t.Fatalf("未配置的 oneMContext 被物化成 %q", got)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal 失败: %v", err)
	}
	if strings.Contains(string(out), "oneMContext") {
		t.Fatalf("未配置 oneMContext 却出现在 YAML 中:\n%s", out)
	}
	if strings.Contains(string(out), "extraHeaders") {
		t.Fatalf("未配置 extraHeaders 却出现在 YAML 中:\n%s", out)
	}
}

func TestExtraHeadersValidation(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		wantErr string
	}{
		{name: "普通自定义头合法", block: "    extraHeaders:\n      anthropic-beta: context-1m-2025-08-07"},
		{name: "允许覆盖 anthropic-version", block: "    extraHeaders:\n      anthropic-version: \"2023-06-01\""},
		{name: "允许覆盖 accept", block: "    extraHeaders:\n      accept: application/json"},
		{name: "空值合法", block: "    extraHeaders:\n      x-trace: \"\""},
		{name: "禁止 x-api-key", block: "    extraHeaders:\n      x-api-key: leak", wantErr: "不能设置 x-api-key"},
		{name: "禁止 authorization 大写变体", block: "    extraHeaders:\n      Authorization: leak", wantErr: "不能设置 Authorization"},
		{name: "禁止 content-type", block: "    extraHeaders:\n      Content-Type: text/plain", wantErr: "不能设置 Content-Type"},
		{name: "禁止 User-Agent", block: "    extraHeaders:\n      User-Agent: ua", wantErr: "不能设置 User-Agent"},
		{name: "头名非法字符", block: "    extraHeaders:\n      \"bad header\": v", wantErr: "含非法字符"},
		{name: "值含控制字符", block: "    extraHeaders:\n      x-trace: \"a\\nb\"", wantErr: "不能包含 ASCII 控制字符"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n"+tt.block, 1)
			_, err := DecodeAndValidate([]byte(raw))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("应合法，实际报错 %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("校验错误 = %v，期望含 %q", err, tt.wantErr)
			}
		})
	}
}

func TestExtraHeadersLimits(t *testing.T) {
	var many strings.Builder
	many.WriteString("    extraHeaders:\n")
	for i := 0; i < maxExtraHeaderEntries+1; i++ {
		fmt.Fprintf(&many, "      x-h%d: v\n", i)
	}
	raw := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n"+many.String(), 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "最多") {
		t.Fatalf("超量 extraHeaders 校验错误 = %v，期望含「最多」", err)
	}

	long := strings.Repeat("v", maxExtraHeaderValueRunes+1)
	raw = strings.Replace(validConfigYAML(), "    format: openai",
		"    format: openai\n    extraHeaders:\n      x-long: \""+long+"\"", 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "取值长度") {
		t.Fatalf("超长取值校验错误 = %v，期望含「取值长度」", err)
	}
}

func TestExtraHeaderBlocked(t *testing.T) {
	blocked := []string{"x-api-key", "X-API-Key", "authorization", "AUTHORIZATION", "content-type", "user-agent", "User-Agent", "  user-agent  "}
	for _, name := range blocked {
		if !ExtraHeaderBlocked(name) {
			t.Errorf("ExtraHeaderBlocked(%q) = false，期望 true", name)
		}
	}
	allowed := []string{"anthropic-beta", "anthropic-version", "accept", "x-trace", ""}
	for _, name := range allowed {
		if name == "" {
			continue
		}
		if ExtraHeaderBlocked(name) {
			t.Errorf("ExtraHeaderBlocked(%q) = true，期望 false", name)
		}
	}
}

func TestExtraBodyValidation(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		wantErr string
	}{
		{name: "布尔值合法", block: "    extraBody:\n      enable_thinking: true"},
		{name: "数字值合法", block: "    extraBody:\n      top_k: 20"},
		{name: "字符串值合法", block: "    extraBody:\n      service_tier: default"},
		{name: "嵌套对象合法", block: "    extraBody:\n      parameters:\n        result_format: message"},
		{name: "禁止 model", block: "    extraBody:\n      model: sneaky", wantErr: "不能设置 model"},
		{name: "禁止 messages", block: "    extraBody:\n      messages: []", wantErr: "不能设置 messages"},
		{name: "禁止 stream", block: "    extraBody:\n      stream: true", wantErr: "不能设置 stream"},
		{name: "禁止 max_tokens", block: "    extraBody:\n      max_tokens: 100", wantErr: "不能设置 max_tokens"},
		{name: "禁止 max_output_tokens", block: "    extraBody:\n      max_output_tokens: 100", wantErr: "不能设置 max_output_tokens"},
		{name: "禁止大写变体", block: "    extraBody:\n      Model: sneaky", wantErr: "不能设置 Model"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n"+tt.block, 1)
			_, err := DecodeAndValidate([]byte(raw))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("应合法，实际报错 %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("校验错误 = %v，期望含 %q", err, tt.wantErr)
			}
		})
	}
}

func TestExtraBodyLimits(t *testing.T) {
	var many strings.Builder
	many.WriteString("    extraBody:\n")
	for i := 0; i < maxExtraBodyEntries+1; i++ {
		fmt.Fprintf(&many, "      k%d: %d\n", i, i)
	}
	raw := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n"+many.String(), 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "最多") {
		t.Fatalf("超量 extraBody 校验错误 = %v，期望含「最多」", err)
	}

	long := strings.Repeat("v", maxExtraBodyValueBytes+1)
	raw = strings.Replace(validConfigYAML(), "    format: openai",
		"    format: openai\n    extraBody:\n      big: \""+long+"\"", 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "序列化") {
		t.Fatalf("超大取值校验错误 = %v，期望含「序列化」", err)
	}
}

// TestExtraBodyValidationRouteAndTarget 覆盖 route / target 两级的 extraBody 校验：
// 合法值放行，黑名单字段报错，且错误路径带上正确的层级定位。
func TestExtraBodyValidationRouteAndTarget(t *testing.T) {
	routeLevel := `port: 7789
host: 127.0.0.1
timeout: 120000
streamActivityTimeout: 60000
directMode: false
directTimeoutNoStream: 60000
directTimeoutStreamHeader: 60000
directTimeoutStreamActive: 120000
cache:
  maxAgeDays: 7
  maxRecords: 1000
providers:
  primary:
    baseUrl: https://api.example.com
    apiKey: ""
    format: openai
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "*"
    provider: primary
    model: upstream-model
    extraBody:
      enable_thinking: true
`
	if _, err := DecodeAndValidate([]byte(routeLevel)); err != nil {
		t.Fatalf("route 级合法 extraBody 应通过，实际 %v", err)
	}

	routeBad := strings.Replace(routeLevel, "      enable_thinking: true", "      stream: true", 1)
	if _, err := DecodeAndValidate([]byte(routeBad)); err == nil || !strings.Contains(err.Error(), "不能设置 stream") || !strings.Contains(err.Error(), "extraBody") {
		t.Fatalf("route 级黑名单校验 = %v，期望含 extraBody 与「不能设置 stream」", err)
	}

	targetLevel := strings.Replace(routeLevel, `    provider: primary
    model: upstream-model
    extraBody:
      enable_thinking: true`, `    targets:
      - provider: primary
        model: upstream-model
        extraBody:
          model: hijacked`, 1)
	if _, err := DecodeAndValidate([]byte(targetLevel)); err == nil || !strings.Contains(err.Error(), "targets[0].extraBody") || !strings.Contains(err.Error(), "不能设置 model") {
		t.Fatalf("target 级黑名单校验 = %v，期望含 targets[0].extraBody 与「不能设置 model」", err)
	}
}

func TestExtraBodyBlocked(t *testing.T) {
	blocked := []string{"model", "Model", "messages", "input", "stream", "max_tokens", "MAX_TOKENS", "max_output_tokens", "max_completion_tokens", "  model  "}
	for _, key := range blocked {
		if !ExtraBodyBlocked(key) {
			t.Errorf("ExtraBodyBlocked(%q) = false，期望 true", key)
		}
	}
	allowed := []string{"enable_thinking", "top_k", "service_tier", "parameters", "enable_search"}
	for _, key := range allowed {
		if ExtraBodyBlocked(key) {
			t.Errorf("ExtraBodyBlocked(%q) = true，期望 false", key)
		}
	}
}

// TestExtraBodyOmitEmptyYAML 锁住零值语义：未配置的 extraBody 不能出现在写回的 YAML 里。
func TestExtraBodyOmitEmptyYAML(t *testing.T) {
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatalf("DecodeAndValidate 失败: %v", err)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal 失败: %v", err)
	}
	if strings.Contains(string(out), "extraBody") {
		t.Fatalf("未配置 extraBody 却出现在 YAML 中:\n%s", out)
	}
}

func TestContextWindowValidationAndDefaults(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "provider 为零",
			raw:  strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n    contextWindow: 0", 1),
			want: "providers.primary.contextWindow",
		},
		{
			name: "provider 为负数",
			raw:  strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n    contextWindow: -1", 1),
			want: "providers.primary.contextWindow",
		},
		{
			name: "route 超过上限",
			raw:  strings.Replace(validConfigYAML(), "    model: upstream-model", "    model: upstream-model\n    contextWindow: 10000001", 1),
			want: "route \"*\".contextWindow",
		},
		{
			name: "margin 不允许负数",
			raw:  strings.Replace(validConfigYAML(), "port: 7789", "port: 7789\ncontextSafetyMargin: -1", 1),
			want: "contextSafetyMargin",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeAndValidate([]byte(tt.raw)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeAndValidate() error = %v，期望包含 %q", err, tt.want)
			}
		})
	}

	zeroMargin := strings.Replace(validConfigYAML(), "port: 7789", "port: 7789\ncontextSafetyMargin: 0", 1)
	cfg, err := DecodeAndValidate([]byte(zeroMargin))
	if err != nil {
		t.Fatalf("显式 contextSafetyMargin: 0 不应报错: %v", err)
	}
	if got := cfg.SafetyMargin(); got != 0 {
		t.Fatalf("SafetyMargin() = %d，期望 0", got)
	}

	defaultCfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatal(err)
	}
	if got := defaultCfg.SafetyMargin(); got != DefaultContextSafetyMargin {
		t.Fatalf("未配置 SafetyMargin() = %d，期望 %d", got, DefaultContextSafetyMargin)
	}
}

func TestContextWindowTargetValidationAndDuplicateCheck(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), `  - match: "*"
    provider: primary
    model: upstream-model`, `  - match: "*"
    targets:
      - provider: primary
        model: upstream-model
        contextWindow: 100000
      - provider: primary
        model: upstream-model
        contextWindow: 200000`, 1)
	if _, err := DecodeAndValidate([]byte(raw)); err == nil || !strings.Contains(err.Error(), "重复候选") {
		t.Fatalf("同 provider+model 的候选未被拦截: %v", err)
	}

	badTarget := strings.Replace(validConfigYAML(), `  - match: "*"
    provider: primary
    model: upstream-model`, `  - match: "*"
    targets:
      - provider: primary
        model: upstream-model
        contextWindow: 0`, 1)
	if _, err := DecodeAndValidate([]byte(badTarget)); err == nil || !strings.Contains(err.Error(), "targets[0].contextWindow") {
		t.Fatalf("target contextWindow: 0 校验错误 = %v", err)
	}
}

func TestContextWindowOmitEmptyYAML(t *testing.T) {
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatal(err)
	}
	// applyDefaults 只物化 safety margin；三层 contextWindow 的 nil 必须保持 nil。
	cfg.ContextSafetyMargin = nil
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	if strings.Contains(string(out), "contextWindow") {
		t.Fatalf("未配置 contextWindow 却出现在 YAML 中:\n%s", out)
	}
}

func TestDecodeAndValidateAcceptsOpenAIResponsesProvider(t *testing.T) {
	raw := strings.Replace(validConfigYAML(), "format: openai", "format: openai-responses", 1)
	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["primary"].Format; got != "openai-responses" {
		t.Fatalf("provider format = %q", got)
	}
}

// provider 名称长度按 rune 计：中文名按字节算会只剩三分之一额度。
// 边界两侧都要测，否则把 > 写成 >= 也能过。
func TestDecodeAndValidateProviderNameLength(t *testing.T) {
	tests := []struct {
		name    string
		runes   int
		char    string
		wantErr bool
	}{
		{name: "ascii at limit", runes: maxProviderNameRunes, char: "a"},
		{name: "ascii over limit", runes: maxProviderNameRunes + 1, char: "a", wantErr: true},
		{name: "cjk at limit", runes: maxProviderNameRunes, char: "名"},
		{name: "cjk over limit", runes: maxProviderNameRunes + 1, char: "名", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 同时替换 providers 的键和 routes 的引用，否则会撞上「provider 未定义」
			name := strings.Repeat(tt.char, tt.runes)
			raw := strings.ReplaceAll(validConfigYAML(), "primary", name)
			_, err := DecodeAndValidate([]byte(raw))
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "名称长度") {
					t.Fatalf("DecodeAndValidate() error = %v, want containing %q", err, "名称长度")
				}
				return
			}
			if err != nil {
				t.Fatalf("DecodeAndValidate() error = %v, want nil for %d 字符名称", err, tt.runes)
			}
		})
	}
}

func TestValidateProviderUserAgent(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "legal value", value: "claude-cli/2.1.161 (external, cli)"},
		{name: "empty value"},
		{
			name:    "over rune limit",
			value:   strings.Repeat("名", maxProviderUserAgentRunes+1),
			wantErr: "providers.primary.userAgent 长度应不超过 256 个字符（当前 257）",
		},
		{name: "carriage return", value: "bad\rvalue", wantErr: "providers.primary.userAgent 不能包含 ASCII 控制字符"},
		{name: "line feed", value: "bad\nvalue", wantErr: "providers.primary.userAgent 不能包含 ASCII 控制字符"},
		{name: "NUL", value: "bad\x00value", wantErr: "providers.primary.userAgent 不能包含 ASCII 控制字符"},
		{name: "horizontal tab is allowed", value: "tab\there"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// validConfigYAML 是不含 userAgent 的旧配置，先解码成功以保证兼容性。
			cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
			if err != nil {
				t.Fatalf("DecodeAndValidate() legacy config error = %v", err)
			}
			if got := cfg.Providers["primary"].UserAgent; got != "" {
				t.Fatalf("legacy provider UserAgent = %q, want empty", got)
			}

			cfg.Providers["primary"].UserAgent = tt.value
			err = validate(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateProviderProxy(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "empty value"},
		{name: "http proxy", value: "http://proxy.example.com:7890"},
		{name: "https proxy", value: "https://alice:secret@proxy.example.com:443"},
		{name: "socks5 proxy", value: "socks5://proxy.example.com:1080"},
		// socks5h 是合法值：实测 Go 1.23 的 Transport 接受它，与 socks5 行为一致。
		{name: "socks5h proxy", value: "socks5h://proxy.example.com:1080"},
		{name: "invalid scheme", value: "ftp://proxy.example.com:1080", wantErr: "须为有效的 http/https/socks5/socks5h URL"},
		{name: "empty host", value: "http://", wantErr: "须为有效的 http/https/socks5/socks5h URL"},
		{name: "over rune limit", value: "http://" + strings.Repeat("名", maxProviderProxyRunes) + ".example.com", wantErr: "长度应不超过 256 个字符"},
		{name: "control character", value: "http://proxy.example.com/\rpath", wantErr: "不能包含 ASCII 控制字符"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
			if err != nil {
				t.Fatalf("DecodeAndValidate() error = %v", err)
			}
			cfg.Providers["primary"].Proxy = tt.value
			err = validate(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDecodeAndValidateVisionAndNestedKnownFields(t *testing.T) {
	withVision := strings.Replace(validConfigYAML(), "    model: upstream-model", `    model: upstream-model
    vision:
      provider: primary
      model: vision-model`, 1)
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "blank vision provider", raw: strings.Replace(withVision, "provider: primary\n      model: vision-model", `provider: "   "
      model: vision-model`, 1), want: "vision"},
		{name: "unknown vision provider", raw: strings.Replace(withVision, "provider: primary\n      model: vision-model", "provider: missing\n      model: vision-model", 1), want: "未定义"},
		{name: "blank vision model", raw: strings.Replace(withVision, "model: vision-model", `model: "   "`, 1), want: "model"},
		{name: "provider unknown field", raw: strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n    extraProviderOption: true", 1), want: "extraProviderOption"},
		{name: "route unknown field JSON", raw: strings.Replace(validConfigYAML(), "    model: upstream-model", "    model: upstream-model\n    extraRouteOption: true", 1), want: "extraRouteOption"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeAndValidate([]byte(tt.raw))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeAndValidate() error = %v, want containing %q", err, tt.want)
			}
		})
	}

	jsonConfig := `{"providers":{"primary":{"baseUrl":"https://api.example.com","format":"openai","unknown":true}},"routes":[{"match":"*","provider":"primary","model":"m"}]}`
	if _, err := DecodeAndValidate([]byte(jsonConfig)); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("strict JSON error = %v", err)
	}
}

func TestRedactYAMLHandlesProviderKeyStyles(t *testing.T) {
	raw := `providers:
  block:
    baseUrl: https://block.example.com
    format: openai
    apiKey: block-secret
  quoted: {baseUrl: https://quoted.example.com, format: anthropic, apiKey: "quoted-secret"}
  multiline:
    baseUrl: https://multiline.example.com
    format: openai
    apiKey: |-
      multi-secret-one
      multi-secret-two
  empty:
    baseUrl: https://empty.example.com
    format: openai
    apiKey: ""
routes:
  - match: "*"
    provider: block
    model: model
`

	redacted, err := RedactYAML([]byte(raw), APIKeyKeepSentinel)
	if err != nil {
		t.Fatalf("RedactYAML() error = %v", err)
	}
	for _, secret := range []string{"block-secret", "quoted-secret", "multi-secret-one", "multi-secret-two"} {
		if strings.Contains(string(redacted), secret) {
			t.Fatalf("redacted YAML still contains %q:\n%s", secret, redacted)
		}
	}

	var decoded map[string]any
	if err := yaml.Unmarshal(redacted, &decoded); err != nil {
		t.Fatalf("redacted YAML is invalid: %v\n%s", err, redacted)
	}
	providers := decoded["providers"].(map[string]any)
	for _, name := range []string{"block", "quoted", "multiline"} {
		provider := providers[name].(map[string]any)
		if provider["apiKey"] != APIKeyKeepSentinel {
			t.Fatalf("providers.%s.apiKey = %#v, want sentinel", name, provider["apiKey"])
		}
	}
	if provider := providers["empty"].(map[string]any); provider["apiKey"] != "" {
		t.Fatalf("empty apiKey = %#v, want empty", provider["apiKey"])
	}
}

func TestRedactYAMLRedactsOnlyProxyPasswords(t *testing.T) {
	raw := `providers:
  password:
    baseUrl: https://password.example.com
    format: openai
    proxy: "http://alice:proxy-secret@proxy.example.com:7890"
  plain:
    baseUrl: https://plain.example.com
    format: openai
    proxy: "http://proxy.example.com:7890"
  user-only:
    baseUrl: https://user-only.example.com
    format: openai
    proxy: "http://alice@proxy.example.com:7890"
routes:
  - match: "*"
    provider: password
    model: upstream
`

	redacted, err := RedactYAML([]byte(raw), APIKeyKeepSentinel)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redacted), "proxy-secret") {
		t.Fatalf("代理密码泄露:\n%s", redacted)
	}
	if !strings.Contains(string(redacted), ProxyPasswordKeepSentinel) {
		t.Fatalf("代理密码没有替换为 sentinel:\n%s", redacted)
	}
	var decoded struct {
		Providers map[string]*Provider `yaml:"providers"`
	}
	if err := yaml.Unmarshal(redacted, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Providers["password"].Proxy; got != "http://alice:"+ProxyPasswordKeepSentinel+"@proxy.example.com:7890" {
		t.Fatalf("带密码代理 = %q", got)
	}
	if got := decoded.Providers["plain"].Proxy; got != "http://proxy.example.com:7890" {
		t.Fatalf("无密码代理被错误改写为 %q", got)
	}
	if got := decoded.Providers["user-only"].Proxy; got != "http://alice@proxy.example.com:7890" {
		t.Fatalf("仅用户名代理被错误改写为 %q", got)
	}
}

func TestRedactYAMLRejectsDuplicateKeysWithoutLeaking(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "duplicate apiKey",
			raw: `providers:
  p:
    baseUrl: https://api.example.com
    format: openai
    apiKey: first-secret
    apiKey: second-secret
`,
		},
		{
			name: "duplicate providers",
			raw: `providers:
  p: {baseUrl: https://api.example.com, format: openai, apiKey: first-secret}
providers:
  q: {baseUrl: https://api.example.com, format: openai, apiKey: second-secret}
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redacted, err := RedactYAML([]byte(tt.raw), APIKeyKeepSentinel)
			if err == nil {
				t.Fatalf("RedactYAML() unexpectedly returned potentially ambiguous YAML: %s", redacted)
			}
			if len(redacted) != 0 {
				t.Fatalf("RedactYAML() returned data on error: %q", redacted)
			}
		})
	}
}

func TestRedactYAMLHandlesMergedProviderSecret(t *testing.T) {
	raw := `providers:
  primary:
    <<: {baseUrl: https://api.example.com, format: openai, apiKey: merged-secret}
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "*"
    provider: primary
    model: upstream
`
	redacted, err := RedactYAML([]byte(raw), APIKeyKeepSentinel)
	if err != nil {
		t.Fatalf("RedactYAML() error = %v", err)
	}
	if strings.Contains(string(redacted), "merged-secret") || !strings.Contains(string(redacted), APIKeyKeepSentinel) {
		t.Fatalf("merged provider secret leaked:\n%s", redacted)
	}
	if _, err := DecodeAndValidate(redacted); err != nil {
		t.Fatalf("redacted merged YAML is invalid: %v\n%s", err, redacted)
	}
}

func TestRedactYAMLPreservesAliasedEmptyAPIKey(t *testing.T) {
	raw := `providers:
  first:
    baseUrl: https://first.example.com
    format: openai
    apiKey: &empty ""
  second:
    baseUrl: https://second.example.com
    format: openai
    apiKey: *empty
routes:
  - match: "*"
    provider: second
    model: upstream
`
	redacted, err := RedactYAML([]byte(raw), APIKeyKeepSentinel)
	if err != nil {
		t.Fatalf("RedactYAML() error = %v", err)
	}
	if strings.Contains(string(redacted), APIKeyKeepSentinel) {
		t.Fatalf("empty aliased keys were changed to configured sentinels:\n%s", redacted)
	}
	cfg, err := DecodeAndValidate(redacted)
	if err != nil {
		t.Fatalf("redacted YAML is invalid: %v", err)
	}
	if cfg.Providers["first"].APIKey != "" || cfg.Providers["second"].APIKey != "" {
		t.Fatalf("empty alias semantics changed: %#v", cfg.Providers)
	}
}

func TestSaveUsesUniqueAtomicFilesAndMode0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validConfigYAML()), 0o644); err != nil {
		t.Fatal(err)
	}
	legacyTemp := path + ".tmp"
	if err := os.WriteFile(legacyTemp, []byte("do-not-touch"), 0o600); err != nil {
		t.Fatal(err)
	}

	const writers = 24
	start := make(chan struct{})
	errCh := make(chan error, writers)
	readerStop := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-readerStop:
				readerDone <- nil
				return
			default:
				data, err := os.ReadFile(path)
				if err != nil {
					readerDone <- err
					return
				}
				if _, err := DecodeAndValidate(data); err != nil {
					readerDone <- fmt.Errorf("reader observed partial config: %w", err)
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
			if err != nil {
				errCh <- err
				return
			}
			cfg.Path = path
			cfg.Providers["primary"].BaseURL = fmt.Sprintf("https://api-%d.example.com", i)
			errCh <- Save(cfg)
		}(i)
	}
	close(start)
	wg.Wait()
	close(readerStop)
	if err := <-readerDone; err != nil {
		t.Fatal(err)
	}
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Save() error = %v", err)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAndValidate(data); err != nil {
		t.Fatalf("saved config is partial or invalid: %v\n%s", err, data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("saved mode = %04o, want 0600", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("temporary files leaked: %#v", entries)
	}
	if got := string(mustReadConfigTestFile(t, legacyTemp)); got != "do-not-touch" {
		t.Fatalf("legacy fixed temp file was reused: %q", got)
	}
}

func TestSaveCreateTempFailureFallsBackToDirectWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validConfigYAML()), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = path
	cfg.Port = 7790

	originalCreateTemp := createConfigTemp
	createConfigTemp = func(string, string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: dir, Err: os.ErrPermission}
	}
	defer func() { createConfigTemp = originalCreateTemp }()
	if err := Save(cfg); err != nil {
		t.Fatalf("Save() fallback error = %v", err)
	}
	saved, err := DecodeAndValidate(mustReadConfigTestFile(t, path))
	if err != nil || saved.Port != 7790 {
		t.Fatalf("direct fallback content = %#v, %v", saved, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("direct fallback mode = %04o", info.Mode().Perm())
	}
}

func TestSaveRenameFailureFallsBackAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validConfigYAML()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = path
	cfg.Port = 7791

	originalRename := renameConfigFile
	renameConfigFile = func(oldPath, newPath string) error {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EBUSY}
	}
	defer func() { renameConfigFile = originalRename }()
	if err := Save(cfg); err != nil {
		t.Fatalf("Save() rename fallback error = %v", err)
	}
	saved, err := DecodeAndValidate(mustReadConfigTestFile(t, path))
	if err != nil || saved.Port != 7791 {
		t.Fatalf("rename fallback content = %#v, %v", saved, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.yaml" {
		t.Fatalf("rename fallback leaked temp files: %#v", entries)
	}
}

func TestSaveUnexpectedCreateTempFailurePreservesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := []byte(validConfigYAML())
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeAndValidate(original)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = path
	cfg.Port = 7792

	originalCreateTemp := createConfigTemp
	createConfigTemp = func(string, string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.ENOSPC}
	}
	defer func() { createConfigTemp = originalCreateTemp }()
	if err := Save(cfg); err == nil || !strings.Contains(err.Error(), "创建临时文件失败") {
		t.Fatalf("Save() error = %v, want unexpected create failure", err)
	}
	if got := mustReadConfigTestFile(t, path); string(got) != string(original) {
		t.Fatalf("unexpected create failure changed original config:\n%s", got)
	}
}

func TestSaveUnexpectedRenameFailurePreservesOriginalAndTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := []byte(validConfigYAML())
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeAndValidate(original)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = path
	cfg.Port = 7793

	originalRename := renameConfigFile
	renameConfigFile = func(oldPath, newPath string) error {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: syscall.EIO}
	}
	defer func() { renameConfigFile = originalRename }()
	if err := Save(cfg); err == nil || !strings.Contains(err.Error(), "替换配置文件失败") {
		t.Fatalf("Save() error = %v, want unexpected rename failure", err)
	}
	if got := mustReadConfigTestFile(t, path); string(got) != string(original) {
		t.Fatalf("unexpected rename failure changed original config:\n%s", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("complete recovery temp was not preserved: %#v", entries)
	}
}

func TestSaveUnexpectedRenameFailureDoesNotUseDirectFallback(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "config.yaml")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = destination

	err = Save(cfg)
	if err == nil || !strings.Contains(err.Error(), "替换配置文件失败") || strings.Contains(err.Error(), "直接写入") {
		t.Fatalf("Save() error = %v, want unexpected rename failure without direct fallback", err)
	}
}

func mustReadConfigTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestMaxTokensValidation 覆盖三层 maxTokens 的边界。
// 0 必须报错而不是被静默当成「未配置」——这正是这些字段用 *int 的原因。
func TestMaxTokensValidation(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "provider 级 0 报错",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
    maxTokens: 0
routes:
  - match: "*"
    provider: p1
    model: "m"
`,
			wantErr: "providers.p1.maxTokens",
		},
		{
			name: "provider 级负数报错",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
    maxTokens: -1
routes:
  - match: "*"
    provider: p1
    model: "m"
`,
			wantErr: "providers.p1.maxTokens",
		},
		{
			name: "route 级 0 报错",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
routes:
  - match: "*"
    provider: p1
    model: "m"
    maxTokens: 0
`,
			wantErr: `route "*".maxTokens`,
		},
		{
			name: "target 级 0 报错",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
  p2:
    baseUrl: "https://b.example.com"
    apiKey: "k"
    format: anthropic
routes:
  - match: "*"
    targets:
      - provider: p1
        model: "m"
      - provider: p2
        model: "m2"
        maxTokens: 0
`,
			wantErr: `route "*".targets[1].maxTokens`,
		},
		{
			name: "超过上限报错",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
    maxTokens: 2000000
routes:
  - match: "*"
    provider: p1
    model: "m"
`,
			wantErr: "providers.p1.maxTokens",
		},
		{
			name: "三层合法值通过",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
    maxTokens: 8192
  p2:
    baseUrl: "https://b.example.com"
    apiKey: "k"
    format: anthropic
routes:
  - match: "*"
    maxTokens: 16384
    targets:
      - provider: p1
        model: "m"
        maxTokens: 32768
      - provider: p2
        model: "m2"
`,
		},
		{
			name: "全部不配通过（等同未配置）",
			yaml: `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
routes:
  - match: "*"
    provider: p1
    model: "m"
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeAndValidate([]byte(tt.yaml))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过校验，实际: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错含 %q，实际通过", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("错误应含 %q，实际: %v", tt.wantErr, err)
			}
		})
	}
}

// 同 provider/model 的两个候选只要 maxTokens 不同，重复检查仍须拦住。
// Target 带了 *int 字段后不能再直接用结构体做 map 键，否则这条会漏。
func TestDuplicateTargetsDetectedRegardlessOfMaxTokens(t *testing.T) {
	yaml := `
providers:
  p1:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
routes:
  - match: "*"
    targets:
      - provider: p1
        model: "m"
        maxTokens: 8192
      - provider: p1
        model: "m"
        maxTokens: 16384
`
	_, err := DecodeAndValidate([]byte(yaml))
	if err == nil {
		t.Fatal("期望拦住重复候选，实际通过")
	}
	if !strings.Contains(err.Error(), "重复候选") {
		t.Fatalf("错误应提示重复候选，实际: %v", err)
	}
}

func TestTargetEnabledRoundTrip(t *testing.T) {
	const routes = `routes:
  - match: "disabled-*"
    targets:
      - {provider: primary, model: m1, enabled: false}
  - match: "balanced-*"
    strategy: round-robin
    quotaAware: true
    targets:
      - {provider: primary, model: m1, enabled: false}
      - {provider: backup, model: m2, enabled: false}
  - match: "*"
    targets:
      - {provider: primary, model: m1}
      - {provider: backup, model: m2, enabled: true}
`
	cfg, err := DecodeAndValidate([]byte(failoverConfigYAML(routes, "")))
	if err != nil {
		t.Fatalf("全禁用路由应允许保存：%v", err)
	}
	check := func(c *Config) {
		t.Helper()
		if len(c.Routes) != 3 || len(c.Routes[0].Targets) != 1 || len(c.Routes[1].Targets) != 2 || len(c.Routes[2].Targets) != 2 {
			t.Fatalf("路由或候选数量改变：%+v", c.Routes)
		}
		for _, route := range c.Routes[:2] {
			for _, target := range route.Targets {
				if target.IsEnabled() {
					t.Fatalf("路由 %s 的候选禁用状态丢失", route.Match)
				}
			}
		}
		targets := c.Routes[2].Targets
		if targets[0].Enabled != nil || !targets[0].IsEnabled() || !targets[1].IsEnabled() {
			t.Fatalf("省略或显式启用候选时状态异常：%+v", targets)
		}
	}
	check(cfg)
	data, err := yaml.Marshal(cfg.Routes[2].Targets[0])
	if err != nil || strings.Contains(string(data), "enabled") {
		t.Fatalf("省略启停字段时不应写入默认值：%s，%v", data, err)
	}
	data, err = ExportTransfer(cfg, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	document, err := decodeTransfer(data)
	if err != nil {
		t.Fatal(err)
	}
	check(document.config)
}

// TestProviderIsEnabled 锁住三态语义：nil 默认启用、显式 true 启用、显式 false 禁用。
// nil 与 false 必须走不同分支——若哪天把 Enabled 改成值类型，存量配置（全是 nil）
// 会集体变成 false、网关一升级就全线停摆，这条会在那时失败。
func TestProviderIsEnabled(t *testing.T) {
	tests := []struct {
		name  string
		value *bool
		want  bool
	}{
		{name: "未配置默认启用", value: nil, want: true},
		{name: "显式 true 启用", value: boolPtr(true), want: true},
		{name: "显式 false 禁用", value: boolPtr(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Provider{Name: "primary", Enabled: tt.value}
			if got := p.IsEnabled(); got != tt.want {
				t.Fatalf("IsEnabled() = %v, 期望 %v", got, tt.want)
			}
		})
	}

	// nil receiver 判为禁用而不是 panic：候选构建路径上 provider 可能取不到，
	// 那种情况下「不转发」是唯一安全的答案。
	var nilProvider *Provider
	if nilProvider.IsEnabled() {
		t.Fatal("nil provider 应判为禁用")
	}
}

// TestEnabledValidationAcceptsAllThreeStates 校验三种取值都能通过 validate。
// 禁用是软停用状态，不管在 Load 还是 PUT /api/config 都不该报错。
func TestEnabledValidationAcceptsAllThreeStates(t *testing.T) {
	tests := []struct {
		name  string
		block string
	}{
		{name: "不写 enabled", block: ""},
		{name: "enabled: true", block: "\n    enabled: true"},
		{name: "enabled: false", block: "\n    enabled: false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai"+tt.block, 1)
			cfg, err := DecodeAndValidate([]byte(raw))
			if err != nil {
				t.Fatalf("DecodeAndValidate 失败: %v", err)
			}
			wantEnabled := tt.block != "\n    enabled: false"
			if got := cfg.Providers["primary"].IsEnabled(); got != wantEnabled {
				t.Fatalf("IsEnabled() = %v, 期望 %v", got, wantEnabled)
			}
		})
	}
}

// TestDisabledProviderStillPassesRouteAndVisionValidation 锁住「禁用不影响启动与保存」。
//
// validate 同时服务 Load 与 PUT /api/config：在这里对禁用报错会让前端那个开关
// 点不下去（保存即 400），而一旦用户手改 YAML 落了盘，网关就再也起不来了。
// 单 target 路由的唯一目标被禁用，以及 vision provider 被禁用，都留给运行时处理。
func TestDisabledProviderStillPassesRouteAndVisionValidation(t *testing.T) {
	raw := `
providers:
  only:
    baseUrl: "https://a.example.com"
    apiKey: "k"
    format: anthropic
    enabled: false
  visual:
    baseUrl: "https://b.example.com"
    apiKey: "k"
    format: openai
    enabled: false
routes:
  - match: "*"
    provider: only
    model: "m"
    vision:
      provider: visual
      model: "vision-model"
`
	cfg, err := DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("禁用 provider 不应导致校验失败，实际: %v", err)
	}
	if cfg.Providers["only"].IsEnabled() {
		t.Error("only 应为禁用")
	}
	if cfg.Providers["visual"].IsEnabled() {
		t.Error("visual 应为禁用")
	}
}

// TestEnabledOmitEmptyYAML 锁住零值语义：未配置的 enabled 不能被 applyDefaults
// 物化成 true 写回配置文件，否则每次 PUT 保存都给所有 provider 落一行纯噪音。
func TestEnabledOmitEmptyYAML(t *testing.T) {
	cfg, err := DecodeAndValidate([]byte(validConfigYAML()))
	if err != nil {
		t.Fatalf("DecodeAndValidate 失败: %v", err)
	}
	if cfg.Providers["primary"].Enabled != nil {
		t.Fatalf("未配置的 enabled 被物化成 %v", *cfg.Providers["primary"].Enabled)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal 失败: %v", err)
	}
	if strings.Contains(string(out), "enabled: true") {
		t.Fatalf("未配置 enabled 却出现在 YAML 中:\n%s", out)
	}

	// 显式 false 必须落盘，否则重启后禁用状态丢失、流量重新打到停用的上游上。
	rawDisabled := strings.Replace(validConfigYAML(), "    format: openai", "    format: openai\n    enabled: false", 1)
	disabled, err := DecodeAndValidate([]byte(rawDisabled))
	if err != nil {
		t.Fatalf("DecodeAndValidate 失败: %v", err)
	}
	outDisabled, err := yaml.Marshal(disabled)
	if err != nil {
		t.Fatalf("yaml.Marshal 失败: %v", err)
	}
	if !strings.Contains(string(outDisabled), "enabled: false") {
		t.Fatalf("enabled: false 未落盘:\n%s", outDisabled)
	}
}
