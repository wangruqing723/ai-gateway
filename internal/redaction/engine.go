package redaction

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// CompiledPolicy 是 PolicySpec 编译后的只读策略对象：
// 所有正则、自定义词表规则与 neverMask 白名单都在此处预编译，可并发只读复用。
type CompiledPolicy struct {
	name        string
	description string

	skipSystem         bool
	injectPreserveHint bool
	orphanToolAction   string
	failMode           string
	categories         map[string]Action
	wordRules          []compiledWordRule
	customRules        []compiledCustomRule
	neverMask          compiledNeverMask
}

// CompilePolicy 校验并编译策略。对类别动作、自定义规则、正则与白名单做完整校验，
// 任一非法项都会返回带上下文的错误，不产生半成品策略。
func CompilePolicy(spec PolicySpec) (*CompiledPolicy, error) {
	p := &CompiledPolicy{
		name:        spec.Name,
		description: spec.Description,
		skipSystem:  spec.SkipSystem,
		categories:  DefaultCategoryActions(),
	}
	for rawCat, rawAction := range spec.Categories {
		cat := strings.ToLower(strings.TrimSpace(rawCat))
		if _, known := categoryKinds[cat]; !known {
			return nil, fmt.Errorf("redaction: 未知的脱敏类别 %q", rawCat)
		}
		action := Action(strings.ToLower(strings.TrimSpace(string(rawAction))))
		if action == "" || !action.Valid() {
			return nil, fmt.Errorf("redaction: 类别 %q 的动作 %q 非法", rawCat, string(rawAction))
		}
		p.categories[cat] = action
	}

	p.wordRules = make([]compiledWordRule, 0, len(spec.CustomWords))
	for _, w := range spec.CustomWords {
		rule, err := compileCustomWord(w)
		if err != nil {
			return nil, fmt.Errorf("redaction: %w", err)
		}
		p.wordRules = append(p.wordRules, rule)
	}

	seenRules := make(map[string]struct{}, len(spec.CustomRules))
	p.customRules = make([]compiledCustomRule, 0, len(spec.CustomRules))
	for _, r := range spec.CustomRules {
		rule, err := compileCustomRule(r)
		if err != nil {
			return nil, fmt.Errorf("redaction: %w", err)
		}
		if _, dup := seenRules[rule.name]; dup {
			return nil, fmt.Errorf("redaction: 自定义规则名 %q 重复", rule.name)
		}
		seenRules[rule.name] = struct{}{}
		p.customRules = append(p.customRules, rule)
	}

	nm, err := compileNeverMask(spec.NeverMask)
	if err != nil {
		return nil, fmt.Errorf("redaction: %w", err)
	}
	p.neverMask = nm

	orphan := strings.ToLower(strings.TrimSpace(spec.OrphanToolAction))
	if orphan == "" {
		orphan = "block"
	}
	switch orphan {
	case "block", "warn":
	default:
		return nil, fmt.Errorf("redaction: orphanToolAction %q 非法（仅允许 block/warn）", spec.OrphanToolAction)
	}
	p.orphanToolAction = orphan

	failMode := strings.ToLower(strings.TrimSpace(spec.FailMode))
	if failMode == "" {
		failMode = "closed"
	}
	switch failMode {
	case "closed", "open":
	default:
		return nil, fmt.Errorf("redaction: failMode %q 非法（仅允许 closed/open）", spec.FailMode)
	}
	p.failMode = failMode

	p.injectPreserveHint = true
	if spec.InjectPreserveHint != nil {
		p.injectPreserveHint = *spec.InjectPreserveHint
	}
	return p, nil
}

// Name 返回策略名。
func (p *CompiledPolicy) Name() string {
	if p == nil {
		return ""
	}
	return p.name
}

// Description 返回策略描述。
func (p *CompiledPolicy) Description() string {
	if p == nil {
		return ""
	}
	return p.description
}

// SkipSystem 表示协议遍历器是否跳过 system / instructions 字段。
func (p *CompiledPolicy) SkipSystem() bool {
	return p != nil && p.skipSystem
}

// InjectPreserveHint 表示实际发生可逆替换时是否注入简短保留指令（默认 true）。
func (p *CompiledPolicy) InjectPreserveHint() bool {
	return p != nil && p.injectPreserveHint
}

// OrphanToolAction 返回工具参数出现孤儿占位符/不可逆掩码时的动作（block | warn）。
func (p *CompiledPolicy) OrphanToolAction() string {
	if p == nil {
		return "block"
	}
	return p.orphanToolAction
}

// FailMode 返回脱敏引擎异常时的失败模式（closed | open）。
func (p *CompiledPolicy) FailMode() string {
	if p == nil {
		return "closed"
	}
	return p.failMode
}

// Action 返回指定内置类别在当前策略下的动作；未知类别返回 off。
func (p *CompiledPolicy) Action(category string) Action {
	if p == nil {
		return ActionOff
	}
	if a, ok := p.categories[strings.ToLower(strings.TrimSpace(category))]; ok {
		return a
	}
	return ActionOff
}

// collectLayer1Spans 运行全部 Layer 1 检测器并返回未去重的原始区间。
func (p *CompiledPolicy) collectLayer1Spans(text string) []Span {
	if p == nil || text == "" {
		return nil
	}
	var spans []Span
	appendSpans := func(s []Span) {
		if len(s) > 0 {
			spans = append(spans, s...)
		}
	}

	appendSpans(detectPrivateKeyBlocks(text, p.categories[CategoryPrivateKey]))
	appendSpans(detectAPIKeys(text, p.categories[CategoryAPIKey]))
	appendSpans(detectJWT(text, p.categories[CategoryJWT]))
	appendSpans(detectConnStrCredentials(text, p.categories[CategoryConnStr]))
	appendSpans(detectSecretKV(text, p.categories[CategorySecretKV]))
	appendSpans(detectHighEntropy(text, p.categories[CategoryHighEntropy]))
	appendSpans(detectIPv4(text, p.categories[CategoryIP]))
	appendSpans(detectEmails(text, p.categories[CategoryEmail]))
	appendSpans(detectCNMobiles(text, p.categories[CategoryPhone]))
	appendSpans(detectCNIDCards(text, p.categories[CategoryIDCard]))
	appendSpans(detectBankCards(text, p.categories[CategoryBankCard]))
	appendSpans(detectHomePaths(text, p.categories[CategoryHomePath]))
	appendSpans(detectMACs(text, p.categories[CategoryMAC]))
	if len(p.wordRules) > 0 {
		appendSpans(detectCustomWords(text, p.wordRules))
	}
	if len(p.customRules) > 0 {
		appendSpans(detectCustomRules(text, p.customRules))
	}
	return spans
}

// scanExistingPlaceholders 扫描文本中已经存在的 __AIGW_*__ 占位符/掩码区间。
// 这些区间内的文本不再重复替换、不重复计数。
func scanExistingPlaceholders(text string) []interval {
	if len(text) == 0 || !strings.Contains(text, PlaceholderPrefix) {
		return nil
	}
	var out []interval
	search := 0
	for search < len(text) {
		i := strings.Index(text[search:], PlaceholderPrefix)
		if i < 0 {
			break
		}
		start := search + i
		innerStart := start + len(PlaceholderPrefix)
		if innerStart >= len(text) {
			break
		}
		limit := innerStart + PlaceholderMaxLen
		if limit > len(text) {
			limit = len(text)
		}
		j := strings.Index(text[innerStart:limit], PlaceholderSuffix)
		if j <= 0 {
			search = innerStart
			continue
		}
		inner := text[innerStart : innerStart+j]
		end := innerStart + j + len(PlaceholderSuffix)
		if isValidExistingPlaceholderInner(inner) {
			out = append(out, interval{start: start, end: end})
			search = end
			continue
		}
		search = innerStart
	}
	if len(out) == 0 {
		return nil
	}
	return normalizeIntervals(out)
}

func isValidExistingPlaceholderInner(inner string) bool {
	if len(inner) == 0 || len(inner) > PlaceholderMaxLen {
		return false
	}
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if isASCIIAlnum(c) || c == '_' || c == ' ' {
			continue
		}
		return false
	}
	return true
}

// normalizeExternalSpan 清洗外部注入的 Layer 2 区间。
func normalizeExternalSpan(sp Span, textLen int) (Span, bool, error) {
	if sp.Start < 0 {
		sp.Start = 0
	}
	if sp.End > textLen {
		sp.End = textLen
	}
	if sp.Start >= sp.End {
		return Span{}, false, nil
	}
	if sp.Action == "" {
		sp.Action = ActionMask
	}
	if sp.Action == ActionOff {
		return Span{}, false, nil
	}
	if !sp.Action.Valid() {
		return Span{}, false, fmt.Errorf("redaction: 外部注入区间动作 %q 非法", string(sp.Action))
	}
	if sp.Kind == "" {
		sp.Kind = KindEntity
	}
	sp.Kind = normalizeKind(sp.Kind)
	if sp.Source == "" {
		sp.Source = "layer2"
	}
	if sp.Priority <= 0 {
		sp.Priority = 15
	}
	return sp, true, nil
}

// Engine 将编译后的策略与还原表组合为可并发复用的脱敏引擎。
// RedactText 本身不保存单次请求状态，所有命中记录写入调用方提供的 RequestTable 与 Vault。
type Engine struct {
	policy *CompiledPolicy
	vault  *Vault
}

// NewEngine 创建引擎；vault 为 nil 时使用进程默认兜底还原表（DefaultVault）。
func NewEngine(policy *CompiledPolicy, vault *Vault) *Engine {
	if vault == nil {
		vault = DefaultVault()
	}
	return &Engine{policy: policy, vault: vault}
}

// Policy 返回引擎绑定的只读策略。
func (e *Engine) Policy() *CompiledPolicy {
	if e == nil {
		return nil
	}
	return e.policy
}

// Vault 返回引擎绑定的兜底还原表。
func (e *Engine) Vault() *Vault {
	if e == nil {
		return nil
	}
	return e.vault
}

// errNoPolicy 表示引擎未绑定已编译策略。
var errNoPolicy = errors.New("redaction: 未配置已编译的脱敏策略")

// RedactText 扫描并脱敏一段文本。
//
// 参数：
//   - text：待扫描文本（按 UTF-8 字节偏移定位区间）；
//   - table：单次请求级还原表，可传 nil（不记录请求级映射）；
//   - extraSpans：外部（Layer 2）注入的命中区间，可为空。
//
// 行为：
//   - 零命中时直接返回原字符串（零拷贝），Hits 为空；
//   - mask 替换为 __AIGW_<KIND>_<HASH8>__，并写入 table 与 Vault；
//   - redact 替换为 __AIGW_REDACTED_<KIND>__（不进入还原表）；
//   - warn 原样保留文本但记录命中摘要；
//   - block 替换为不可逆掩码且不写入还原表，返回结果中 Blocked=true 并返回 *BlockedError；
//     错误只含类别与脱敏预览，绝不暴露原值；
//   - 已有 __AIGW_*__ 占位符与 neverMask 白名单命中区间会被豁免。
func (e *Engine) RedactText(text string, table *RequestTable, extraSpans []Span) (RedactTextResult, error) {
	if e == nil || e.policy == nil {
		return RedactTextResult{}, errNoPolicy
	}
	p := e.policy
	vault := e.vault
	if vault == nil {
		vault = DefaultVault()
	}
	// 请求级还原表未命中时回退到引擎兜底 Vault，满足「先查 RequestTable，再查 Vault」。
	if table != nil {
		table.SetFallbackVault(vault)
	}

	spans := p.collectLayer1Spans(text)
	for _, sp := range extraSpans {
		ns, ok, err := normalizeExternalSpan(sp, len(text))
		if err != nil {
			return RedactTextResult{}, err
		}
		if ok {
			spans = append(spans, ns)
		}
	}
	if len(spans) == 0 {
		return RedactTextResult{Text: text}, nil
	}

	existing := scanExistingPlaceholders(text)
	never := p.neverMask.intervals(text)

	// 过滤已有占位符/掩码与 neverMask 白名单区间。
	filtered := spans[:0]
	for _, sp := range spans {
		if sp.Start < 0 || sp.End > len(text) || sp.Start >= sp.End {
			continue
		}
		if len(existing) > 0 && overlapsIntervals(existing, sp.Start, sp.End) {
			continue
		}
		if len(never) > 0 && overlapsIntervals(never, sp.Start, sp.End) {
			continue
		}
		filtered = append(filtered, sp)
	}
	spans = filtered
	if len(spans) == 0 {
		return RedactTextResult{Text: text}, nil
	}

	// 按起点升序、长度降序、优先级降序排序后贪心去重叠。
	sort.Slice(spans, func(i, j int) bool {
		a, b := spans[i], spans[j]
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		if a.End != b.End {
			return a.End > b.End
		}
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Kind < b.Kind
	})
	merged := spans[:0]
	for _, sp := range spans {
		if len(merged) > 0 && sp.Start < merged[len(merged)-1].End {
			continue
		}
		merged = append(merged, sp)
	}
	spans = merged

	hasReplacement := false
	for _, sp := range spans {
		if sp.Action == ActionMask || sp.Action == ActionRedact || sp.Action == ActionBlock {
			hasReplacement = true
			break
		}
	}

	type pendingRecord struct {
		placeholder string
		hash8       string
		kind        string
		raw         string
	}
	var pending []pendingRecord
	var pendingSet map[string]struct{}
	var maskCache map[string][2]string
	var blockErr *BlockedError
	result := RedactTextResult{Text: text, Hits: make([]Match, 0, len(spans))}

	if hasReplacement {
		var b strings.Builder
		b.Grow(len(text) + len(spans)*16)
		last := 0
		for _, sp := range spans {
			raw := text[sp.Start:sp.End]
			kind := sp.Kind
			if kind == "" {
				kind = KindEntity
			}
			preview := PreviewSecret(raw)
			match := Match{
				Kind:    kind,
				Action:  sp.Action,
				Start:   sp.Start,
				End:     sp.End,
				Length:  sp.End - sp.Start,
				Preview: preview,
				Source:  sp.Source,
			}
			switch sp.Action {
			case ActionMask:
				if maskCache == nil {
					maskCache = make(map[string][2]string)
					pendingSet = make(map[string]struct{})
				}
				normKind := normalizeKind(kind)
				cacheKey := normKind + "\x00" + raw
				cached, hit := maskCache[cacheKey]
				var placeholder, hash8 string
				if hit {
					placeholder, hash8 = cached[0], cached[1]
				} else {
					placeholder, hash8 = vault.Placeholder(normKind, raw)
					maskCache[cacheKey] = [2]string{placeholder, hash8}
				}
				match.Placeholder = placeholder
				if _, seen := pendingSet[placeholder]; !seen {
					pendingSet[placeholder] = struct{}{}
					pending = append(pending, pendingRecord{
						placeholder: placeholder,
						hash8:       hash8,
						kind:        normKind,
						raw:         raw,
					})
				}
				b.WriteString(text[last:sp.Start])
				b.WriteString(placeholder)
				last = sp.End
			case ActionRedact:
				mask := FormatRedactedMask(kind)
				match.Placeholder = mask
				b.WriteString(text[last:sp.Start])
				b.WriteString(mask)
				last = sp.End
			case ActionBlock:
				mask := FormatRedactedMask(kind)
				match.Placeholder = mask
				if blockErr == nil {
					blockErr = &BlockedError{
						Kind:    normalizeKind(kind),
						Source:  sp.Source,
						Preview: preview,
					}
				}
				b.WriteString(text[last:sp.Start])
				b.WriteString(mask)
				last = sp.End
			case ActionWarn:
				// 文本原样保留；后续替换写入时会自然带上这一段原文。
			default:
				// 编译阶段与外部区间校验已保证动作合法，此处按 warn 兜底。
			}
			result.Hits = append(result.Hits, match)
		}
		b.WriteString(text[last:])
		result.Text = b.String()
	} else {
		// 仅 warn：零拷贝返回原文本。
		result.Text = text
		for _, sp := range spans {
			raw := text[sp.Start:sp.End]
			result.Hits = append(result.Hits, Match{
				Kind:    sp.Kind,
				Action:  sp.Action,
				Start:   sp.Start,
				End:     sp.End,
				Length:  sp.End - sp.Start,
				Preview: PreviewSecret(raw),
				Source:  sp.Source,
			})
		}
	}

	if blockErr != nil {
		result.Blocked = true
		result.BlockedReason = blockErr.Kind
		// 被阻断的请求不会发往上游，不写入请求级/兜底还原表。
		return result, blockErr
	}

	for _, rec := range pending {
		if table != nil {
			table.Record(rec.placeholder, rec.hash8, rec.kind, rec.raw)
		}
		vault.Put(rec.hash8, rec.kind, rec.raw)
	}
	return result, nil
}

// RedactText 是 CompiledPolicy 的便捷入口，使用进程默认 Vault。
// 需要按配置注入自定义 Vault（vaultMaxEntries / vaultTTLSeconds）时请使用 NewEngine。
func (p *CompiledPolicy) RedactText(text string, table *RequestTable, extraSpans []Span) (RedactTextResult, error) {
	if p == nil {
		return RedactTextResult{}, errNoPolicy
	}
	return NewEngine(p, DefaultVault()).RedactText(text, table, extraSpans)
}
