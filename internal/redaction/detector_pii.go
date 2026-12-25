package redaction

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// --- IPv4 ---

var ipv4RE = regexp.MustCompile(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}`)

func detectIPv4(text string, action Action) []Span {
	if action == ActionOff || !strings.Contains(text, ".") || !containsASCIIDigit(text) {
		return nil
	}
	matches := ipv4RE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		// 边界：不能是更长数字/点分串或字母前缀（如 v1.2.3.4）的一部分。
		if start > 0 {
			p := text[start-1]
			if isASCIIDigit(p) || p == '.' || isASCIIAlpha(p) || p == '_' {
				continue
			}
		}
		if end < len(text) {
			n := text[end]
			if isASCIIDigit(n) || isASCIIAlpha(n) || n == '_' {
				continue
			}
			if n == '.' && end+1 < len(text) && isASCIIDigit(text[end+1]) {
				continue
			}
		}
		ip := text[start:end]
		octets, ok := parseIPv4(ip)
		if !ok {
			continue
		}
		// 排除回环、未指定、广播地址。
		if octets[0] == 127 {
			continue
		}
		if octets == [4]int{0, 0, 0, 0} || octets == [4]int{255, 255, 255, 255} {
			continue
		}
		// 排除版本号上下文：version 1.2.3.4 / version: "1.2.3.4" 等。
		if isVersionContextWord(precedingContextWord(text, start)) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindIP,
			Action:   action,
			Source:   "rule:ipv4",
			Priority: 40,
		})
	}
	return spans
}

func parseIPv4(s string) (octets [4]int, ok bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return octets, false
	}
	for i, p := range parts {
		if len(p) == 0 || len(p) > 3 {
			return octets, false
		}
		if len(p) > 1 && p[0] == '0' {
			return octets, false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return octets, false
		}
		octets[i] = v
	}
	return octets, true
}

func isVersionContextWord(word string) bool {
	if word == "" {
		return false
	}
	word = strings.TrimRight(word, "-_.")
	if strings.HasSuffix(word, "version") {
		return true
	}
	switch word {
	case "ver", "v", "release", "build", "rev", "revision", "tag":
		return true
	}
	return false
}

// precedingContextWord 取匹配前方紧邻的键名/单词（跳过空白、引号与 = / : 分隔符）。
// 例如：
//
//	order_id=13800138000  -> "order_id"
//	"trace_id": "..."     -> "trace_id"
//	version 1.2.3.4       -> "version"
func precedingContextWord(text string, start int) string {
	i := start - 1
	skipSpaceQuotes := func() {
		for i >= 0 {
			c := text[i]
			if c == ' ' || c == '\t' || c == '"' || c == '\'' || c == '`' {
				i--
				continue
			}
			break
		}
	}
	skipSpaceQuotes()
	if i >= 0 && (text[i] == '=' || text[i] == ':') {
		i--
		skipSpaceQuotes()
	}
	end := i + 1
	for i >= 0 && isCtxKeyChar(text[i]) {
		i--
	}
	return strings.ToLower(text[i+1 : end])
}

func isCtxKeyChar(b byte) bool {
	return isASCIIAlnum(b) || b == '_' || b == '-' || b == '.' || b == '$'
}

func isIDLikeContextKey(key string) bool {
	if key == "" {
		return false
	}
	switch {
	case strings.Contains(key, "order"),
		strings.Contains(key, "trace"),
		strings.Contains(key, "req"),
		strings.Contains(key, "amount"),
		strings.Contains(key, "price"),
		strings.Contains(key, "fee"),
		strings.Contains(key, "byte"),
		strings.Contains(key, "size"),
		strings.Contains(key, "length"),
		strings.Contains(key, "count"),
		strings.Contains(key, "total"),
		strings.HasSuffix(key, "id"):
		return true
	}
	return false
}

// --- 邮箱 ---

var emailRE = regexp.MustCompile(`[A-Za-z0-9_%+\-]+(?:\.[A-Za-z0-9_%+\-]+)*@[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+`)

func detectEmails(text string, action Action) []Span {
	if action == ActionOff || !strings.Contains(text, "@") {
		return nil
	}
	matches := emailRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		if start > 0 && isEmailLocalChar(text[start-1]) {
			continue
		}
		if end < len(text) {
			n := text[end]
			if isASCIIAlnum(n) || n == '_' || n == '%' || n == '+' || n == '-' || n == '@' {
				continue
			}
			if n == '.' && end+1 < len(text) && isASCIIAlnum(text[end+1]) {
				continue
			}
		}
		at := strings.IndexByte(text[start:end], '@')
		if at <= 0 || at >= end-start-1 {
			continue
		}
		local := text[start : start+at]
		domain := text[start+at+1 : end]
		if !isValidEmailDomain(domain) {
			continue
		}
		if isExcludedEmail(local, domain) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindEmail,
			Action:   action,
			Source:   "rule:email",
			Priority: 50,
		})
	}
	return spans
}

func isEmailLocalChar(b byte) bool {
	return isASCIIAlnum(b) || b == '.' || b == '_' || b == '%' || b == '+' || b == '-' || b == '@'
}

func isValidEmailDomain(domain string) bool {
	if domain == "" || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	last := labels[len(labels)-1]
	if len(last) < 2 {
		return false
	}
	for i := 0; i < len(last); i++ {
		if !isASCIIAlpha(last[i]) {
			return false
		}
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isASCIIAlnum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func isExcludedEmail(local, domain string) bool {
	lowerLocal := strings.ToLower(local)
	if strings.HasPrefix(lowerLocal, "noreply") ||
		strings.HasPrefix(lowerLocal, "no-reply") ||
		strings.HasPrefix(lowerLocal, "no_reply") {
		return true
	}
	lowerDomain := strings.ToLower(domain)
	if lowerDomain == "localhost" || strings.HasSuffix(lowerDomain, ".localhost") {
		return true
	}
	for _, ex := range [...]string{"example.com", "example.org", "example.net"} {
		if lowerDomain == ex || strings.HasSuffix(lowerDomain, "."+ex) {
			return true
		}
	}
	return false
}

// --- 中国大陆手机号 ---

var cnMobileRE = regexp.MustCompile(`1[3-9][0-9]{9}`)

func detectCNMobiles(text string, action Action) []Span {
	if action == ActionOff || len(text) < 11 || !strings.ContainsRune(text, '1') {
		return nil
	}
	matches := cnMobileRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		if !isMobileBoundary(text, start, end) {
			continue
		}
		if isMobileExcludedContext(text, start, end) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindPhone,
			Action:   action,
			Source:   "rule:cn_mobile",
			Priority: 55,
		})
	}
	return spans
}

// isMobileBoundary 校验 11 位手机号边界，并允许 +86/86 国际区号前缀（仅匹配 11 位本体）。
func isMobileBoundary(text string, start, end int) bool {
	if start > 0 {
		p := text[start-1]
		if isASCIIDigit(p) {
			// 仅当紧邻前缀是 +86 / 86 且再往前不是数字时放行。
			okCountry := start >= 2 && text[start-2:start] == "86" &&
				(start-2 == 0 || !isASCIIDigit(text[start-3]))
			if !okCountry {
				return false
			}
		} else if isASCIIAlpha(p) || p == '_' || p == '.' {
			return false
		}
	}
	if end < len(text) {
		n := text[end]
		if isASCIIDigit(n) || isASCIIAlpha(n) || n == '_' {
			return false
		}
		if n == '.' && end+1 < len(text) && isASCIIDigit(text[end+1]) {
			return false
		}
	}
	return true
}

func isMobileExcludedContext(text string, start, end int) bool {
	if start > 0 {
		p := text[start-1]
		// 路径段：/users/13800138000 等。
		if p == '/' || p == '\\' {
			return true
		}
		// 金额前缀。
		r, _ := utf8.DecodeLastRuneInString(text[:start])
		if r == '¥' || r == '￥' || r == '$' {
			return true
		}
	}
	if end < len(text) {
		if text[end] == '/' || text[end] == '\\' {
			return true
		}
	}
	// 键名上下文：order_id= / trace_id= / req= / amount= / bytes= 等。
	if isIDLikeContextKey(precedingContextWord(text, start)) {
		return true
	}
	// 金额/字节数后缀（允许中间有空格）。
	rest := strings.TrimLeft(text[end:], " \t")
	lowerRest := strings.ToLower(rest)
	if strings.HasPrefix(rest, "元") || strings.HasPrefix(rest, "字节") {
		return true
	}
	for _, suffix := range []string{"byte", "kb", "mb", "gb", "tb"} {
		if strings.HasPrefix(lowerRest, suffix) {
			return true
		}
	}
	return false
}

// --- 中国居民身份证号（18 位，ISO 7064 MOD 11-2 校验） ---

var cnIDCardRE = regexp.MustCompile(`[1-9][0-9]{5}(?:18|19|20)[0-9]{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12][0-9]|3[01])[0-9]{3}[0-9Xx]`)

var (
	idCardWeights    = [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	idCardCheckChars = "10X98765432"
)

func detectCNIDCards(text string, action Action) []Span {
	if action == ActionOff || len(text) < 18 || !containsASCIIDigit(text) {
		return nil
	}
	matches := cnIDCardRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		if start > 0 && (isASCIIDigit(text[start-1]) || isASCIIAlpha(text[start-1]) || text[start-1] == '_') {
			continue
		}
		if end < len(text) && (isASCIIDigit(text[end]) || isASCIIAlpha(text[end]) || text[end] == '_') {
			continue
		}
		if !validCNIDCard(text[start:end]) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindIDCard,
			Action:   action,
			Source:   "rule:cn_id_card",
			Priority: 60,
		})
	}
	return spans
}

func validCNIDCard(s string) bool {
	if len(s) != 18 {
		return false
	}
	sum := 0
	for i := 0; i < 17; i++ {
		c := s[i]
		if !isASCIIDigit(c) {
			return false
		}
		sum += int(c-'0') * idCardWeights[i]
	}
	last := s[17]
	if last == 'x' {
		last = 'X'
	}
	if last != idCardCheckChars[sum%11] {
		return false
	}
	year, err1 := strconv.Atoi(s[6:10])
	month, err2 := strconv.Atoi(s[10:12])
	day, err3 := strconv.Atoi(s[12:14])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if year < 1800 || year > 2099 || month < 1 || month > 12 || day < 1 || day > 31 {
		return false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return t.Year() == year && int(t.Month()) == month && t.Day() == day
}

// --- 银行卡号（13-19 位 + Luhn 校验） ---

var (
	bankCardContiguousRE = regexp.MustCompile(`[0-9]{13,}`)
	bankCardGroupedRE    = regexp.MustCompile(`[0-9]{4}(?:[ -][0-9]{4}){2,3}(?:[ -][0-9]{1,4})?`)
)

func detectBankCards(text string, action Action) []Span {
	if action == ActionOff || len(text) < 13 || !containsASCIIDigit(text) {
		return nil
	}
	var spans []Span
	seen := make(map[[2]int]struct{})
	scan := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringIndex(text, -1) {
			start, end := m[0], m[1]
			if _, dup := seen[[2]int{start, end}]; dup {
				continue
			}
			seen[[2]int{start, end}] = struct{}{}
			if start > 0 {
				p := text[start-1]
				if isASCIIAlnum(p) || p == '_' || p == '.' || p == '/' {
					continue
				}
			}
			if end < len(text) {
				n := text[end]
				if isASCIIAlnum(n) || n == '_' || n == '/' {
					continue
				}
				if n == '.' && end+1 < len(text) && isASCIIDigit(text[end+1]) {
					continue
				}
			}
			candidate := text[start:end]
			digits := stripCardSeparators(candidate)
			if len(digits) < 13 || len(digits) > 19 {
				continue
			}
			// 合理边界：银行卡 IIN 首位通常位于 2-6；也避免把毫秒时间戳 / 纯数字 ID 当卡号。
			if digits[0] < '2' || digits[0] > '6' {
				continue
			}
			if !luhnValid(digits) {
				continue
			}
			if isIDLikeContextKey(precedingContextWord(text, start)) {
				continue
			}
			spans = append(spans, Span{
				Start:    start,
				End:      end,
				Kind:     KindBankCard,
				Action:   action,
				Source:   "rule:bank_card",
				Priority: 58,
			})
		}
	}
	scan(bankCardContiguousRE)
	scan(bankCardGroupedRE)
	return spans
}

func stripCardSeparators(s string) string {
	if !strings.ContainsAny(s, " -") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func luhnValid(digits string) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// --- 本地绝对路径用户名（默认关闭） ---

var homePathRE = regexp.MustCompile(`(?i)(?:[A-Za-z]:\\Users\\|/Users/|/home/)([^/\\\s"'<>|]+)`)

func detectHomePaths(text string, action Action) []Span {
	if action == ActionOff || len(text) < 7 {
		return nil
	}
	if !strings.ContainsAny(text, "/\\") {
		return nil
	}
	matches := homePathRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		if len(m) < 4 || m[2] < 0 || m[3] <= m[2] {
			continue
		}
		user := text[m[2]:m[3]]
		if !isLikelyHomeUsername(user) {
			continue
		}
		spans = append(spans, Span{
			Start:    m[2],
			End:      m[3],
			Kind:     KindHomePath,
			Action:   action,
			Source:   "rule:home_path",
			Priority: 30,
		})
	}
	return spans
}

func isLikelyHomeUsername(user string) bool {
	if user == "" || len(user) > 64 {
		return false
	}
	if strings.ContainsAny(user, "$%{}") {
		return false
	}
	allDigits := true
	for i := 0; i < len(user); i++ {
		if !isASCIIDigit(user[i]) {
			allDigits = false
			break
		}
	}
	if allDigits {
		return false
	}
	switch strings.ToLower(user) {
	case "public", "shared", "default", "default user", "all users":
		return false
	}
	return true
}

// --- MAC 地址（默认关闭） ---

var macRE = regexp.MustCompile(`\b(?:[0-9A-Fa-f]{2}[:-]){5}[0-9A-Fa-f]{2}\b`)

func detectMACs(text string, action Action) []Span {
	if action == ActionOff || len(text) < 17 {
		return nil
	}
	if !strings.ContainsAny(text, ":-") {
		return nil
	}
	matches := macRE.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var spans []Span
	for _, m := range matches {
		start, end := m[0], m[1]
		if start > 0 {
			p := text[start-1]
			if isHexByte(p) || p == ':' || p == '-' {
				continue
			}
		}
		if end < len(text) {
			n := text[end]
			if isHexByte(n) || n == ':' || n == '-' {
				continue
			}
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Kind:     KindMAC,
			Action:   action,
			Source:   "rule:mac",
			Priority: 30,
		})
	}
	return spans
}
