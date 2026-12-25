package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const redactionLocalProviders = `  local_private:
    baseUrl: http://10.0.0.5:8000
    format: openai
  local_loopback:
    baseUrl: http://127.0.0.1:8000
    format: openai
  local_disabled:
    baseUrl: http://127.0.0.1:8000
    format: openai
    enabled: false
`

func redactionConfigYAML(routesYAML, extraProviders, redactionBlock string) string {
	return `providers:
  primary:
    baseUrl: https://api.example.com
    format: openai
` + extraProviders + `routes:
` + routesYAML + redactionBlock
}

const defaultRedactionRoutes = `  - match: "*"
    provider: primary
    model: upstream-model
`

func decodeRedactionConfig(redactionBlock, extraProviders string) (*Config, error) {
	return DecodeAndValidate([]byte(redactionConfigYAML(defaultRedactionRoutes, extraProviders, redactionBlock)))
}

func TestRedactionDefaultsAndAccessors(t *testing.T) {
	cfg, err := decodeRedactionConfig(`redaction:
  enabled: true
  policies:
    standard:
      description: "标准"
      categories:
        ip: warn
      customWords:
        - value: "Nightjar"
      customRules:
        - name: "INTERNAL_TOKEN"
          prefix: "corp_tk_"
      neverMask:
        - value: "127.0.0.1"
      semantic:
        enabled: false
      reroute:
        enabled: false
    explicit_false:
      injectPreserveHint: false
      orphanToolAction: warn
      failMode: open
`, "")
	if err != nil {
		t.Fatalf("合法脱敏配置校验失败: %v", err)
	}
	if cfg.Redaction.MaxEntries() != 10000 || cfg.Redaction.TTLSeconds() != 1800 {
		t.Fatalf("兜底还原表默认值不正确: %d %d", cfg.Redaction.MaxEntries(), cfg.Redaction.TTLSeconds())
	}
	policy := cfg.Redaction.Policies["standard"]
	if policy == nil {
		t.Fatal("策略缺失")
	}
	if !policy.PreserveHint() || policy.OrphanAction() != "block" || policy.FailureMode() != "closed" {
		t.Fatalf("策略默认值不正确: preserve=%v orphan=%s fail=%s", policy.PreserveHint(), policy.OrphanAction(), policy.FailureMode())
	}
	if policy.CategoryAction(RedactionCategoryPrivateKey) != RedactionActionRedact ||
		policy.CategoryAction(RedactionCategoryAPIKey) != RedactionActionMask ||
		policy.CategoryAction(RedactionCategoryIP) != RedactionActionWarn ||
		policy.CategoryAction(RedactionCategoryHighEntropy) != RedactionActionOff {
		t.Fatalf("类别动作默认值或覆盖不正确: %#v", policy.Categories)
	}
	// 未配置的类别不物化进 map，避免保存时写出一大堆默认项。
	if len(policy.Categories) != 1 || policy.Categories["ip"] != "warn" {
		t.Fatalf("类别默认动作被物化: %#v", policy.Categories)
	}
	if policy.CustomWords[0].Action != RedactionActionMask || policy.CustomRules[0].Action != RedactionActionMask {
		t.Fatalf("自定义词/规则默认动作不正确: %#v %#v", policy.CustomWords[0], policy.CustomRules[0])
	}
	if policy.Semantic.Timeout() != 4000 || policy.Semantic.MinConfidence() != 0.75 {
		t.Fatalf("语义检测默认值不正确: %d %v", policy.Semantic.Timeout(), policy.Semantic.MinConfidence())
	}
	explicit := cfg.Redaction.Policies["explicit_false"]
	if explicit.PreserveHint() || explicit.OrphanAction() != RedactionOrphanToolActionWarn || explicit.FailureMode() != RedactionFailModeOpen {
		t.Fatalf("显式 false / warn / open 未保留: %#v", explicit)
	}
}

func TestRedactionExplicitVaultValues(t *testing.T) {
	for _, values := range [][2]int{{100, 60}, {100000, 86400}} {
		block := fmt.Sprintf("redaction:\n  enabled: false\n  vaultMaxEntries: %d\n  vaultTTLSeconds: %d\n", values[0], values[1])
		cfg, err := decodeRedactionConfig(block, "")
		if err != nil {
			t.Fatalf("边界值 %v 被拒绝: %v", values, err)
		}
		if cfg.Redaction.MaxEntries() != values[0] || cfg.Redaction.TTLSeconds() != values[1] {
			t.Fatalf("边界值 %v 未保留: %d %d", values, cfg.Redaction.MaxEntries(), cfg.Redaction.TTLSeconds())
		}
	}
}

func TestRedactionValidationRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name       string
		redaction  string
		extra      string
		wantErrSub string
	}{
		{
			name:       "vaultMaxEntries 过小",
			redaction:  "redaction:\n  vaultMaxEntries: 99\n",
			wantErrSub: "vaultMaxEntries",
		},
		{
			name:       "vaultMaxEntries 显式 0",
			redaction:  "redaction:\n  vaultMaxEntries: 0\n",
			wantErrSub: "vaultMaxEntries",
		},
		{
			name:       "vaultMaxEntries 过大",
			redaction:  "redaction:\n  vaultMaxEntries: 100001\n",
			wantErrSub: "vaultMaxEntries",
		},
		{
			name:       "vaultTTLSeconds 过小",
			redaction:  "redaction:\n  vaultTTLSeconds: 59\n",
			wantErrSub: "vaultTTLSeconds",
		},
		{
			name:       "vaultTTLSeconds 显式 0",
			redaction:  "redaction:\n  vaultTTLSeconds: 0\n",
			wantErrSub: "vaultTTLSeconds",
		},
		{
			name:       "vaultTTLSeconds 过大",
			redaction:  "redaction:\n  vaultTTLSeconds: 86401\n",
			wantErrSub: "vaultTTLSeconds",
		},
		{
			name:       "策略名为空",
			redaction:  "redaction:\n  policies:\n    \"\": {}\n",
			wantErrSub: "策略名",
		},
		{
			name:       "策略名含首尾空白",
			redaction:  "redaction:\n  policies:\n    \" standard\": {}\n",
			wantErrSub: "策略名",
		},
		{
			name:       "策略为空对象",
			redaction:  "redaction:\n  policies:\n    empty:\n",
			wantErrSub: "不能为空",
		},
		{
			name:       "defaultPolicy 引用不存在",
			redaction:  "redaction:\n  defaultPolicy: missing\n",
			wantErrSub: "defaultPolicy",
		},
		{
			name:       "未知内置类别",
			redaction:  "redaction:\n  policies:\n    p:\n      categories:\n        ssn: mask\n",
			wantErrSub: "未知内置类别",
		},
		{
			name:       "类别动作非法",
			redaction:  "redaction:\n  policies:\n    p:\n      categories:\n        ip: destroy\n",
			wantErrSub: "categories.ip",
		},
		{
			name:       "类别动作空串",
			redaction:  "redaction:\n  policies:\n    p:\n      categories:\n        ip: \"\"\n",
			wantErrSub: "categories.ip",
		},
		{
			name:       "orphanToolAction 非法",
			redaction:  "redaction:\n  policies:\n    p:\n      orphanToolAction: ignore\n",
			wantErrSub: "orphanToolAction",
		},
		{
			name:       "failMode 非法",
			redaction:  "redaction:\n  policies:\n    p:\n      failMode: silent\n",
			wantErrSub: "failMode",
		},
		{
			name:       "自定义词值为空",
			redaction:  "redaction:\n  policies:\n    p:\n      customWords:\n        - value: \"\"\n",
			wantErrSub: "customWords[0].value",
		},
		{
			name:       "自定义词动作非法",
			redaction:  "redaction:\n  policies:\n    p:\n      customWords:\n        - value: x\n          action: off\n",
			wantErrSub: "customWords[0].action",
		},
		{
			name:       "自定义规则名小写",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: internal\n          prefix: x_\n",
			wantErrSub: "customRules[0].name",
		},
		{
			name:       "自定义规则名太短",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: A\n          prefix: x_\n",
			wantErrSub: "customRules[0].name",
		},
		{
			name:       "自定义规则名太长",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567\n          prefix: x_\n",
			wantErrSub: "customRules[0].name",
		},
		{
			name:       "自定义规则名含连字符",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: A-B\n          prefix: x_\n",
			wantErrSub: "customRules[0].name",
		},
		{
			name:       "自定义规则名与内置类别冲突",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: API_KEY\n          prefix: x_\n",
			wantErrSub: "冲突",
		},
		{
			name:       "自定义规则名与保留类型冲突",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: ENTITY\n          prefix: x_\n",
			wantErrSub: "冲突",
		},
		{
			name:       "自定义规则名重复",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: DUP\n          prefix: a_\n        - name: DUP\n          prefix: b_\n",
			wantErrSub: "重复",
		},
		{
			name:       "自定义规则同时填 prefix 与 pattern",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: BOTH\n          prefix: x_\n          pattern: 'x[0-9]+'\n",
			wantErrSub: "二选一",
		},
		{
			name:       "自定义规则两者都未填",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: NONE\n",
			wantErrSub: "二选一",
		},
		{
			name:       "自定义规则正则不可编译",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: BADRE\n          pattern: '['\n",
			wantErrSub: "RE2",
		},
		{
			name:       "自定义规则正则匹配空串",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: EMPTYMATCH\n          pattern: 'a*'\n",
			wantErrSub: "空字符串",
		},
		{
			name:       "自定义规则正则 ^ 匹配空串",
			redaction:  "redaction:\n  policies:\n    p:\n      customRules:\n        - name: CARET\n          pattern: '^'\n",
			wantErrSub: "空字符串",
		},
		{
			name:       "白名单值为空",
			redaction:  "redaction:\n  policies:\n    p:\n      neverMask:\n        - value: \"\"\n",
			wantErrSub: "neverMask[0].value",
		},
		{
			name:       "白名单正则不可编译",
			redaction:  "redaction:\n  policies:\n    p:\n      neverMask:\n        - value: '('\n          isRegex: true\n",
			wantErrSub: "neverMask[0].value",
		},
		{
			name:       "语义检测模式非法",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        mode: bogus\n",
			wantErrSub: "semantic.mode",
		},
		{
			name:       "语义检测启用但缺 mode",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        endpoint: http://127.0.0.1:5001/analyze\n",
			wantErrSub: "semantic.mode",
		},
		{
			name:       "NER 端点缺失",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: ner_http\n",
			wantErrSub: "semantic.endpoint",
		},
		{
			name:       "NER 端点非法 URL",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: ner_http\n        endpoint: not-a-url\n",
			wantErrSub: "semantic.endpoint",
		},
		{
			name:       "NER 端点非 http",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: ner_http\n        endpoint: ftp://127.0.0.1/analyze\n",
			wantErrSub: "semantic.endpoint",
		},
		{
			name:       "NER 端点公网域名未授权",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: ner_http\n        endpoint: http://example.com/analyze\n",
			wantErrSub: "allowRemoteEndpoint",
		},
		{
			name:       "NER 端点公网 IP 未授权",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: ner_http\n        endpoint: http://8.8.8.8:5001/analyze\n",
			wantErrSub: "allowRemoteEndpoint",
		},
		{
			name:       "语义检测 timeoutMs 过小",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        timeoutMs: 499\n",
			wantErrSub: "timeoutMs",
		},
		{
			name:       "语义检测 timeoutMs 过大",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        timeoutMs: 30001\n",
			wantErrSub: "timeoutMs",
		},
		{
			name:       "语义检测 timeoutMs 显式 0",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        timeoutMs: 0\n",
			wantErrSub: "timeoutMs",
		},
		{
			name:       "语义检测 minScore 过小",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        minScore: 0.09\n",
			wantErrSub: "minScore",
		},
		{
			name:       "语义检测 minScore 过大",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        minScore: 1.01\n",
			wantErrSub: "minScore",
		},
		{
			name:       "语义检测 minScore 显式 0",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        minScore: 0\n",
			wantErrSub: "minScore",
		},
		{
			name:       "语义检测 provider 模式缺 provider",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: provider\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "semantic.provider",
		},
		{
			name:       "语义检测 provider 模式缺 model",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: provider\n        provider: local_private\n",
			extra:      redactionLocalProviders,
			wantErrSub: "semantic.model",
		},
		{
			name:       "语义检测 provider 不存在",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: provider\n        provider: missing\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "未定义的 provider",
		},
		{
			name:       "语义检测 provider 已停用",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: provider\n        provider: local_disabled\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "已停用",
		},
		{
			name:       "语义检测 provider 公网地址未授权",
			redaction:  "redaction:\n  policies:\n    p:\n      semantic:\n        enabled: true\n        mode: provider\n        provider: primary\n        model: m\n",
			wantErrSub: "allowRemoteEndpoint",
		},
		{
			name:       "本地分流启用缺 provider",
			redaction:  "redaction:\n  policies:\n    p:\n      reroute:\n        enabled: true\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "reroute.provider",
		},
		{
			name:       "本地分流启用缺 model",
			redaction:  "redaction:\n  policies:\n    p:\n      reroute:\n        enabled: true\n        provider: local_private\n",
			extra:      redactionLocalProviders,
			wantErrSub: "reroute.model",
		},
		{
			name:       "本地分流 provider 不存在",
			redaction:  "redaction:\n  policies:\n    p:\n      reroute:\n        enabled: true\n        provider: missing\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "未定义的 provider",
		},
		{
			name:       "本地分流 provider 已停用",
			redaction:  "redaction:\n  policies:\n    p:\n      reroute:\n        enabled: true\n        provider: local_disabled\n        model: qwen\n",
			extra:      redactionLocalProviders,
			wantErrSub: "已停用",
		},
		{
			name:       "本地分流 provider 公网地址未授权",
			redaction:  "redaction:\n  policies:\n    p:\n      reroute:\n        enabled: true\n        provider: primary\n        model: m\n",
			wantErrSub: "allowRemoteProvider",
		},
		{
			name:       "Route 绑定策略不存在",
			redaction:  "redaction:\n  policies:\n    p: {}\n",
			wantErrSub: "未定义的脱敏策略",
		},
		{
			name:       "Target 绑定策略不存在",
			redaction:  "redaction:\n  policies:\n    p: {}\n",
			extra:      "",
			wantErrSub: "未定义的脱敏策略",
		},
		{
			name:       "策略包含未知字段",
			redaction:  "redaction:\n  policies:\n    p:\n      bogus: true\n",
			wantErrSub: "bogus",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			routes := defaultRedactionRoutes
			extra := test.extra
			switch test.name {
			case "Route 绑定策略不存在":
				routes = "  - match: \"*\"\n    provider: primary\n    model: m\n    redaction:\n      mode: policy\n      policy: missing\n"
			case "Target 绑定策略不存在":
				routes = "  - match: \"*\"\n    targets:\n      - provider: primary\n        model: m\n        redaction:\n          mode: policy\n          policy: missing\n"
				// 正常 provider 定义不能被 extra 覆盖；仅在未指定时使用标准配置。
				if extra != "" {
					t.Fatal("测试构造错误：extra 不应同时设置")
				}
			}
			_, err := DecodeAndValidate([]byte(redactionConfigYAML(routes, extra, test.redaction)))
			if err == nil {
				t.Fatalf("非法配置未被拒绝: %s", test.name)
			}
			if test.wantErrSub != "" && !strings.Contains(err.Error(), test.wantErrSub) {
				t.Fatalf("错误信息 %q 未包含 %q", err.Error(), test.wantErrSub)
			}
		})
	}
}

func TestRedactionValidationAcceptsTrustedPrivateTargetsAndRemoteOptIn(t *testing.T) {
	privateEndpoints := []string{
		"http://localhost:5001/analyze",
		"http://127.0.0.1:5001/analyze",
		"http://127.9.9.9/analyze",
		"http://[::1]:5001/analyze",
		"http://10.0.1.5:5001/analyze",
		"http://172.16.0.9:5001/analyze",
		"http://192.168.1.9:5001/analyze",
		"http://[fc00::1]:5001/analyze",
		"http://host.docker.internal:5001/analyze",
		"http://ner-service:5001/analyze",
	}
	for _, endpoint := range privateEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			block := fmt.Sprintf(`redaction:
  policies:
    p:
      semantic:
        enabled: true
        mode: ner_http
        endpoint: %q
`, endpoint)
			if _, err := decodeRedactionConfig(block, ""); err != nil {
				t.Fatalf("受信任内网端点被拒绝: %v", err)
			}
		})
	}
	validBlocks := []struct {
		name  string
		block string
		extra string
	}{
		{
			name: "公网 NER 端点显式授权",
			block: `redaction:
  policies:
    p:
      semantic:
        enabled: true
        mode: ner_http
        endpoint: https://ner.example.com/analyze
        allowRemoteEndpoint: true
`,
		},
		{
			name: "Private Provider 语义模式",
			block: `redaction:
  policies:
    p:
      semantic:
        enabled: true
        mode: provider
        provider: local_private
        model: qwen
        timeoutMs: 500
        minScore: 0.1
`,
			extra: redactionLocalProviders,
		},
		{
			name: "公网 Provider 语义模式显式授权",
			block: `redaction:
  policies:
    p:
      semantic:
        enabled: true
        mode: provider
        provider: primary
        model: m
        allowRemoteEndpoint: true
        timeoutMs: 30000
        minScore: 1.0
`,
		},
		{
			name: "Private Provider 本地分流",
			block: `redaction:
  policies:
    p:
      reroute:
        enabled: true
        provider: local_loopback
        model: qwen
`,
			extra: redactionLocalProviders,
		},
		{
			name: "公网 Provider 本地分流显式授权",
			block: `redaction:
  policies:
    p:
      reroute:
        enabled: true
        provider: primary
        model: m
        allowRemoteProvider: true
`,
		},
		{
			name: "合法自定义规则与白名单",
			block: `redaction:
  policies:
    p:
      categories:
        ip: off
        private_key: block
      customWords:
        - value: "Nightjar"
          ignoreCase: true
          wholeWord: true
          action: warn
      customRules:
        - name: INTERNAL_TOKEN
          prefix: "corp_tk_"
          action: redact
        - name: INTERNAL_ID
          pattern: 'INT-[0-9]{6}'
          action: block
      neverMask:
        - value: "127.0.0.1"
          isRegex: false
        - value: 'example\\.invalid'
          isRegex: true
`,
		},
		{
			name: "三层绑定合法引用",
			block: `redaction:
  enabled: true
  defaultPolicy: standard
  policies:
    standard: {}
    strict: {}
`,
		},
	}
	for _, test := range validBlocks {
		t.Run(test.name, func(t *testing.T) {
			if _, err := decodeRedactionConfig(test.block, test.extra); err != nil {
				t.Fatalf("合法配置被拒绝: %v", err)
			}
		})
	}
}

func TestRedactionBindingResolution(t *testing.T) {
	defaultCfg := &Config{Redaction: RedactionConfig{
		DefaultPolicy: "default",
		Policies: map[string]*RedactionPolicy{
			"default": {Description: "default"},
			"p1":      {Description: "p1"},
			"p2":      {Description: "p2"},
			"p3":      {Description: "p3"},
		},
	}}
	providerWith := func(b *RedactionBinding) *Provider { return &Provider{Redaction: b} }
	routeWith := func(b *RedactionBinding) *Route { return &Route{Redaction: b} }
	targetWith := func(b *RedactionBinding) *Target { return &Target{Redaction: b} }
	policyEdge := &RedactionBinding{Mode: "policy", Policy: "p1"}
	policyRoute := &RedactionBinding{Mode: "policy", Policy: "p2"}
	policyTarget := &RedactionBinding{Mode: "policy", Policy: "p3"}
	off := &RedactionBinding{Mode: "off"}
	inherit := &RedactionBinding{}

	tests := []struct {
		name     string
		cfg      *Config
		provider *Provider
		route    *Route
		target   *Target
		wantMode string
		wantName string
	}{
		{name: "全部继承走 defaultPolicy", cfg: defaultCfg, wantMode: "policy", wantName: "default"},
		{name: "无默认策略则关闭", cfg: &Config{}, wantMode: "off"},
		{name: "provider 绑定", cfg: defaultCfg, provider: providerWith(policyEdge), wantMode: "policy", wantName: "p1"},
		{name: "route 覆盖 provider", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(policyRoute), wantMode: "policy", wantName: "p2"},
		{name: "target 覆盖 route 与 provider", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(policyRoute), target: targetWith(policyTarget), wantMode: "policy", wantName: "p3"},
		{name: "target 显式关闭覆盖上层", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(policyRoute), target: targetWith(off), wantMode: "off"},
		{name: "target 继承回落到 route", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(policyRoute), target: targetWith(inherit), wantMode: "policy", wantName: "p2"},
		{name: "route 显式关闭覆盖 provider", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(off), wantMode: "off"},
		{name: "route 继承回落到 provider", cfg: defaultCfg, provider: providerWith(policyEdge), route: routeWith(inherit), wantMode: "policy", wantName: "p1"},
		{name: "provider 显式关闭覆盖 defaultPolicy", cfg: defaultCfg, provider: providerWith(off), wantMode: "off"},
		{name: "provider 绑定覆盖 defaultPolicy", cfg: defaultCfg, provider: providerWith(policyEdge), wantMode: "policy", wantName: "p1"},
		{name: "defaultPolicy 为空且目标关闭", cfg: &Config{Redaction: RedactionConfig{}}, target: targetWith(off), wantMode: "off"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			binding := ResolveRedactionBinding(test.cfg, test.provider, test.route, test.target)
			if binding.Mode != test.wantMode || binding.Policy != test.wantName {
				t.Fatalf("ResolveRedactionBinding = %#v, want mode=%q policy=%q", binding, test.wantMode, test.wantName)
			}
			name := ResolveRedactionPolicyName(test.cfg, test.provider, test.route, test.target)
			if name != test.wantName {
				t.Fatalf("ResolveRedactionPolicyName = %q, want %q", name, test.wantName)
			}
			policy := ResolveRedactionPolicy(test.cfg, test.provider, test.route, test.target)
			if test.wantName == "" {
				if policy != nil {
					t.Fatalf("关闭时策略应为 nil，得到 %#v", policy)
				}
				return
			}
			if policy == nil || policy != test.cfg.Redaction.Policies[test.wantName] {
				t.Fatalf("ResolveRedactionPolicy 返回错误策略: %#v", policy)
			}
		})
	}

	// 全局 enabled 只控制是否执行，不影响绑定解析；调用方需自行检查开关。
	disabled := &Config{Redaction: RedactionConfig{Enabled: false, DefaultPolicy: "p1", Policies: defaultCfg.Redaction.Policies}}
	if name := ResolveRedactionPolicyName(disabled, nil, nil, nil); name != "p1" {
		t.Fatalf("全局开关不应改变绑定解析结果: %q", name)
	}
}

func TestRedactionBindingShapeValidationForFragments(t *testing.T) {
	// 片段校验没有目标配置上下文，只校验绑定语法，不校验策略引用是否存在。
	if err := validateRoute(nil, &Route{Match: "*", Provider: "primary", Model: "m", Redaction: &RedactionBinding{Mode: "policy", Policy: "missing"}}); err != nil {
		t.Fatalf("片段校验不应检查策略存在性: %v", err)
	}
	if err := validateRoute(nil, &Route{Match: "*", Provider: "primary", Model: "m", Redaction: &RedactionBinding{Mode: "bogus"}}); err == nil {
		t.Fatal("片段校验应拒绝非法绑定模式")
	}
	if err := validateRoute(nil, &Route{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", Redaction: &RedactionBinding{Mode: "policy"}}}}); err == nil {
		t.Fatal("片段校验应拒绝 mode=policy 但缺少 policy")
	}
}

func TestRedactionProviderBindingValidation(t *testing.T) {
	build := func(binding, redaction string) string {
		return `providers:
  primary:
    baseUrl: https://api.example.com
    format: openai
    redaction:
` + binding + `routes:
  - match: "*"
    provider: primary
    model: m
` + redaction
	}
	policies := "redaction:\n  policies:\n    p: {}\n"
	invalid := []struct {
		name       string
		binding    string
		wantErrSub string
	}{
		{name: "mode 非法", binding: "      mode: on\n", wantErrSub: "providers.primary.redaction.mode"},
		{name: "策略不存在", binding: "      mode: policy\n      policy: missing\n", wantErrSub: "未定义的脱敏策略"},
		{name: "mode=policy 缺 policy", binding: "      mode: policy\n", wantErrSub: "redaction.policy"},
		{name: "off 却填 policy", binding: "      mode: off\n      policy: p\n", wantErrSub: "不能填写 policy"},
		{name: "继承却填 policy", binding: "      policy: p\n", wantErrSub: "不能填写 policy"},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeAndValidate([]byte(build(test.binding, policies)))
			if err == nil || !strings.Contains(err.Error(), test.wantErrSub) {
				t.Fatalf("错误 %v 未包含 %q", err, test.wantErrSub)
			}
		})
	}
	if _, err := DecodeAndValidate([]byte(build("      mode: policy\n      policy: p\n", policies))); err != nil {
		t.Fatalf("合法 Provider 绑定被拒绝: %v", err)
	}
	if _, err := DecodeAndValidate([]byte(build("      mode: off\n", policies))); err != nil {
		t.Fatalf("合法 Provider 显式关闭被拒绝: %v", err)
	}
}

func TestRedactionThreeLayerBindingsValidAndResolvable(t *testing.T) {
	doc := `providers:
  primary:
    baseUrl: https://api.example.com
    format: openai
    redaction:
      mode: policy
      policy: standard
routes:
  - match: "inherit-*"
    provider: primary
    model: m
  - match: "off-*"
    provider: primary
    model: m
    redaction:
      mode: off
  - match: "route-*"
    provider: primary
    model: m
    redaction:
      mode: policy
      policy: strict
  - match: "target-*"
    targets:
      - provider: primary
        model: m1
        redaction:
          mode: policy
          policy: standard
      - provider: primary
        model: m2
        redaction:
          mode: off
redaction:
  enabled: true
  defaultPolicy: standard
  policies:
    standard: {}
    strict: {}
`
	cfg, err := DecodeAndValidate([]byte(doc))
	if err != nil {
		t.Fatalf("合法三层绑定配置被拒绝: %v", err)
	}
	provider := cfg.Providers["primary"]
	if got := ResolveRedactionPolicyName(cfg, provider, &cfg.Routes[0], nil); got != "standard" {
		t.Fatalf("继承路由应使用 provider 绑定，得到 %q", got)
	}
	if got := ResolveRedactionPolicyName(cfg, provider, &cfg.Routes[1], nil); got != "" {
		t.Fatalf("route 显式关闭应生效，得到 %q", got)
	}
	if got := ResolveRedactionPolicyName(cfg, provider, &cfg.Routes[2], nil); got != "strict" {
		t.Fatalf("route 绑定应覆盖 provider，得到 %q", got)
	}
	if got := ResolveRedactionPolicyName(cfg, provider, &cfg.Routes[3], &cfg.Routes[3].Targets[0]); got != "standard" {
		t.Fatalf("target 绑定应生效，得到 %q", got)
	}
	if got := ResolveRedactionPolicyName(cfg, provider, &cfg.Routes[3], &cfg.Routes[3].Targets[1]); got != "" {
		t.Fatalf("target 显式关闭应生效，得到 %q", got)
	}
}

func TestIsRedactionPrivateHost(t *testing.T) {
	cases := map[string]bool{
		"localhost":                  true,
		"LOCALHOST.":                 true,
		"host.docker.internal":       true,
		"127.0.0.1":                  true,
		"127.9.9.9":                  true,
		"::1":                        true,
		"::ffff:127.0.0.1":           true,
		"10.0.0.1":                   true,
		"172.16.0.1":                 true,
		"172.31.255.255":             true,
		"192.168.1.1":                true,
		"fc00::1":                    true,
		"fd12:3456::1":               true,
		"ner-service":                true,
		"ollama":                     true,
		"example.com":                false,
		"8.8.8.8":                    false,
		"172.32.0.1":                 false,
		"193.168.1.1":                false,
		"0.0.0.0":                    false,
		"host.docker.internal.local": false,
	}
	for host, want := range cases {
		if got := isRedactionPrivateHost(host); got != want {
			t.Errorf("isRedactionPrivateHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestRedactionBindingJSONTags(t *testing.T) {
	encoded, err := json.Marshal(RedactionBinding{Mode: "policy", Policy: "standard"})
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"mode":"policy","policy":"standard"}` {
		t.Fatalf("JSON 字段名不符合契约: %s", encoded)
	}
	encoded, err = json.Marshal(RedactionBinding{Mode: "off"})
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"mode":"off"}` {
		t.Fatalf("空 policy 应省略: %s", encoded)
	}
}
