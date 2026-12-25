package redaction

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// customRuleNameRE 约束自定义规则名：仅允许 [A-Z0-9_]，长度 2-32。
var customRuleNameRE = regexp.MustCompile(`^[A-Z0-9_]{2,32}$`)

// reservedRuleNames 是内置占位符 KIND 与保留前缀语义的名字集合，自定义规则不可占用。
var reservedRuleNames = map[string]struct{}{
	KindPrivateKey:  {},
	KindAPIKey:      {},
	KindJWT:         {},
	KindConnStr:     {},
	KindPassword:    {},
	KindIP:          {},
	KindEmail:       {},
	KindPhone:       {},
	KindIDCard:      {},
	KindBankCard:    {},
	KindHighEntropy: {},
	KindHomePath:    {},
	KindMAC:         {},
	KindTerm:        {},
	KindEntity:      {},
	"REDACTED":      {},
}

type compiledWordRule struct {
	re        *regexp.Regexp
	wholeWord bool
	action    Action
}

type compiledCustomRule struct {
	name   string
	re     *regexp.Regexp
	action Action
}

// compiledNeverMask 保存编译后的 neverMask 白名单（字面量 + RE2 正则）。
type compiledNeverMask struct {
	literals []string
	regexps  []*regexp.Regexp
}

// normalizeCustomAction 校验自定义词表/规则的动作；空值默认 mask。
func normalizeCustomAction(action Action) (Action, error) {
	a := Action(strings.ToLower(strings.TrimSpace(string(action))))
	if a == "" {
		return ActionMask, nil
	}
	switch a {
	case ActionMask, ActionRedact, ActionWarn, ActionBlock:
		return a, nil
	default:
		return "", fmt.Errorf("不支持的脱敏动作 %q", string(action))
	}
}

func compileCustomWord(spec CustomWordSpec) (compiledWordRule, error) {
	if spec.Value == "" {
		return compiledWordRule{}, fmt.Errorf("自定义词表项 value 不能为空")
	}
	action, err := normalizeCustomAction(spec.Action)
	if err != nil {
		return compiledWordRule{}, fmt.Errorf("自定义词表项 %q: %w", spec.Value, err)
	}
	pattern := regexp.QuoteMeta(spec.Value)
	if spec.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return compiledWordRule{}, fmt.Errorf("编译自定义词表项 %q 失败: %w", spec.Value, err)
	}
	return compiledWordRule{re: re, wholeWord: spec.WholeWord, action: action}, nil
}

func compileCustomRule(spec CustomRuleSpec) (compiledCustomRule, error) {
	name := strings.TrimSpace(spec.Name)
	if !customRuleNameRE.MatchString(name) {
		return compiledCustomRule{}, fmt.Errorf("自定义规则名 %q 非法：仅允许 [A-Z0-9_]，长度 2-32", spec.Name)
	}
	if strings.Trim(name, "_") == "" {
		return compiledCustomRule{}, fmt.Errorf("自定义规则名 %q 非法：不能仅由下划线组成", spec.Name)
	}
	if _, reserved := reservedRuleNames[name]; reserved || strings.HasPrefix(name, "REDACTED") {
		return compiledCustomRule{}, fmt.Errorf("自定义规则名 %q 与内置保留名冲突", name)
	}
	prefix := spec.Prefix
	pattern := spec.Pattern
	hasPrefix := strings.TrimSpace(prefix) != ""
	hasPattern := strings.TrimSpace(pattern) != ""
	if hasPrefix == hasPattern {
		return compiledCustomRule{}, fmt.Errorf("自定义规则 %q 必须且只能填写 prefix 或 pattern 之一", name)
	}
	action, err := normalizeCustomAction(spec.Action)
	if err != nil {
		return compiledCustomRule{}, fmt.Errorf("自定义规则 %q: %w", name, err)
	}

	var re *regexp.Regexp
	if hasPrefix {
		// 前缀规则：匹配字面前缀及其后的 token 字符（[A-Za-z0-9_-]*）。
		re, err = regexp.Compile(regexp.QuoteMeta(prefix) + `[A-Za-z0-9_-]*`)
		if err != nil {
			return compiledCustomRule{}, fmt.Errorf("编译自定义规则 %q 的前缀失败: %w", name, err)
		}
	} else {
		re, err = regexp.Compile(pattern)
		if err != nil {
			return compiledCustomRule{}, fmt.Errorf("编译自定义规则 %q 的正则失败: %w", name, err)
		}
		if re.MatchString("") {
			return compiledCustomRule{}, fmt.Errorf("自定义规则 %q 的正则不允许匹配空串", name)
		}
	}
	return compiledCustomRule{name: name, re: re, action: action}, nil
}

func compileNeverMask(specs []NeverMaskSpec) (compiledNeverMask, error) {
	var out compiledNeverMask
	for _, spec := range specs {
		if spec.Value == "" {
			return compiledNeverMask{}, fmt.Errorf("neverMask 项不能为空")
		}
		if !spec.IsRegex {
			out.literals = append(out.literals, spec.Value)
			continue
		}
		re, err := regexp.Compile(spec.Value)
		if err != nil {
			return compiledNeverMask{}, fmt.Errorf("编译 neverMask 正则 %q 失败: %w", spec.Value, err)
		}
		if re.MatchString("") {
			return compiledNeverMask{}, fmt.Errorf("neverMask 正则 %q 不允许匹配空串", spec.Value)
		}
		out.regexps = append(out.regexps, re)
	}
	return out, nil
}

// intervals 返回白名单在文本中的所有命中区间（已排序合并）。
func (n *compiledNeverMask) intervals(text string) []interval {
	if n == nil || (len(n.literals) == 0 && len(n.regexps) == 0) || text == "" {
		return nil
	}
	var out []interval
	for _, lit := range n.literals {
		pos := 0
		for pos < len(text) {
			i := strings.Index(text[pos:], lit)
			if i < 0 {
				break
			}
			start := pos + i
			end := start + len(lit)
			out = append(out, interval{start: start, end: end})
			// 前进一步，兼容 "aa" 命中 "aaa" 中两处重叠。
			pos = start + 1
		}
	}
	for _, re := range n.regexps {
		for _, m := range re.FindAllStringIndex(text, -1) {
			if m[1] > m[0] {
				out = append(out, interval{start: m[0], end: m[1]})
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return normalizeIntervals(out)
}

func detectCustomWords(text string, rules []compiledWordRule) []Span {
	if len(rules) == 0 || text == "" {
		return nil
	}
	var spans []Span
	for _, rule := range rules {
		for _, m := range rule.re.FindAllStringIndex(text, -1) {
			if m[1] <= m[0] {
				continue
			}
			if rule.wholeWord && !isWholeWordMatch(text, m[0], m[1]) {
				continue
			}
			spans = append(spans, Span{
				Start:    m[0],
				End:      m[1],
				Kind:     KindTerm,
				Action:   rule.action,
				Source:   "rule:custom_word",
				Priority: 66,
			})
		}
	}
	return spans
}

// isWholeWordMatch 按 Unicode 字母/数字/下划线判定词边界（兼顾中英文词表）。
func isWholeWordMatch(text string, start, end int) bool {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(text[:start])
		if isWordRune(r) {
			return false
		}
	}
	if end < len(text) {
		r, _ := utf8.DecodeRuneInString(text[end:])
		if isWordRune(r) {
			return false
		}
	}
	return true
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func detectCustomRules(text string, rules []compiledCustomRule) []Span {
	if len(rules) == 0 || text == "" {
		return nil
	}
	var spans []Span
	for _, rule := range rules {
		for _, m := range rule.re.FindAllStringIndex(text, -1) {
			if m[1] <= m[0] {
				continue
			}
			spans = append(spans, Span{
				Start:    m[0],
				End:      m[1],
				Kind:     rule.name,
				Action:   rule.action,
				Source:   "rule:custom_" + strings.ToLower(rule.name),
				Priority: 82,
			})
		}
	}
	return spans
}
