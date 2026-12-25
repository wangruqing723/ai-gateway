package config

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 配置常量集中在此，供 applyDefaults、访问器与校验共用一处来源。
const (
	// RedactionModeInherit 表示继承上层绑定（target > route > provider > defaultPolicy）。
	RedactionModeInherit = ""
	// RedactionModeOff 表示显式关闭脱敏，不再继承 defaultPolicy。
	RedactionModeOff = "off"
	// RedactionModePolicy 表示绑定命名策略。
	RedactionModePolicy = "policy"

	// 类别与自定义规则的脱敏动作。
	RedactionActionMask   = "mask"   // 可逆占位符
	RedactionActionRedact = "redact" // 不可逆掩码
	RedactionActionWarn   = "warn"   // 仅告警放行
	RedactionActionBlock  = "block"  // 拦截请求
	RedactionActionOff    = "off"    // 关闭该类检测

	// 工具调用参数出现孤儿占位符或不可逆掩码时的动作。
	RedactionOrphanToolActionBlock = "block"
	RedactionOrphanToolActionWarn  = "warn"

	// 脱敏引擎异常时的失败策略；默认 closed（Fail-Closed）。
	RedactionFailModeClosed = "closed"
	RedactionFailModeOpen   = "open"

	// Layer 2 语义检测后端模式。
	RedactionSemanticModeNERHTTP  = "ner_http"
	RedactionSemanticModeProvider = "provider"

	// 内置检测类别名（配置中 categories 的键）。
	RedactionCategoryPrivateKey  = "private_key"
	RedactionCategoryAPIKey      = "api_key"
	RedactionCategoryJWT         = "jwt"
	RedactionCategoryConnStr     = "conn_str"
	RedactionCategorySecretKV    = "secret_kv"
	RedactionCategoryIP          = "ip"
	RedactionCategoryEmail       = "email"
	RedactionCategoryPhone       = "phone"
	RedactionCategoryIDCard      = "id_card"
	RedactionCategoryBankCard    = "bank_card"
	RedactionCategoryHighEntropy = "high_entropy"
	RedactionCategoryHomePath    = "home_path"
	RedactionCategoryMAC         = "mac"

	// 默认值集中定义，供 applyDefaults 与只读访问器共用。
	DefaultRedactionVaultMaxEntries   = 10000
	DefaultRedactionVaultTTLSeconds   = 1800
	DefaultRedactionSemanticTimeoutMs = 4000
	DefaultRedactionSemanticMinScore  = 0.75

	minRedactionVaultMaxEntries     = 100
	maxRedactionVaultMaxEntries     = 100000
	minRedactionVaultTTLSeconds     = 60
	maxRedactionVaultTTLSeconds     = 86400
	minRedactionSemanticTimeoutMs   = 500
	maxRedactionSemanticTimeoutMs   = 30000
	minRedactionSemanticMinScore    = 0.1
	maxRedactionSemanticMinScore    = 1.0
	maxRedactionPolicyNameRunes     = 64
	minRedactionCustomRuleNameBytes = 2
	maxRedactionCustomRuleNameBytes = 32
)

// redactionCategoryDefaults 是内置类别未配置时采用的动作。
// 高置信度类别默认开启；易误伤类别（高熵串、本地家目录路径、MAC 地址）默认关闭。
var redactionCategoryDefaults = map[string]string{
	RedactionCategoryPrivateKey:  RedactionActionRedact,
	RedactionCategoryAPIKey:      RedactionActionMask,
	RedactionCategoryJWT:         RedactionActionMask,
	RedactionCategoryConnStr:     RedactionActionMask,
	RedactionCategorySecretKV:    RedactionActionMask,
	RedactionCategoryIP:          RedactionActionMask,
	RedactionCategoryEmail:       RedactionActionMask,
	RedactionCategoryPhone:       RedactionActionMask,
	RedactionCategoryIDCard:      RedactionActionMask,
	RedactionCategoryBankCard:    RedactionActionMask,
	RedactionCategoryHighEntropy: RedactionActionOff,
	RedactionCategoryHomePath:    RedactionActionOff,
	RedactionCategoryMAC:         RedactionActionOff,
}

// redactionReservedKinds 是自定义规则名不得占用的占位符类型：
// 内置类别对应的大写类型，以及语义识别 / 自定义词表使用的保留类型。
var redactionReservedKinds = map[string]struct{}{
	"PRIVATE_KEY":  {},
	"API_KEY":      {},
	"JWT":          {},
	"CONN_STR":     {},
	"SECRET_KV":    {},
	"IP":           {},
	"EMAIL":        {},
	"PHONE":        {},
	"ID_CARD":      {},
	"BANK_CARD":    {},
	"HIGH_ENTROPY": {},
	"HOME_PATH":    {},
	"MAC":          {},
	"TERM":         {},
	"ENTITY":       {},
}

// RedactionConfig 是顶层请求敏感信息脱敏配置。
type RedactionConfig struct {
	// Enabled 是全局紧急总开关；false 时保留所有策略与绑定但不执行脱敏。
	Enabled bool `yaml:"enabled" json:"enabled"`
	// DefaultPolicy 是未显式绑定时的默认策略名；空字符串表示默认不脱敏。
	DefaultPolicy string `yaml:"defaultPolicy,omitempty" json:"defaultPolicy,omitempty"`
	// VaultMaxEntries 是进程内兜底还原表 LRU 上限；nil 表示使用默认 10000。
	VaultMaxEntries *int `yaml:"vaultMaxEntries,omitempty" json:"vaultMaxEntries,omitempty"`
	// VaultTTLSeconds 是兜底还原表 TTL 秒数；nil 表示使用默认 1800。
	VaultTTLSeconds *int `yaml:"vaultTTLSeconds,omitempty" json:"vaultTTLSeconds,omitempty"`
	// Policies 是命名脱敏策略集合。
	Policies map[string]*RedactionPolicy `yaml:"policies,omitempty" json:"policies,omitempty"`
}

// RedactionPolicy 是一份命名脱敏策略。
type RedactionPolicy struct {
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// SkipSystem 为 true 时跳过 system / instructions 以保护固定前缀缓存。
	SkipSystem bool `yaml:"skipSystem,omitempty" json:"skipSystem,omitempty"`
	// InjectPreserveHint 在实际发生可逆替换时注入简短保留指令；默认 true。
	// 用 *bool 区分「未写」与「显式 false」，nil 是长期存在的合法终态。
	InjectPreserveHint *bool `yaml:"injectPreserveHint,omitempty" json:"injectPreserveHint,omitempty"`
	// OrphanToolAction 是工具参数出现孤儿占位符 / 不可逆掩码时的动作，默认 block。
	OrphanToolAction string `yaml:"orphanToolAction,omitempty" json:"orphanToolAction,omitempty"`
	// FailMode 是脱敏异常时的失败策略，默认 closed；open 仅允许显式配置。
	FailMode string `yaml:"failMode,omitempty" json:"failMode,omitempty"`
	// Categories 覆盖内置类别动作；未配置的类别走 redactionCategoryDefaults。
	Categories map[string]string `yaml:"categories,omitempty" json:"categories,omitempty"`
	// CustomWords 是字面敏感词表。
	CustomWords []RedactionCustomWord `yaml:"customWords,omitempty" json:"customWords,omitempty"`
	// CustomRules 是用户自定义前缀 / RE2 正则规则。
	CustomRules []RedactionCustomRule `yaml:"customRules,omitempty" json:"customRules,omitempty"`
	// NeverMask 是白名单（字面量或正则），命中后豁免一切检测。
	NeverMask []RedactionNeverMask `yaml:"neverMask,omitempty" json:"neverMask,omitempty"`
	// Semantic 是可选 Layer 2 语义模型增强。
	Semantic *RedactionSemanticConfig `yaml:"semantic,omitempty" json:"semantic,omitempty"`
	// Reroute 是可选敏感请求本地分流。
	Reroute *RedactionRerouteConfig `yaml:"reroute,omitempty" json:"reroute,omitempty"`
}

// RedactionCustomWord 是自定义敏感词。
type RedactionCustomWord struct {
	Value      string `yaml:"value" json:"value"`
	IgnoreCase bool   `yaml:"ignoreCase,omitempty" json:"ignoreCase,omitempty"`
	WholeWord  bool   `yaml:"wholeWord,omitempty" json:"wholeWord,omitempty"`
	Action     string `yaml:"action,omitempty" json:"action,omitempty"`
}

// RedactionCustomRule 是自定义前缀或正则规则。
type RedactionCustomRule struct {
	Name    string `yaml:"name" json:"name"`
	Prefix  string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Pattern string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	Action  string `yaml:"action,omitempty" json:"action,omitempty"`
}

// RedactionNeverMask 是白名单条目。
type RedactionNeverMask struct {
	Value   string `yaml:"value" json:"value"`
	IsRegex bool   `yaml:"isRegex,omitempty" json:"isRegex,omitempty"`
}

// RedactionSemanticConfig 是 Layer 2 语义检测配置。
type RedactionSemanticConfig struct {
	Enabled             bool     `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Mode                string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	Endpoint            string   `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Provider            string   `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model               string   `yaml:"model,omitempty" json:"model,omitempty"`
	TimeoutMs           *int     `yaml:"timeoutMs,omitempty" json:"timeoutMs,omitempty"`
	MinScore            *float64 `yaml:"minScore,omitempty" json:"minScore,omitempty"`
	AllowRemoteEndpoint bool     `yaml:"allowRemoteEndpoint,omitempty" json:"allowRemoteEndpoint,omitempty"`
	FallbackToRules     bool     `yaml:"fallbackToRules,omitempty" json:"fallbackToRules,omitempty"`
}

// RedactionRerouteConfig 是敏感请求本地分流配置。
type RedactionRerouteConfig struct {
	Enabled             bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Provider            string `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model               string `yaml:"model,omitempty" json:"model,omitempty"`
	AllowRemoteProvider bool   `yaml:"allowRemoteProvider,omitempty" json:"allowRemoteProvider,omitempty"`
}

// RedactionBinding 是 Provider / Route / Target 三层的脱敏策略绑定。
// 覆盖优先级：target > route > provider > redaction.defaultPolicy。
type RedactionBinding struct {
	// Mode 取 ""（继承上层）| "off"（显式关闭）| "policy"（绑定命名策略）。
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Policy 仅在 mode == "policy" 时填写，且必须存在于 redaction.policies。
	Policy string `yaml:"policy,omitempty" json:"policy,omitempty"`
}

// MaxEntries 返回兜底还原表 LRU 上限；未配置时使用默认值。
func (c *RedactionConfig) MaxEntries() int {
	if c == nil {
		return DefaultRedactionVaultMaxEntries
	}
	return IntOr(c.VaultMaxEntries, DefaultRedactionVaultMaxEntries)
}

// TTLSeconds 返回兜底还原表 TTL 秒数；未配置时使用默认值。
func (c *RedactionConfig) TTLSeconds() int {
	if c == nil {
		return DefaultRedactionVaultTTLSeconds
	}
	return IntOr(c.VaultTTLSeconds, DefaultRedactionVaultTTLSeconds)
}

// PreserveHint 返回是否在可逆替换后注入保留指令；未配置时默认 true。
func (p *RedactionPolicy) PreserveHint() bool {
	if p == nil {
		return true
	}
	return BoolOr(p.InjectPreserveHint, true)
}

// OrphanAction 返回孤儿占位符动作；未配置时默认 block。
func (p *RedactionPolicy) OrphanAction() string {
	if p == nil || p.OrphanToolAction == "" {
		return RedactionOrphanToolActionBlock
	}
	return p.OrphanToolAction
}

// FailureMode 返回脱敏异常失败策略；未配置时默认 closed。
func (p *RedactionPolicy) FailureMode() string {
	if p == nil || p.FailMode == "" {
		return RedactionFailModeClosed
	}
	return p.FailMode
}

// CategoryAction 返回指定内置类别的最终生效动作（策略覆盖优先，其次内置默认）。
func (p *RedactionPolicy) CategoryAction(category string) string {
	if p != nil && p.Categories != nil {
		if action, ok := p.Categories[category]; ok && action != "" {
			return action
		}
	}
	return redactionCategoryDefaults[category]
}

// Timeout 返回语义检测超时毫秒数；未配置时默认 4000。
func (s *RedactionSemanticConfig) Timeout() int {
	if s == nil {
		return DefaultRedactionSemanticTimeoutMs
	}
	return IntOr(s.TimeoutMs, DefaultRedactionSemanticTimeoutMs)
}

// MinConfidence 返回语义检测置信度阈值；未配置时默认 0.75。
func (s *RedactionSemanticConfig) MinConfidence() float64 {
	if s == nil || s.MinScore == nil {
		return DefaultRedactionSemanticMinScore
	}
	return *s.MinScore
}

// applyRedactionDefaults 只在字段未设置时填默认值，不物化类别默认动作。
func applyRedactionDefaults(r *RedactionConfig) {
	if r == nil {
		return
	}
	if r.VaultMaxEntries == nil {
		r.VaultMaxEntries = intPtr(DefaultRedactionVaultMaxEntries)
	}
	if r.VaultTTLSeconds == nil {
		r.VaultTTLSeconds = intPtr(DefaultRedactionVaultTTLSeconds)
	}
	for _, policy := range r.Policies {
		if policy == nil {
			continue
		}
		if policy.InjectPreserveHint == nil {
			policy.InjectPreserveHint = boolPtr(true)
		}
		if policy.OrphanToolAction == "" {
			policy.OrphanToolAction = RedactionOrphanToolActionBlock
		}
		if policy.FailMode == "" {
			policy.FailMode = RedactionFailModeClosed
		}
		for i := range policy.CustomWords {
			if policy.CustomWords[i].Action == "" {
				policy.CustomWords[i].Action = RedactionActionMask
			}
		}
		for i := range policy.CustomRules {
			if policy.CustomRules[i].Action == "" {
				policy.CustomRules[i].Action = RedactionActionMask
			}
		}
		if policy.Semantic != nil {
			if policy.Semantic.TimeoutMs == nil {
				policy.Semantic.TimeoutMs = intPtr(DefaultRedactionSemanticTimeoutMs)
			}
			if policy.Semantic.MinScore == nil {
				minScore := DefaultRedactionSemanticMinScore
				policy.Semantic.MinScore = &minScore
			}
		}
	}
}

// ResolveRedactionBinding 按 target > route > provider > redaction.defaultPolicy
// 解析候选最终生效的绑定。返回的 Mode 只会是 off 或 policy；显式 off 优先于 defaultPolicy。
// 注意本函数不检查全局 enabled 开关，调用方应另行判断 cfg.Redaction.Enabled。
func ResolveRedactionBinding(c *Config, provider *Provider, route *Route, target *Target) RedactionBinding {
	var layers [3]*RedactionBinding
	if target != nil {
		layers[0] = target.Redaction
	}
	if route != nil {
		layers[1] = route.Redaction
	}
	if provider != nil {
		layers[2] = provider.Redaction
	}
	for _, binding := range layers {
		if binding == nil || binding.Mode == RedactionModeInherit {
			continue
		}
		if binding.Mode == RedactionModePolicy {
			return RedactionBinding{Mode: RedactionModePolicy, Policy: binding.Policy}
		}
		// 校验保证 mode 只会是 off / policy；其余值按显式关闭处理，避免意外放行。
		return RedactionBinding{Mode: RedactionModeOff}
	}
	if c != nil && c.Redaction.DefaultPolicy != "" {
		return RedactionBinding{Mode: RedactionModePolicy, Policy: c.Redaction.DefaultPolicy}
	}
	return RedactionBinding{Mode: RedactionModeOff}
}

// ResolveRedactionPolicyName 返回候选最终生效的命名策略名；关闭或未绑定任何策略时返回空串。
func ResolveRedactionPolicyName(c *Config, provider *Provider, route *Route, target *Target) string {
	binding := ResolveRedactionBinding(c, provider, route, target)
	if binding.Mode != RedactionModePolicy {
		return ""
	}
	return binding.Policy
}

// ResolveRedactionPolicy 返回候选最终生效的策略对象；关闭、未绑定或策略不存在时返回 nil。
func ResolveRedactionPolicy(c *Config, provider *Provider, route *Route, target *Target) *RedactionPolicy {
	name := ResolveRedactionPolicyName(c, provider, route, target)
	if name == "" || c == nil {
		return nil
	}
	return c.Redaction.Policies[name]
}

// validateRedactionBindingShape 只校验绑定自身语法（mode 与 policy 的一致性），
// 不检查策略引用是否存在；供单 provider / 单路由片段校验复用。
func validateRedactionBindingShape(label string, binding *RedactionBinding) error {
	if binding == nil {
		return nil
	}
	switch binding.Mode {
	case RedactionModeInherit:
		if binding.Policy != "" {
			return fmt.Errorf("%s.mode 为空（继承）时不能填写 policy", label)
		}
	case RedactionModeOff:
		if binding.Policy != "" {
			return fmt.Errorf("%s.mode 为 off 时不能填写 policy", label)
		}
	case RedactionModePolicy:
		if !validRedactionPolicyName(binding.Policy) {
			return fmt.Errorf("%s.policy 在 mode: policy 时必填，且须为不含首尾空白的非空策略名", label)
		}
	default:
		return fmt.Errorf("%s.mode 须为空（继承）、%s 或 %s", label, RedactionModeOff, RedactionModePolicy)
	}
	return nil
}

func validRedactionPolicyName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name || hasControlCharacter(name) {
		return false
	}
	return utf8.RuneCountInString(name) <= maxRedactionPolicyNameRunes
}

func validRedactionCategory(category string) bool {
	_, ok := redactionCategoryDefaults[category]
	return ok
}

func validRedactionCustomAction(action string) bool {
	switch action {
	case RedactionActionMask, RedactionActionRedact, RedactionActionWarn, RedactionActionBlock:
		return true
	default:
		return false
	}
}

func validRedactionCategoryAction(action string) bool {
	if action == RedactionActionOff {
		return true
	}
	return validRedactionCustomAction(action)
}

func validRedactionRuleName(name string) bool {
	if len(name) < minRedactionCustomRuleNameBytes || len(name) > maxRedactionCustomRuleNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
			continue
		}
		return false
	}
	return true
}

// validateRedaction 校验顶层 redaction 配置、全部命名策略与三层绑定引用。
func validateRedaction(c *Config) error {
	r := &c.Redaction
	if entries := r.MaxEntries(); entries < minRedactionVaultMaxEntries || entries > maxRedactionVaultMaxEntries {
		return fmt.Errorf("redaction.vaultMaxEntries 应在 %d-%d 之间", minRedactionVaultMaxEntries, maxRedactionVaultMaxEntries)
	}
	if ttl := r.TTLSeconds(); ttl < minRedactionVaultTTLSeconds || ttl > maxRedactionVaultTTLSeconds {
		return fmt.Errorf("redaction.vaultTTLSeconds 应在 %d-%d 之间", minRedactionVaultTTLSeconds, maxRedactionVaultTTLSeconds)
	}
	for name, policy := range r.Policies {
		if !validRedactionPolicyName(name) {
			return fmt.Errorf("redaction.policies 的策略名 %q 不合法（须非空、无首尾空白且不超过 %d 个字符）", name, maxRedactionPolicyNameRunes)
		}
		if policy == nil {
			return fmt.Errorf("redaction.policies.%s 不能为空", name)
		}
		if err := validateRedactionPolicy(c, "redaction.policies."+name, policy); err != nil {
			return err
		}
	}
	if r.DefaultPolicy != "" {
		if !validRedactionPolicyName(r.DefaultPolicy) {
			return fmt.Errorf("redaction.defaultPolicy 的策略名 %q 不合法", r.DefaultPolicy)
		}
		if _, ok := r.Policies[r.DefaultPolicy]; !ok {
			return fmt.Errorf("redaction.defaultPolicy 引用了未定义的策略: %s", r.DefaultPolicy)
		}
	}
	return validateRedactionBindingRefs(c)
}

func validateRedactionPolicy(c *Config, label string, p *RedactionPolicy) error {
	if p.OrphanToolAction != "" && p.OrphanToolAction != RedactionOrphanToolActionBlock && p.OrphanToolAction != RedactionOrphanToolActionWarn {
		return fmt.Errorf("%s.orphanToolAction 须为 %s 或 %s", label, RedactionOrphanToolActionBlock, RedactionOrphanToolActionWarn)
	}
	if p.FailMode != "" && p.FailMode != RedactionFailModeClosed && p.FailMode != RedactionFailModeOpen {
		return fmt.Errorf("%s.failMode 须为 %s 或 %s", label, RedactionFailModeClosed, RedactionFailModeOpen)
	}
	for category, action := range p.Categories {
		if !validRedactionCategory(category) {
			return fmt.Errorf("%s.categories 包含未知内置类别: %s", label, category)
		}
		if !validRedactionCategoryAction(action) {
			return fmt.Errorf("%s.categories.%s 动作须为 mask、redact、warn、block 或 off", label, category)
		}
	}
	for i, word := range p.CustomWords {
		wordLabel := fmt.Sprintf("%s.customWords[%d]", label, i)
		if strings.TrimSpace(word.Value) == "" || hasControlCharacter(word.Value) {
			return fmt.Errorf("%s.value 不能为空且不能包含控制字符", wordLabel)
		}
		if word.Action != "" && !validRedactionCustomAction(word.Action) {
			return fmt.Errorf("%s.action 须为 mask、redact、warn 或 block", wordLabel)
		}
	}
	seenRuleNames := make(map[string]struct{}, len(p.CustomRules))
	for i, rule := range p.CustomRules {
		ruleLabel := fmt.Sprintf("%s.customRules[%d]", label, i)
		if !validRedactionRuleName(rule.Name) {
			return fmt.Errorf("%s.name 须为 %d-%d 位大写字母、数字或下划线（[A-Z0-9_]）", ruleLabel, minRedactionCustomRuleNameBytes, maxRedactionCustomRuleNameBytes)
		}
		if _, reserved := redactionReservedKinds[rule.Name]; reserved {
			return fmt.Errorf("%s.name %s 与内置类别或保留类型冲突", ruleLabel, rule.Name)
		}
		if _, duplicate := seenRuleNames[rule.Name]; duplicate {
			return fmt.Errorf("%s.name 重复: %s", ruleLabel, rule.Name)
		}
		seenRuleNames[rule.Name] = struct{}{}
		hasPrefix := rule.Prefix != ""
		hasPattern := rule.Pattern != ""
		if hasPrefix == hasPattern {
			return fmt.Errorf("%s 须在 prefix 与 pattern 中二选一填写", ruleLabel)
		}
		if hasPrefix {
			if strings.TrimSpace(rule.Prefix) == "" || hasControlCharacter(rule.Prefix) {
				return fmt.Errorf("%s.prefix 不能只含空白或包含控制字符", ruleLabel)
			}
		} else {
			re, err := regexp.Compile(rule.Pattern)
			if err != nil {
				return fmt.Errorf("%s.pattern 无法编译为 RE2 正则", ruleLabel)
			}
			// 能匹配空串的正则会命中任意位置，会导致全量误伤，必须拒绝。
			if re.MatchString("") {
				return fmt.Errorf("%s.pattern 不能匹配空字符串", ruleLabel)
			}
		}
		if rule.Action != "" && !validRedactionCustomAction(rule.Action) {
			return fmt.Errorf("%s.action 须为 mask、redact、warn 或 block", ruleLabel)
		}
	}
	for i, entry := range p.NeverMask {
		entryLabel := fmt.Sprintf("%s.neverMask[%d]", label, i)
		if strings.TrimSpace(entry.Value) == "" || hasControlCharacter(entry.Value) {
			return fmt.Errorf("%s.value 不能为空且不能包含控制字符", entryLabel)
		}
		if entry.IsRegex {
			if _, err := regexp.Compile(entry.Value); err != nil {
				return fmt.Errorf("%s.value 无法编译为 RE2 正则", entryLabel)
			}
		}
	}
	if p.Semantic != nil {
		if err := validateRedactionSemantic(c, label+".semantic", p.Semantic); err != nil {
			return err
		}
	}
	if p.Reroute != nil {
		if err := validateRedactionReroute(c, label+".reroute", p.Reroute); err != nil {
			return err
		}
	}
	return nil
}

func validateRedactionSemantic(c *Config, label string, s *RedactionSemanticConfig) error {
	if s.Mode != "" && s.Mode != RedactionSemanticModeNERHTTP && s.Mode != RedactionSemanticModeProvider {
		return fmt.Errorf("%s.mode 须为 %s 或 %s", label, RedactionSemanticModeNERHTTP, RedactionSemanticModeProvider)
	}
	if s.TimeoutMs != nil && (*s.TimeoutMs < minRedactionSemanticTimeoutMs || *s.TimeoutMs > maxRedactionSemanticTimeoutMs) {
		return fmt.Errorf("%s.timeoutMs 应在 %d-%d 之间", label, minRedactionSemanticTimeoutMs, maxRedactionSemanticTimeoutMs)
	}
	if s.MinScore != nil {
		if math.IsNaN(*s.MinScore) || math.IsInf(*s.MinScore, 0) || *s.MinScore < minRedactionSemanticMinScore || *s.MinScore > maxRedactionSemanticMinScore {
			return fmt.Errorf("%s.minScore 应在 %.2f-%.2f 之间", label, minRedactionSemanticMinScore, maxRedactionSemanticMinScore)
		}
	}
	if !s.Enabled {
		return nil
	}
	switch s.Mode {
	case "":
		return fmt.Errorf("%s.mode 在启用语义检测时必填，须为 %s 或 %s", label, RedactionSemanticModeNERHTTP, RedactionSemanticModeProvider)
	case RedactionSemanticModeNERHTTP:
		if err := validateRedactionEndpoint(label+".endpoint", s.Endpoint, s.AllowRemoteEndpoint, label+".allowRemoteEndpoint"); err != nil {
			return err
		}
	case RedactionSemanticModeProvider:
		if strings.TrimSpace(s.Provider) == "" {
			return fmt.Errorf("%s.provider 在 mode: %s 时必填", label, RedactionSemanticModeProvider)
		}
		if strings.TrimSpace(s.Model) == "" {
			return fmt.Errorf("%s.model 在 mode: %s 时必填", label, RedactionSemanticModeProvider)
		}
		if err := validateRedactionProviderRef(c, label+".provider", s.Provider, s.AllowRemoteEndpoint, label+".allowRemoteEndpoint"); err != nil {
			return err
		}
	}
	return nil
}

func validateRedactionReroute(c *Config, label string, r *RedactionRerouteConfig) error {
	if !r.Enabled {
		return nil
	}
	if strings.TrimSpace(r.Provider) == "" {
		return fmt.Errorf("%s.provider 在启用本地分流时必填", label)
	}
	if strings.TrimSpace(r.Model) == "" {
		return fmt.Errorf("%s.model 在启用本地分流时必填", label)
	}
	return validateRedactionProviderRef(c, label+".provider", r.Provider, r.AllowRemoteProvider, label+".allowRemoteProvider")
}

// validateRedactionEndpoint 校验语义检测端点 URL，并执行防二次泄露护栏：
// 默认只允许回环 / 私有内网地址，公网地址必须显式授权。
func validateRedactionEndpoint(label, endpoint string, allowRemote bool, allowRemoteFlag string) error {
	if endpoint == "" || strings.TrimSpace(endpoint) != endpoint {
		return fmt.Errorf("%s 不能为空且不能含首尾空白", label)
	}
	parsed, err := url.ParseRequestURI(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("%s 须为有效的 http/https URL", label)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("%s 缺少主机名", label)
	}
	if !allowRemote && !isRedactionPrivateHost(host) {
		return fmt.Errorf("%s 指向非回环 / 非私有内网地址（%s）；默认禁止以防二次泄露，确认受信任后请设置 %s: true", label, host, allowRemoteFlag)
	}
	return nil
}

// validateRedactionProviderRef 校验语义模型或本地分流引用的 Provider 存在、已启用且位于受信任网络。
func validateRedactionProviderRef(c *Config, label, name string, allowRemote bool, allowRemoteFlag string) error {
	if c == nil {
		return nil
	}
	provider := c.Providers[name]
	if provider == nil {
		return fmt.Errorf("%s 引用了未定义的 provider: %s", label, name)
	}
	if !provider.IsEnabled() {
		return fmt.Errorf("%s 引用的 provider %s 已停用", label, name)
	}
	parsed, err := url.ParseRequestURI(provider.BaseURL)
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("%s 引用的 provider %s.baseUrl 无效", label, name)
	}
	host := parsed.Hostname()
	if !allowRemote && !isRedactionPrivateHost(host) {
		return fmt.Errorf("%s 引用的 provider %s 指向非回环 / 非私有内网地址（%s）；默认禁止以防二次泄露，确认受信任后请设置 %s: true", label, name, host, allowRemoteFlag)
	}
	return nil
}

// isRedactionPrivateHost 判断主机名是否属于回环或私有内网范围：
// localhost、127.0.0.0/8、::1、RFC1918、fc00::/7、host.docker.internal 以及无点号内网服务名。
func isRedactionPrivateHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || host == "host.docker.internal" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsPrivate()
	}
	// 无点号主机名通常是容器编排 / 内网 DNS 中的服务名（如 ner-service、ollama）。
	return !strings.Contains(host, ".")
}

// validateRedactionBindingRefs 校验 Provider / Route / Target 三层绑定的策略引用存在性。
func validateRedactionBindingRefs(c *Config) error {
	check := func(label string, binding *RedactionBinding) error {
		if binding == nil || binding.Mode != RedactionModePolicy {
			return nil
		}
		if _, ok := c.Redaction.Policies[binding.Policy]; !ok {
			return fmt.Errorf("%s 引用了未定义的脱敏策略: %s", label, binding.Policy)
		}
		return nil
	}
	for name, provider := range c.Providers {
		if provider == nil {
			continue
		}
		if err := check(fmt.Sprintf("providers.%s.redaction", name), provider.Redaction); err != nil {
			return err
		}
	}
	for i := range c.Routes {
		route := &c.Routes[i]
		if err := check(fmt.Sprintf("route %q.redaction", route.Match), route.Redaction); err != nil {
			return err
		}
		for j := range route.Targets {
			if err := check(fmt.Sprintf("route %q.targets[%d].redaction", route.Match, j), route.Targets[j].Redaction); err != nil {
				return err
			}
		}
	}
	return nil
}
