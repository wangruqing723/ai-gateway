// Package redaction 实现上游请求敏感信息脱敏的核心检测引擎。
//
// 本包只依赖 Go 标准库（纯 Go，兼容 CGO_ENABLED=0），核心组成：
//   - Layer 1 高置信度检测器（凭据、PII、自定义词表/规则与 neverMask 白名单）；
//   - 基于进程随机密钥的确定性短哈希占位符（__AIGW_<KIND>_<HASH8>__）；
//   - 单次请求级 RequestTable 与并发安全 TTL/LRU 兜底表 Vault。
//
// 本包刻意不依赖 internal/config 与 internal/router，避免包成环；
// 配置层做一层薄转换得到 PolicySpec 即可。
package redaction

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Action 是检测命中后的处置动作，与配置契约中的取值一一对应。
type Action string

const (
	// ActionMask 替换为可逆占位符 __AIGW_<KIND>_<HASH8>__。
	ActionMask Action = "mask"
	// ActionRedact 替换为不可逆掩码 __AIGW_REDACTED_<KIND>__。
	ActionRedact Action = "redact"
	// ActionWarn 原样保留文本，只计数并给出命中摘要。
	ActionWarn Action = "warn"
	// ActionBlock 命中即阻断请求（返回 BlockedError）。
	ActionBlock Action = "block"
	// ActionOff 关闭该类别的检测。
	ActionOff Action = "off"
)

// Valid 判断动作取值是否合法。
func (a Action) Valid() bool {
	switch a {
	case ActionMask, ActionRedact, ActionWarn, ActionBlock, ActionOff:
		return true
	}
	return false
}

// 配置中的内置敏感类别名。
const (
	CategoryPrivateKey  = "private_key"
	CategoryAPIKey      = "api_key"
	CategoryJWT         = "jwt"
	CategoryConnStr     = "conn_str"
	CategorySecretKV    = "secret_kv"
	CategoryIP          = "ip"
	CategoryEmail       = "email"
	CategoryPhone       = "phone"
	CategoryIDCard      = "id_card"
	CategoryBankCard    = "bank_card"
	CategoryHighEntropy = "high_entropy"
	CategoryHomePath    = "home_path"
	CategoryMAC         = "mac"
)

// 占位符中使用的类别标记（<KIND> 段，必须为大写字母、数字与下划线）。
const (
	KindPrivateKey  = "PRIVATE_KEY"
	KindAPIKey      = "API_KEY"
	KindJWT         = "JWT"
	KindConnStr     = "CONN_STR"
	KindPassword    = "PASSWORD"
	KindIP          = "IP"
	KindEmail       = "EMAIL"
	KindPhone       = "PHONE"
	KindIDCard      = "ID_CARD"
	KindBankCard    = "BANK_CARD"
	KindHighEntropy = "HIGH_ENTROPY"
	KindHomePath    = "HOME_PATH"
	KindMAC         = "MAC"
	KindTerm        = "TERM"
	KindEntity      = "ENTITY"
)

// categoryKinds 定义内置类别到占位符 KIND 的映射。
// secret_kv 使用 PASSWORD 作为占位符标记，与设计文档示例保持一致。
var categoryKinds = map[string]string{
	CategoryPrivateKey:  KindPrivateKey,
	CategoryAPIKey:      KindAPIKey,
	CategoryJWT:         KindJWT,
	CategoryConnStr:     KindConnStr,
	CategorySecretKV:    KindPassword,
	CategoryIP:          KindIP,
	CategoryEmail:       KindEmail,
	CategoryPhone:       KindPhone,
	CategoryIDCard:      KindIDCard,
	CategoryBankCard:    KindBankCard,
	CategoryHighEntropy: KindHighEntropy,
	CategoryHomePath:    KindHomePath,
	CategoryMAC:         KindMAC,
}

// KindForCategory 返回内置类别对应的占位符 KIND，未知类别返回空字符串。
func KindForCategory(category string) string {
	return categoryKinds[strings.ToLower(strings.TrimSpace(category))]
}

// KnownCategories 返回全部内置类别名，供配置校验与测试使用。
func KnownCategories() []string {
	return []string{
		CategoryPrivateKey,
		CategoryAPIKey,
		CategoryJWT,
		CategoryConnStr,
		CategorySecretKV,
		CategoryIP,
		CategoryEmail,
		CategoryPhone,
		CategoryIDCard,
		CategoryBankCard,
		CategoryHighEntropy,
		CategoryHomePath,
		CategoryMAC,
	}
}

// DefaultCategoryActions 返回内置类别的默认动作：
// 高置信度规则默认开启，易误伤类别（high_entropy / home_path / mac）默认关闭。
// private_key 默认不可逆掩码，其余开启类别默认可逆占位符（mask）。
func DefaultCategoryActions() map[string]Action {
	return map[string]Action{
		CategoryPrivateKey:  ActionRedact,
		CategoryAPIKey:      ActionMask,
		CategoryJWT:         ActionMask,
		CategoryConnStr:     ActionMask,
		CategorySecretKV:    ActionMask,
		CategoryIP:          ActionMask,
		CategoryEmail:       ActionMask,
		CategoryPhone:       ActionMask,
		CategoryIDCard:      ActionMask,
		CategoryBankCard:    ActionMask,
		CategoryHighEntropy: ActionOff,
		CategoryHomePath:    ActionOff,
		CategoryMAC:         ActionOff,
	}
}

// CustomWordSpec 是自定义敏感词表项。
type CustomWordSpec struct {
	Value      string
	IgnoreCase bool
	WholeWord  bool
	Action     Action
}

// CustomRuleSpec 是自定义规则项：Prefix 与 Pattern 二选一。
// Name 仅允许 [A-Z0-9_]，长度 2-32，且不能与内置 KIND 冲突。
type CustomRuleSpec struct {
	Name    string
	Prefix  string
	Pattern string
	Action  Action
}

// NeverMaskSpec 是 neverMask 白名单项：字面量或 RE2 正则。
type NeverMaskSpec struct {
	Value   string
	IsRegex bool
}

// PolicySpec 是脱敏策略的底层配置结构（与 internal/config 解耦）。
type PolicySpec struct {
	Name        string
	Description string

	// SkipSystem 与 InjectPreserveHint 供协议遍历器/保留指令注入层（T3）复用。
	SkipSystem bool
	// InjectPreserveHint 为 nil 时默认开启（true）。
	InjectPreserveHint *bool
	// OrphanToolAction 默认 "block"，允许 "block" | "warn"。
	OrphanToolAction string
	// FailMode 默认 "closed"，允许 "closed" | "open"。
	FailMode string

	// Categories 覆盖默认类别动作；未列出的类别沿用 DefaultCategoryActions。
	Categories map[string]Action
	// CustomWords / CustomRules 的 Action 为空时默认 mask。
	CustomWords []CustomWordSpec
	CustomRules []CustomRuleSpec
	NeverMask   []NeverMaskSpec
}

// Span 表示一处命中区间，Start/End 为原始文本的 UTF-8 字节偏移（半开区间 [Start, End)）。
type Span struct {
	Start    int
	End      int
	Kind     string
	Action   Action
	Source   string
	Priority int
}

// Length 返回命中区间的字节长度。
func (s Span) Length() int {
	if s.End <= s.Start {
		return 0
	}
	return s.End - s.Start
}

// Match 是脱敏命中摘要（零明文，只能包含安全预览）。
type Match struct {
	Kind        string `json:"kind"`
	Action      Action `json:"action"`
	Placeholder string `json:"placeholder,omitempty"`
	Start       int    `json:"start"`
	End         int    `json:"end"`
	Length      int    `json:"length"`
	Preview     string `json:"preview"`
	LogPreview  string `json:"-"`
	Source      string `json:"source"`
}

// PreviewSecretForLog 仅让已知的普通 PII 类别使用通用预览；高敏和自定义类别
// 只显示前两个字符（短于或等于两个字符则完全遮蔽）。
func PreviewSecretForLog(kind, raw string) string {
	switch normalizeKind(kind) {
	case KindIP, KindEmail, KindPhone, KindIDCard, KindBankCard, KindHomePath, KindMAC:
		return PreviewSecret(raw)
	}
	end := 0
	for i := 0; i < 2; i++ {
		_, n := utf8.DecodeRuneInString(raw[end:])
		end += n
	}
	if end >= len(raw) {
		return "****"
	}
	return raw[:end] + "••••"
}

// RedactTextResult 是单次文本脱敏的结果。
type RedactTextResult struct {
	Text          string  `json:"redactedText"`
	Hits          []Match `json:"matches,omitempty"`
	Blocked       bool    `json:"blocked"`
	BlockedReason string  `json:"blockedReason,omitempty"`
}

// BlockedError 表示命中配置为 block 的高危类别。
// 错误信息只包含类别与脱敏预览，绝不暴露原值。
type BlockedError struct {
	Kind    string
	Source  string
	Preview string
}

// Error 实现 error 接口。
func (e *BlockedError) Error() string {
	if e.Preview != "" {
		return fmt.Sprintf("脱敏策略阻断：命中敏感类别 %s（预览 %s）", e.Kind, e.Preview)
	}
	return fmt.Sprintf("脱敏策略阻断：命中敏感类别 %s", e.Kind)
}

// PreviewSecret 生成不会泄露完整明文的安全预览，例如 sk-proj-xxxx1234 -> sk-p…1234。
// 短值（<=4 个 rune）完全以 **** 遮蔽。
func PreviewSecret(raw string) string {
	if raw == "" {
		return ""
	}
	// 纯 ASCII 快路径：避免为常见凭据/PII 分配 rune 切片。
	if n := len(raw); utf8.ValidString(raw) && n == utf8.RuneCountInString(raw) {
		switch {
		case n <= 4:
			return "****"
		case n <= 8:
			return raw[:2] + "…" + raw[n-2:]
		default:
			return raw[:4] + "…" + raw[n-4:]
		}
	}
	runes := []rune(raw)
	n := len(runes)
	switch {
	case n <= 4:
		return "****"
	case n <= 8:
		return string(runes[:2]) + "…" + string(runes[n-2:])
	default:
		return string(runes[:4]) + "…" + string(runes[n-4:])
	}
}

// normalizeKind 将任意类别标记规范为大写、仅含 [A-Z0-9_] 的合法 KIND。
// 空值或仅含下划线时回退为 ENTITY。
func normalizeKind(kind string) string {
	kind = strings.TrimSpace(strings.ToUpper(kind))
	if kind == "" {
		return KindEntity
	}
	var b strings.Builder
	b.Grow(len(kind))
	for _, r := range kind {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_':
			b.WriteByte('_')
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 40 {
		out = out[:40]
	}
	if strings.Trim(out, "_") == "" {
		return KindEntity
	}
	return out
}

// isValidKind 判断字符串是否是严格合法的占位符 KIND 段（[A-Z0-9_]{1,40}，且至少包含一个字母或数字）。
func isValidKind(kind string) bool {
	if len(kind) == 0 || len(kind) > 40 {
		return false
	}
	hasAlnum := false
	for i := 0; i < len(kind); i++ {
		c := kind[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			hasAlnum = true
		case c == '_':
		default:
			return false
		}
	}
	return hasAlnum
}

// --- 字节级小工具 ---

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIAlnum(b byte) bool { return isASCIIAlpha(b) || isASCIIDigit(b) }

func isHexByte(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// containsASCIIDigit 快速预筛：文本中没有任何数字时可跳过全部纯数字类 PII 正则。
func containsASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if isASCIIDigit(s[i]) {
			return true
		}
	}
	return false
}

// interval 是用于占位符已有区间与 neverMask 白名单的字节区间。
type interval struct {
	start int
	end   int
}

// normalizeIntervals 对区间排序并合并重叠/相邻区间。
func normalizeIntervals(in []interval) []interval {
	if len(in) <= 1 {
		return in
	}
	// 小规模插入排序即可，避免为少量白名单区间引入额外包依赖负担。
	for i := 1; i < len(in); i++ {
		cur := in[i]
		j := i - 1
		for j >= 0 && in[j].start > cur.start {
			in[j+1] = in[j]
			j--
		}
		in[j+1] = cur
	}
	out := in[:0]
	for _, cur := range in {
		if len(out) == 0 || cur.start > out[len(out)-1].end {
			out = append(out, cur)
			continue
		}
		if cur.end > out[len(out)-1].end {
			out[len(out)-1].end = cur.end
		}
	}
	return out
}

// overlapsIntervals 判断 [start, end) 是否与任一已排序合并区间重叠。
func overlapsIntervals(intervals []interval, start, end int) bool {
	if len(intervals) == 0 || start >= end {
		return false
	}
	lo, hi := 0, len(intervals)
	// 找到第一个 start > 查询起点 的区间位置。
	for lo < hi {
		mid := (lo + hi) / 2
		if intervals[mid].start < end {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	// lo-1 可能是与查询重叠的最后一个候选；其后可能还有多个包含查询的区间（已合并故唯一）。
	if lo > 0 && intervals[lo-1].end > start {
		return true
	}
	return false
}
