package redaction

import (
	"encoding/base64"
	"math"
	"regexp"
	"strings"
)

// --- 私钥块 ---

// privateKeyBlockRE 匹配完整 PEM/OpenSSH/PGP 私钥块（BEGIN 到 END）。
var privateKeyBlockRE = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)

func detectPrivateKeyBlocks(text string, action Action) []Span {
	if action == ActionOff || !strings.Contains(text, "PRIVATE KEY") {
		return nil
	}
	matches := privateKeyBlockRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	spans := make([]Span, 0, len(matches))
	for _, m := range matches {
		spans = append(spans, Span{
			Start:    m[0],
			End:      m[1],
			Kind:     KindPrivateKey,
			Action:   action,
			Source:   "rule:private_key_block",
			Priority: 100,
		})
	}
	return spans
}

// --- 主流平台显式前缀 API Key ---

type apiKeyRule struct {
	source   string
	triggers []string
	re       *regexp.Regexp
	priority int
}

// apiKeyRules 按优先级从高到低排列；前缀长度/形态需至少 8 个后续 token 字符。
var apiKeyRules = []apiKeyRule{
	{
		source:   "rule:anthropic_key",
		triggers: []string{"sk-ant-"},
		re:       regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 92,
	},
	{
		source:   "rule:github_fine_pat",
		triggers: []string{"github_pat_"},
		re:       regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{7,}[A-Za-z0-9]\b`),
		priority: 91,
	},
	{
		source:   "rule:openai_key",
		triggers: []string{"sk-"},
		re:       regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:github_pat",
		triggers: []string{"ghp_"},
		re:       regexp.MustCompile(`\bghp_[A-Za-z0-9]{8,}\b`),
		priority: 90,
	},
	{
		source:   "rule:gitlab_pat",
		triggers: []string{"glpat-"},
		re:       regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:aws_access_key",
		triggers: []string{"AKIA", "ASIA"},
		re:       regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
		priority: 90,
	},
	{
		source:   "rule:google_api_key",
		triggers: []string{"AIza"},
		re:       regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:slack_token",
		triggers: []string{"xox"},
		re:       regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:stripe_key",
		triggers: []string{"sk_live_", "rk_live_"},
		re:       regexp.MustCompile(`\b(?:sk|rk)_live_[A-Za-z0-9]{8,}\b`),
		priority: 90,
	},
	{
		source:   "rule:huggingface_token",
		triggers: []string{"hf_"},
		re:       regexp.MustCompile(`\bhf_[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:groq_key",
		triggers: []string{"gsk_"},
		re:       regexp.MustCompile(`\bgsk_[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:xai_key",
		triggers: []string{"xai-"},
		re:       regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:npm_token",
		triggers: []string{"npm_"},
		re:       regexp.MustCompile(`\bnpm_[A-Za-z0-9]{8,}\b`),
		priority: 90,
	},
	{
		source:   "rule:pypi_token",
		triggers: []string{"pypi-"},
		re:       regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:digitalocean_token",
		triggers: []string{"dop_v1_"},
		re:       regexp.MustCompile(`\bdop_v1_[0-9a-fA-F]{8,}\b`),
		priority: 90,
	},
	{
		source:   "rule:sendgrid_key",
		triggers: []string{"SG."},
		re:       regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{7,}[A-Za-z0-9]\.[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
	{
		source:   "rule:cloudflare_token",
		triggers: []string{"cfut_", "cfat_"},
		re:       regexp.MustCompile(`\bcf(?:ut|at)_[A-Za-z0-9_-]{7,}[A-Za-z0-9]\b`),
		priority: 90,
	},
}

func ruleTriggered(text string, triggers []string) bool {
	for _, t := range triggers {
		if strings.Contains(text, t) {
			return true
		}
	}
	return false
}

func detectAPIKeys(text string, action Action) []Span {
	if action == ActionOff {
		return nil
	}
	var spans []Span
	for _, rule := range apiKeyRules {
		if !ruleTriggered(text, rule.triggers) {
			continue
		}
		matches := rule.re.FindAllStringIndex(text, -1)
		for _, m := range matches {
			spans = append(spans, Span{
				Start:    m[0],
				End:      m[1],
				Kind:     KindAPIKey,
				Action:   action,
				Source:   rule.source,
				Priority: rule.priority,
			})
		}
	}
	return spans
}

// --- JWT ---

var jwtRE = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*={0,2}`)

func isJWTChar(b byte) bool {
	return isASCIIAlnum(b) || b == '-' || b == '_' || b == '.' || b == '='
}

func detectJWT(text string, action Action) []Span {
	if action == ActionOff || !strings.Contains(text, "eyJ") || strings.Count(text, ".") < 2 {
		return nil
	}
	matches := jwtRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		if start > 0 && isJWTChar(text[start-1]) {
			continue
		}
		if end < len(text) && isJWTChar(text[end]) {
			continue
		}
		parts := strings.Split(text[start:end], ".")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
			continue
		}
		headerEnc := strings.TrimRight(parts[0], "=")
		header, err := base64.RawURLEncoding.DecodeString(headerEnc)
		if err != nil || !strings.Contains(string(header), `"alg"`) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindJWT,
			Action:   action,
			Source:   "rule:jwt",
			Priority: 85,
		})
	}
	return spans
}

// --- 含凭据的连接串 ---

// connStrCredRE 定位 scheme://user:pass@ 中的凭据段（分组 1 仅覆盖 user:pass 或 :pass）。
var connStrCredRE = regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|rediss?|mongodb(?:\+srv)?|amqps?|https?)://([^\s/@?#]*:[^\s/@?#]+)@`)

func detectConnStrCredentials(text string, action Action) []Span {
	if action == ActionOff || !strings.Contains(text, "://") || !strings.Contains(text, "@") {
		return nil
	}
	matches := connStrCredRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		if len(m) < 4 || m[2] < 0 || m[3] <= m[2] {
			continue
		}
		start, end := m[2], m[3]
		cred := text[start:end]
		colon := strings.LastIndexByte(cred, ':')
		if colon >= 0 {
			pass := cred[colon+1:]
			// 模板/示例凭据（${DB_PASS}、<password>、changeme 等）不视为真实凭据。
			if isCodeVariableValue(pass) || isCodeVariableValue(cred) {
				continue
			}
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindConnStr,
			Action:   action,
			Source:   "rule:conn_str",
			Priority: 80,
		})
	}
	return spans
}

// --- 上下文键名敏感值 ---

const secretKeyAlternation = `(?:db[_-]?pass(?:word)?|password|passwd|passphrase|pwd|secret[_-]?key|api[_-]?key|access[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|auth[_-]?token|id[_-]?token|bearer[_-]?token|token|secret|credentials?)`

// secretKVRE 匹配 key + 赋值分隔符；值由 parseSecretValue 按引号/模板/普通 token 解析。
// 分隔符后允许紧跟 Markdown 加粗收尾（如 **password:** hunter2），但不吞掉值自身的包裹符。
var secretKVRE = regexp.MustCompile("(?i)(?:^|[^A-Za-z0-9])(?:\\*\\*|`|\"|')?" + secretKeyAlternation + "(?:\\*\\*|`|\"|')?[ \\t]*(?::=|=>|=|:)[ \\t]*(?:\\*\\*[ \\t]+)?")

// secretKVTriggerRE 是上下文键名规则的轻量关键词预筛。
var secretKVTriggerRE = regexp.MustCompile(`(?i)(?:pass|secret|token|api[_-]?key|access[_-]?key|pwd|credential|private)`)

func detectSecretKV(text string, action Action) []Span {
	if action == ActionOff {
		return nil
	}
	// 所有支持的分隔符（=、:、:=、=>）都包含 '=' 或 ':'，先用字符预筛。
	if !strings.ContainsAny(text, "=:") || !secretKVTriggerRE.MatchString(text) {
		return nil
	}
	matches := secretKVRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	lastValueEnd := 0
	for _, m := range matches {
		if m[0] < lastValueEnd {
			continue
		}
		start, end, ok := parseSecretValue(text, m[1])
		if !ok {
			continue
		}
		lastValueEnd = end
		if end-start < 2 {
			continue
		}
		raw := text[start:end]
		if isCodeVariableValue(raw) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindPassword,
			Action:   action,
			Source:   "rule:secret_kv",
			Priority: 70,
		})
	}
	return spans
}

// parseSecretValue 从 pos 处解析敏感值区间，自动处理引号、Markdown 加粗与模板包裹。
func parseSecretValue(text string, pos int) (start, end int, ok bool) {
	n := len(text)
	for pos < n && (text[pos] == ' ' || text[pos] == '\t') {
		pos++
	}
	if pos >= n {
		return 0, 0, false
	}
	rest := text[pos:]

	// 模板包裹：${...}、{{...}}、<...>，整体取出交由豁免判断处理。
	switch {
	case strings.HasPrefix(rest, "${"):
		if i := strings.IndexByte(rest, '}'); i > 0 {
			return pos, pos + i + 1, true
		}
	case strings.HasPrefix(rest, "{{"):
		if i := strings.Index(rest, "}}"); i > 0 {
			return pos, pos + i + 2, true
		}
	case rest[0] == '<':
		if i := strings.IndexByte(rest, '>'); i > 0 && i <= 128 {
			return pos, pos + i + 1, true
		}
	}

	c := text[pos]
	switch c {
	case '"', '\'', '`':
		for i := pos + 1; i < n; i++ {
			ch := text[i]
			if ch == '\n' || ch == '\r' {
				return 0, 0, false
			}
			if c != '`' && ch == '\\' && i+1 < n {
				i++
				continue
			}
			if ch == c {
				if i == pos+1 {
					return 0, 0, false
				}
				return pos + 1, i, true
			}
		}
		return 0, 0, false
	}

	if strings.HasPrefix(rest, "**") {
		if i := strings.Index(rest[2:], "**"); i > 1 {
			return pos + 2, pos + 2 + i, true
		}
		// 无闭合或闭合紧跟空白（如 **password:** hunter2 的收尾）：跳过开头 ** 与空白后继续解析。
		p := pos + 2
		for p < n && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p > pos+2 || p < n {
			return parseSecretValue(text, p)
		}
		return 0, 0, false
	}

	// 未加引号值若以 # 开头，视为 YAML/Shell 注释而非取值。
	if text[pos] == '#' {
		return 0, 0, false
	}
	i := pos
	for i < n {
		switch text[i] {
		case ' ', '\t', '\r', '\n', ',', ';', '&', ')', ']', '}', '"', '\'', '`':
			goto done
		}
		i++
	}
done:
	if i == pos {
		return 0, 0, false
	}
	// 支持 `token: Bearer <opaque>` / `token: Basic <opaque>`：保留前缀单词，只脱敏后续凭据本体。
	first := text[pos:i]
	if strings.EqualFold(first, "bearer") || strings.EqualFold(first, "basic") {
		p := i
		for p < n && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p < n {
			if s, e, ok := parseSecretValue(text, p); ok {
				return s, e, true
			}
		}
	}
	return pos, i, true
}

// printfVerbRE 匹配 %s / %v / %d 等格式化占位符。
var printfVerbRE = regexp.MustCompile(`^%(?:\([A-Za-z0-9_]+\))?[+\-# 0]*(?:[0-9]+)?(?:\.[0-9]+)?[bcdeEfFgGopqstUvxX%]$`)

// isCodeVariableValue 判断上下文键名规则的取值是否属于代码变量/模板/示例占位语法，
// 命中则不做脱敏，避免把 README 与模板中的 `${DB_PASS}`、`process.env.XXX` 等误伤。
func isCodeVariableValue(raw string) bool {
	v := strings.TrimSpace(raw)
	if v == "" {
		return true
	}
	lower := strings.ToLower(v)

	// 变量与模板语法
	if strings.HasPrefix(v, "$") {
		return true
	}
	if strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}") {
		return true
	}
	if strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">") {
		return true
	}
	if strings.HasPrefix(v, "%") && printfVerbRE.MatchString(v) {
		return true
	}
	if strings.HasPrefix(lower, "process.env.") || strings.HasPrefix(lower, "process.env[") {
		return true
	}
	if strings.HasPrefix(lower, "os.getenv(") || strings.HasPrefix(lower, "os.getenv[") ||
		strings.HasPrefix(lower, "os.lookupenv(") {
		return true
	}
	if strings.HasPrefix(lower, "system.getenv(") || strings.HasPrefix(lower, "system.getenv[") {
		return true
	}
	if strings.HasPrefix(lower, "getenv(") || strings.HasPrefix(lower, "env[") || strings.HasPrefix(lower, "env.") {
		return true
	}
	if strings.Contains(lower, "process.env.") || strings.Contains(lower, "os.getenv") {
		return true
	}

	// 常见示例/占位字面量
	switch lower {
	case "changeme", "change_me", "change-me", "placeholder", "redacted", "dummy",
		"example", "sample", "null", "none", "nil", "true", "false", "todo", "tbd",
		"***", "****", "******", "xxx", "xxxx", "xxxxx", "xxxxxxxx",
		"your_api_key", "your_password", "your_secret", "your_token":
		return true
	}
	if strings.HasPrefix(lower, "your_") || strings.HasPrefix(lower, "your-") ||
		strings.HasPrefix(lower, "yourpassword") || strings.HasPrefix(lower, "placeholder") ||
		strings.HasPrefix(lower, "changeme") || strings.HasPrefix(lower, "change_me") ||
		strings.HasPrefix(lower, "change-me") {
		return true
	}
	if isAllPlaceholderChars(v) {
		return true
	}
	// 全大写示例标识，例如 API_KEY_HERE / EXAMPLE_SECRET / SAMPLE_TOKEN
	if isAllUpperASCII(v) &&
		(strings.Contains(lower, "your_") || strings.HasSuffix(lower, "_here") ||
			strings.HasPrefix(lower, "example") || strings.HasPrefix(lower, "sample")) {
		return true
	}
	return false
}

func isAllPlaceholderChars(s string) bool {
	if len(s) < 2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'x', 'X', '*', '#', '.', '-', '_':
		default:
			return false
		}
	}
	return true
}

func isAllUpperASCII(s string) bool {
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			return false
		}
		if c >= 'A' && c <= 'Z' {
			hasLetter = true
		}
	}
	return hasLetter
}

// --- 通用高熵字符串（默认关闭） ---

var (
	highEntropyRE = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}={0,2}`)
	uuidRE        = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

const (
	highEntropyMinLen     = 20
	highEntropyMinEntropy = 4.0
	highEntropyMaxLen     = 4096
)

func detectHighEntropy(text string, action Action) []Span {
	if action == ActionOff || len(text) < highEntropyMinLen {
		return nil
	}
	matches := highEntropyRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		tok := text[start:end]
		if len(tok) > highEntropyMaxLen {
			continue
		}
		// 排除 Git SHA-1/SHA-256 等纯十六进制哈希。
		if isAllHexString(tok) {
			continue
		}
		// 排除 UUID。
		if uuidRE.MatchString(tok) {
			continue
		}
		// 排除 Data URL / base64 图片上下文。
		if start > 0 {
			ctxStart := start - 48
			if ctxStart < 0 {
				ctxStart = 0
			}
			ctx := strings.ToLower(text[ctxStart:start])
			if strings.Contains(ctx, "base64,") || strings.Contains(ctx, "data:image") || strings.Contains(ctx, "data:application") {
				continue
			}
		}
		if !hasMixedTokenClasses(tok) {
			continue
		}
		if shannonEntropy(tok) < highEntropyMinEntropy {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindHighEntropy,
			Action:   action,
			Source:   "rule:high_entropy",
			Priority: 20,
		})
	}
	return spans
}

func isAllHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

// hasMixedTokenClasses 要求候选至少具备两类字符特征，降低长标识符误报。
func hasMixedTokenClasses(s string) bool {
	var hasUpper, hasLower, hasDigit, hasLetter bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper, hasLetter = true, true
		case c >= 'a' && c <= 'z':
			hasLower, hasLetter = true, true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	return (hasUpper && hasLower) || (hasLetter && hasDigit)
}

func shannonEntropy(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}
