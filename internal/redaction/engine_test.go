package redaction

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// --- 测试辅助 ---

func mustCompile(t *testing.T, spec PolicySpec) *CompiledPolicy {
	t.Helper()
	p, err := CompilePolicy(spec)
	if err != nil {
		t.Fatalf("CompilePolicy 失败: %v", err)
	}
	return p
}

func newTestEngine(t *testing.T, spec PolicySpec) (*Engine, *Vault) {
	t.Helper()
	p := mustCompile(t, spec)
	v, err := NewVaultWithSecret([]byte("unit-test-secret"), 1000, time.Minute)
	if err != nil {
		t.Fatalf("NewVaultWithSecret 失败: %v", err)
	}
	return NewEngine(p, v), v
}

func hasPlaceholderPrefix(text, kind string) bool {
	return strings.Contains(text, PlaceholderPrefix+kind+"_")
}

// --- 占位符解析 ---

func TestPlaceholderFormatAndParse(t *testing.T) {
	if got := FormatPlaceholder("ip", "a3f9c1e2"); got != "__AIGW_IP_a3f9c1e2__" {
		t.Fatalf("FormatPlaceholder = %q", got)
	}
	if got := FormatRedactedMask("api_key"); got != "__AIGW_REDACTED_API_KEY__" {
		t.Fatalf("FormatRedactedMask = %q", got)
	}

	strictCases := []struct {
		token string
		kind  string
		hash8 string
		ok    bool
	}{
		{"__AIGW_IP_a3f9c1e2__", "IP", "a3f9c1e2", true},
		{"__AIGW_API_KEY_0123abcd__", "API_KEY", "0123abcd", true},
		{"__AIGW_IP_A3F9C1E2__", "", "", false},
		{"__AIGW_IP_a3f9c1e__", "", "", false},
		{"__AIGW_REDACTED_API_KEY__", "", "", false},
		{"__aigw_ip_a3f9c1e2__", "", "", false},
		{"__AIGW_IP_ a3f9c1e2 __", "", "", false},
		{"__AIGW_IP_a3f9c1e2__ ", "", "", false},
		{"prefix__AIGW_IP_a3f9c1e2__", "", "", false},
		{"__AIGW_IP_a3f9c1e2__suffix", "", "", false},
		{"__AIGW_IP_a3f9c1g2__", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range strictCases {
		kind, hash8, ok := ParsePlaceholder(tc.token)
		if ok != tc.ok || kind != tc.kind || hash8 != tc.hash8 {
			t.Errorf("ParsePlaceholder(%q) = (%q,%q,%v), want (%q,%q,%v)",
				tc.token, kind, hash8, ok, tc.kind, tc.hash8, tc.ok)
		}
	}

	lenientCases := []struct {
		token string
		kind  string
		hash8 string
		ok    bool
	}{
		{"__AIGW_IP_a3f9c1e2__", "IP", "a3f9c1e2", true},
		{"__aigw_ip_a3f9c1e2__", "IP", "a3f9c1e2", true},
		{"__AIGW_IP_A3F9C1E2__", "IP", "a3f9c1e2", true},
		{"__AIGW_IP_ a3f9c1e2 __", "IP", "a3f9c1e2", true},
		{"  __AIGW_IP_a3f9c1e2__  ", "IP", "a3f9c1e2", true},
		{"__AIGW_ API_KEY _0123ABCD __", "API_KEY", "0123abcd", true},
		{"__AIGW_REDACTED_API_KEY__", "", "", false},
		{"__AIGW_IP_xyz__", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range lenientCases {
		kind, hash8, ok := ParsePlaceholderLenient(tc.token)
		if ok != tc.ok || kind != tc.kind || hash8 != tc.hash8 {
			t.Errorf("ParsePlaceholderLenient(%q) = (%q,%q,%v), want (%q,%q,%v)",
				tc.token, kind, hash8, ok, tc.kind, tc.hash8, tc.ok)
		}
	}

	maskCases := []struct {
		token string
		kind  string
		ok    bool
	}{
		{"__AIGW_REDACTED_API_KEY__", "API_KEY", true},
		{"__AIGW_REDACTED_PRIVATE_KEY__", "PRIVATE_KEY", true},
		{"__aigw_redacted_ip__", "", false},
		{"__AIGW_REDACTED_IP", "", false},
		{"__AIGW_REDACTED___", "", false},
	}
	for _, tc := range maskCases {
		kind, ok := ParseRedactedMask(tc.token)
		if ok != tc.ok || kind != tc.kind {
			t.Errorf("ParseRedactedMask(%q) = (%q,%v), want (%q,%v)", tc.token, kind, ok, tc.kind, tc.ok)
		}
		if IsRedactedMask(tc.token) != tc.ok {
			t.Errorf("IsRedactedMask(%q) = %v", tc.token, !tc.ok)
		}
	}
	if kind, ok := ParseRedactedMaskLenient("  __aigw_redacted_ip__  "); !ok || kind != "IP" {
		t.Fatalf("ParseRedactedMaskLenient 宽容失败: %q %v", kind, ok)
	}
}

// --- Vault ---

func TestVaultDeterministicHashAndLookup(t *testing.T) {
	v1, err := NewVaultWithSecret([]byte("secret-a"), 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := NewVaultWithSecret([]byte("secret-a"), 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	v3, err := NewVaultWithSecret([]byte("secret-b"), 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	h1 := v1.Hash("IP", "10.0.1.24")
	h2 := v2.Hash("ip", "10.0.1.24")
	if h1 != h2 {
		t.Fatalf("同密钥同值哈希应一致: %s vs %s", h1, h2)
	}
	if len(h1) != PlaceholderHashLen || !isHash8(h1) {
		t.Fatalf("哈希格式非法: %q", h1)
	}
	if h3 := v3.Hash("IP", "10.0.1.24"); h3 == h1 {
		t.Fatalf("不同密钥不应产生相同哈希")
	}
	if h4 := v1.Hash("EMAIL", "10.0.1.24"); h4 == h1 {
		t.Fatalf("不同 KIND 不应产生相同哈希")
	}
	if h5 := v1.Hash("IP", "10.0.1.25"); h5 == h1 {
		t.Fatalf("不同值不应产生相同哈希")
	}

	ph, hash8 := v1.Placeholder("IP", "10.0.1.24")
	if ph != FormatPlaceholder("IP", h1) || hash8 != h1 {
		t.Fatalf("Placeholder = (%s,%s)", ph, hash8)
	}
	v1.Put(hash8, "IP", "10.0.1.24")
	if raw, ok := v1.Lookup(ph); !ok || raw != "10.0.1.24" {
		t.Fatalf("Lookup 失败: %q %v", raw, ok)
	}
	if raw, ok := v1.LookupByHash(hash8); !ok || raw != "10.0.1.24" {
		t.Fatalf("LookupByHash 失败: %q %v", raw, ok)
	}
	// 宽容占位符也可命中
	if raw, ok := v1.Lookup("__aigw_ip_" + hash8 + "__"); !ok || raw != "10.0.1.24" {
		t.Fatalf("宽容 Lookup 失败: %q %v", raw, ok)
	}
	// 错误 KIND 不命中
	if _, ok := v1.Lookup(FormatPlaceholder("EMAIL", hash8)); ok {
		t.Fatalf("KIND 不匹配不应命中")
	}
	if got := v1.Len(); got != 1 {
		t.Fatalf("Len = %d, want 1", got)
	}
	if cleared := v1.Clear(); cleared != 1 {
		t.Fatalf("Clear = %d, want 1", cleared)
	}
	if v1.Len() != 0 {
		t.Fatalf("Clear 后 Len = %d", v1.Len())
	}
}

func TestVaultTTLAndLRU(t *testing.T) {
	now := time.Unix(1000, 0)
	v, err := NewVaultWithOptions(VaultOptions{
		MaxEntries: 2,
		TTL:        10 * time.Second,
		Secret:     []byte("ttl-test"),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	v.Put("aaaaaaaa", "IP", "10.0.0.1")
	if raw, ok := v.LookupByHash("aaaaaaaa"); !ok || raw != "10.0.0.1" {
		t.Fatalf("写入后应可查")
	}
	now = now.Add(11 * time.Second)
	if _, ok := v.LookupByHash("aaaaaaaa"); ok {
		t.Fatalf("TTL 过期后不应命中")
	}
	if v.Len() != 0 {
		t.Fatalf("过期后 Len = %d", v.Len())
	}

	// LRU：访问 a 后写 c，应淘汰最久未使用的 b
	now = now.Add(time.Hour)
	v.Put("aaaaaaaa", "IP", "a")
	v.Put("bbbbbbbb", "IP", "b")
	if _, ok := v.LookupByHash("aaaaaaaa"); !ok {
		t.Fatalf("a 应存在")
	}
	v.Put("cccccccc", "IP", "c")
	if _, ok := v.LookupByHash("bbbbbbbb"); ok {
		t.Fatalf("b 应被 LRU 淘汰")
	}
	if _, ok := v.LookupByHash("aaaaaaaa"); !ok {
		t.Fatalf("a 应保留")
	}
	if _, ok := v.LookupByHash("cccccccc"); !ok {
		t.Fatalf("c 应保留")
	}
	if v.Len() != 2 {
		t.Fatalf("Len = %d, want 2", v.Len())
	}
}

func TestVaultConcurrent(t *testing.T) {
	v, err := NewVaultWithSecret([]byte("concurrent-secret"), 256, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				kind := "IP"
				val := fmt.Sprintf("10.0.%d.%d", id, i%250+1)
				ph, hash8 := v.Placeholder(kind, val)
				v.Put(hash8, kind, val)
				// Clear 并发执行时允许未命中，仅校验命中项的值一致。
				if raw, ok := v.Lookup(ph); ok && raw != val {
					t.Errorf("并发行查值不一致: %q want %q", raw, val)
					return
				}
				if raw, ok := v.LookupByHash(hash8); ok && raw != val {
					t.Errorf("并发哈希查值不一致: %q want %q", raw, val)
					return
				}
				if i%50 == 0 {
					_ = v.Len()
				}
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = v.Clear()
			_ = v.Len()
		}
	}()
	wg.Wait()
}

// --- RequestTable ---

func TestRequestTable(t *testing.T) {
	tbl := NewRequestTable()
	ph := "__AIGW_IP_a3f9c1e2__"
	tbl.Record(ph, "a3f9c1e2", "IP", "10.0.0.8")
	if tbl.Count() != 1 {
		t.Fatalf("Count = %d", tbl.Count())
	}
	if raw, ok := tbl.Lookup(ph); !ok || raw != "10.0.0.8" {
		t.Fatalf("Lookup 失败: %q %v", raw, ok)
	}
	if raw, ok := tbl.Lookup("__aigw_ip_a3f9c1e2__"); !ok || raw != "10.0.0.8" {
		t.Fatalf("宽容 Lookup 失败: %q %v", raw, ok)
	}
	if raw, ok := tbl.LookupByHash("a3f9c1e2"); !ok || raw != "10.0.0.8" {
		t.Fatalf("LookupByHash 失败: %q %v", raw, ok)
	}
	if _, ok := tbl.Lookup(FormatPlaceholder("EMAIL", "a3f9c1e2")); ok {
		t.Fatalf("KIND 不匹配不应命中")
	}
	if _, ok := tbl.Lookup("__AIGW_IP_ffffffff__"); ok {
		t.Fatalf("未知占位符不应命中")
	}
	if cleared := tbl.Clear(); cleared != 1 || tbl.Count() != 0 {
		t.Fatalf("Clear 失败: %d count=%d", cleared, tbl.Count())
	}
	// nil 安全性
	var nilTbl *RequestTable
	nilTbl.Record(ph, "a3f9c1e2", "IP", "x")
	if _, ok := nilTbl.Lookup(ph); ok {
		t.Fatalf("nil RequestTable Lookup 应返回 false")
	}
	if nilTbl.Count() != 0 {
		t.Fatalf("nil RequestTable Count 应为 0")
	}

	// 先查 RequestTable，再回退查 Vault
	v, err := NewVaultWithSecret([]byte("fallback-test"), 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	vPh, vHash := v.Placeholder("EMAIL", "alice@corp.com")
	v.Put(vHash, "EMAIL", "alice@corp.com")
	tbl2 := NewRequestTable()
	if _, ok := tbl2.Lookup(vPh); ok {
		t.Fatalf("未绑定兜底 Vault 时不应命中")
	}
	tbl2.SetFallbackVault(v)
	if raw, ok := tbl2.Lookup(vPh); !ok || raw != "alice@corp.com" {
		t.Fatalf("回退 Vault 查找失败: %q %v", raw, ok)
	}
	if raw, ok := tbl2.LookupByHash(vHash); !ok || raw != "alice@corp.com" {
		t.Fatalf("回退 Vault 哈希查找失败: %q %v", raw, ok)
	}
	if raw, ok := LookupRestore(vPh, NewRequestTable(), v); !ok || raw != "alice@corp.com" {
		t.Fatalf("LookupRestore 回退失败: %q %v", raw, ok)
	}
	if _, ok := LookupRestore("__AIGW_EMAIL_00000000__", nil, v); ok {
		t.Fatalf("未知占位符不应命中")
	}
}

// --- 预览 ---

func TestPreviewSecretForLog(t *testing.T) {
	cases := []struct {
		kind string
		raw  string
		want string
	}{
		{KindPassword, "correct-horse", "co••••"},
		{KindAPIKey, "sk-abcdefghijkl", "sk••••"},
		{KindPrivateKey, "ab", "****"},
		{"CUSTOM_CREDENTIAL", "密钥示例值", "密钥••••"},
		{KindTerm, "demo-term", "de••••"},
		{KindEmail, "alice@example.com", "alic….com"},
	}
	for _, tc := range cases {
		if got := PreviewSecretForLog(tc.kind, tc.raw); got != tc.want {
			t.Errorf("PreviewSecretForLog(%q, %q) = %q, want %q", tc.kind, tc.raw, got, tc.want)
		}
	}
}

func TestPreviewSecret(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"abc", "****"},
		{"abcd", "****"},
		{"abcde", "ab…de"},
		{"12345678", "12…78"},
		{"sk-proj-xxxx1234", "sk-p…1234"},
	}
	for _, tc := range cases {
		got := PreviewSecret(tc.raw)
		if got != tc.want {
			t.Errorf("PreviewSecret(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if tc.raw != "" && tc.raw != got && strings.Contains(got, tc.raw) {
			t.Errorf("预览不应包含完整原值")
		}
		if len([]rune(tc.raw)) > 4 && strings.Contains(got, tc.raw) {
			t.Errorf("预览泄露原文: %q", got)
		}
	}
}

// --- 策略编译 ---

func TestCompilePolicyValidation(t *testing.T) {
	p := mustCompile(t, PolicySpec{})
	if p.Action(CategoryPrivateKey) != ActionRedact {
		t.Fatalf("private_key 默认应为 redact")
	}
	if p.Action(CategoryAPIKey) != ActionMask {
		t.Fatalf("api_key 默认应为 mask")
	}
	for _, cat := range []string{CategoryHighEntropy, CategoryHomePath, CategoryMAC} {
		if p.Action(cat) != ActionOff {
			t.Fatalf("%s 默认应为 off, got %s", cat, p.Action(cat))
		}
	}
	if !p.InjectPreserveHint() || p.SkipSystem() || p.OrphanToolAction() != "block" || p.FailMode() != "closed" {
		t.Fatalf("默认元信息不符: hint=%v skip=%v orphan=%s fail=%s",
			p.InjectPreserveHint(), p.SkipSystem(), p.OrphanToolAction(), p.FailMode())
	}

	f := false
	p2 := mustCompile(t, PolicySpec{
		Name:               "custom",
		Description:        "desc",
		SkipSystem:         true,
		InjectPreserveHint: &f,
		OrphanToolAction:   "warn",
		FailMode:           "open",
		Categories: map[string]Action{
			CategoryPrivateKey:  ActionBlock,
			CategoryHighEntropy: ActionMask,
		},
	})
	if p2.Name() != "custom" || p2.Description() != "desc" || !p2.SkipSystem() || p2.InjectPreserveHint() ||
		p2.OrphanToolAction() != "warn" || p2.FailMode() != "open" {
		t.Fatalf("覆盖元信息不符")
	}
	if p2.Action(CategoryPrivateKey) != ActionBlock || p2.Action(CategoryHighEntropy) != ActionMask {
		t.Fatalf("类别覆盖失败")
	}
	if p2.Action("unknown") != ActionOff {
		t.Fatalf("未知类别应返回 off")
	}

	badSpecs := []struct {
		name string
		spec PolicySpec
	}{
		{"未知类别", PolicySpec{Categories: map[string]Action{"nope": ActionMask}}},
		{"非法动作", PolicySpec{Categories: map[string]Action{CategoryIP: "whatever"}}},
		{"空动作", PolicySpec{Categories: map[string]Action{CategoryIP: ""}}},
		{"非法 orphan", PolicySpec{OrphanToolAction: "ignore"}},
		{"非法 failMode", PolicySpec{FailMode: "maybe"}},
		{"空词", PolicySpec{CustomWords: []CustomWordSpec{{Value: ""}}}},
		{"词非法动作", PolicySpec{CustomWords: []CustomWordSpec{{Value: "x", Action: ActionOff}}}},
		{"规则名小写", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "bad", Prefix: "x_"}}}},
		{"规则名保留", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "API_KEY", Prefix: "x_"}}}},
		{"规则名REDACTED", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "REDACTED_X", Prefix: "x_"}}}},
		{"规则名太短", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "A", Prefix: "x_"}}}},
		{"规则都空", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "OK_1"}}}},
		{"规则都填", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "OK_1", Prefix: "a", Pattern: "b"}}}},
		{"规则坏正则", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "OK_1", Pattern: "("}}}},
		{"规则匹配空串", PolicySpec{CustomRules: []CustomRuleSpec{{Name: "OK_1", Pattern: "a*"}}}},
		{"规则重复", PolicySpec{CustomRules: []CustomRuleSpec{
			{Name: "DUP_1", Prefix: "a_"},
			{Name: "DUP_1", Prefix: "b_"},
		}}},
		{"白名单空", PolicySpec{NeverMask: []NeverMaskSpec{{Value: ""}}}},
		{"白名单坏正则", PolicySpec{NeverMask: []NeverMaskSpec{{Value: "(", IsRegex: true}}}},
		{"白名单匹配空串", PolicySpec{NeverMask: []NeverMaskSpec{{Value: ".*", IsRegex: true}}}},
	}
	for _, tc := range badSpecs {
		if _, err := CompilePolicy(tc.spec); err == nil {
			t.Errorf("%s: 应编译失败", tc.name)
		}
	}
}

// --- 凭据检测 ---

func TestDetectSecrets(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{})

	// 生成合法 JWT（header 含 "alg"）
	jwtHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	jwtPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"1234567890"}`))
	validJWT := jwtHeader + "." + jwtPayload + ".signature1234567890"
	badJWTHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"foo":"bar"}`))
	badJWT := badJWTHeader + "." + jwtPayload + ".signature1234567890"

	privateKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----"

	cases := []struct {
		name   string
		input  string
		kind   string
		source string
		// unchanged 为 true 时表示预期不命中
		unchanged bool
	}{
		{name: "OpenAI sk-proj", input: "OPENAI_API_KEY=sk-proj-xxxx1234", kind: KindAPIKey, source: "rule:openai_key"},
		{name: "OpenAI sk", input: "key sk-abcdefgh12345678", kind: KindAPIKey, source: "rule:openai_key"},
		{name: "Anthropic", input: "token sk-ant-api03-abcdefgh12345678", kind: KindAPIKey, source: "rule:anthropic_key"},
		{name: "GitHub ghp", input: "x ghp_abcdefghij1234567890", kind: KindAPIKey, source: "rule:github_pat"},
		{name: "GitHub fine", input: "x github_pat_11abcdefghijklmnop_abcdefgh1234", kind: KindAPIKey, source: "rule:github_fine_pat"},
		{name: "GitLab", input: "x glpat-abcdefgh12345678", kind: KindAPIKey, source: "rule:gitlab_pat"},
		{name: "AWS AKIA", input: "x AKIAIOSFODNN7EXAMPLE", kind: KindAPIKey, source: "rule:aws_access_key"},
		{name: "AWS ASIA", input: "x ASIAIOSFODNN7EXAMPLE", kind: KindAPIKey, source: "rule:aws_access_key"},
		{name: "Google", input: "x AIzaSyA1234567890abcdefghijklmnopqrstuv", kind: KindAPIKey, source: "rule:google_api_key"},
		{name: "Slack", input: "x xoxb-1234567890-abcdefghij", kind: KindAPIKey, source: "rule:slack_token"},
		{name: "Stripe", input: "x sk_live_abcdefgh12345678", kind: KindAPIKey, source: "rule:stripe_key"},
		{name: "Stripe restricted", input: "x rk_live_abcdefgh12345678", kind: KindAPIKey, source: "rule:stripe_key"},
		{name: "HuggingFace", input: "x hf_abcdefghijklmnop1234", kind: KindAPIKey, source: "rule:huggingface_token"},
		{name: "Groq", input: "x gsk_abcdefgh12345678", kind: KindAPIKey, source: "rule:groq_key"},
		{name: "xAI", input: "x xai-abcdefgh12345678", kind: KindAPIKey, source: "rule:xai_key"},
		{name: "npm", input: "x npm_abcdefgh12345678", kind: KindAPIKey, source: "rule:npm_token"},
		{name: "PyPI", input: "x pypi-AbCdEfGhIj123456", kind: KindAPIKey, source: "rule:pypi_token"},
		{name: "DigitalOcean", input: "x dop_v1_0123456789abcdef0123456789abcdef", kind: KindAPIKey, source: "rule:digitalocean_token"},
		{name: "SendGrid", input: "x SG.abcdefghijklmnop.qrstuvwxyz123456", kind: KindAPIKey, source: "rule:sendgrid_key"},
		{name: "Cloudflare", input: "x cfut_abcdefgh12345678", kind: KindAPIKey, source: "rule:cloudflare_token"},
		{name: "JWT valid", input: "Authorization: Bearer " + validJWT, kind: KindJWT, source: "rule:jwt"},
		{name: "JWT no alg", input: "Bearer " + badJWT, unchanged: true},
		{name: "私钥块", input: "here:\n" + privateKey + "\nend", kind: KindPrivateKey, source: "rule:private_key_block"},
		{name: "连接串", input: "postgres://admin:s3cr3tPass@db.example.internal:5432/app", kind: KindConnStr, source: "rule:conn_str"},
		{name: "连接串仅密码", input: "redis://:s3cr3t@cache.internal:6379/0", kind: KindConnStr, source: "rule:conn_str"},
		{name: "连接串模板豁免1", input: "postgres://user:${DB_PASS}@host/db", unchanged: true},
		{name: "连接串模板豁免2", input: "mysql://user:$DB_PASS@host/db", unchanged: true},
		{name: "连接串占位豁免", input: "postgres://user:changeme@host/db", unchanged: true},
		{name: "kv =", input: "password=hunter2", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv 含井号密码", input: "password=p@ss#word", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv 注释", input: "password: # 这里是注释\nnext=1", unchanged: true},
		{name: "kv 大写环境变量", input: "DB_PASSWORD=abc12345", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv 引号", input: `{"password": "hunter 2"}`, kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv yaml", input: "api_key: plainSecretValue123", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv client_secret", input: "client_secret: s3cr3tValue99", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv markdown 加粗", input: "**password**: hunter2", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv markdown 加粗含冒号", input: "**password:** hunter2", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv markdown 加粗值", input: "password: **hunter2**", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv AWS secret access key", input: "AWS_SECRET_ACCESS_KEY=abc12345", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv markdown 反引号", input: "`refresh_token` = `abc123def456`", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv 与 API Key 重叠取高优先级", input: `{"api_key": "sk-proj-xxxx1234"}`, kind: KindAPIKey, source: "rule:openai_key"},
		{name: "kv Bearer 前缀", input: "token: Bearer opaqueTokenValue123", kind: KindPassword, source: "rule:secret_kv"},
		{name: "kv 模板 ${}", input: "password=${DB_PASS}", unchanged: true},
		{name: "kv 模板 $VAR", input: "password=$DB_PASS", unchanged: true},
		{name: "kv 模板 %s", input: `fmt.Sprintf("password=%s", p)`, unchanged: true},
		{name: "kv 模板 %v", input: `password=%v`, unchanged: true},
		{name: "kv 模板 {{}}", input: "password={{ .Values.dbPassword }}", unchanged: true},
		{name: "kv 模板 <>", input: "password=<your_key>", unchanged: true},
		{name: "kv process.env", input: "password=process.env.DB_PASS", unchanged: true},
		{name: "kv os.Getenv", input: `password=os.Getenv("DB_PASS")`, unchanged: true},
		{name: "kv YOUR_API_KEY", input: "api_key=YOUR_API_KEY", unchanged: true},
		{name: "kv changeme", input: "secret=changeme", unchanged: true},
		{name: "kv placeholder", input: "password=placeholder", unchanged: true},
		{name: "kv xxx", input: "password=xxx", unchanged: true},
		{name: "kv max_tokens 不误伤", input: "max_tokens=100", unchanged: true},
		{name: "kv tokens 不误伤", input: "{\"tokens\": \"abc12345\"}", unchanged: true},
		{name: "高熵默认关闭", input: "token Xk9mP2qR7sT4vW8yZ3bC6nF1", unchanged: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := engine.RedactText(tc.input, NewRequestTable(), nil)
			if err != nil {
				t.Fatalf("RedactText 返回错误: %v", err)
			}
			if tc.unchanged {
				if len(res.Hits) != 0 || res.Text != tc.input {
					t.Fatalf("预期不命中，got hits=%+v text=%q", res.Hits, res.Text)
				}
				return
			}
			if len(res.Hits) != 1 {
				t.Fatalf("预期命中 1 处，got %d: %+v\noutput=%q", len(res.Hits), res.Hits, res.Text)
			}
			hit := res.Hits[0]
			if hit.Kind != tc.kind {
				t.Fatalf("Kind = %s, want %s", hit.Kind, tc.kind)
			}
			if tc.source != "" && hit.Source != tc.source {
				t.Fatalf("Source = %s, want %s", tc.source, tc.source)
			}
			if res.Text == tc.input {
				t.Fatalf("输出未发生变化: %q", res.Text)
			}
			if tc.kind == KindPrivateKey {
				if !strings.Contains(res.Text, "__AIGW_REDACTED_PRIVATE_KEY__") {
					t.Fatalf("私钥默认应不可逆掩码，got %q", res.Text)
				}
			}
			if hit.Preview == "" || strings.Contains(res.Text, tc.input) {
				t.Fatalf("输出异常或泄露原文: %q", res.Text)
			}
		})
	}
}

func TestHighEntropyOptIn(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{
		Categories: map[string]Action{CategoryHighEntropy: ActionMask},
	})
	secret := "Xk9mP2qR7sT4vW8yZ3bC6nF1"
	res, err := engine.RedactText("v="+secret, NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Kind != KindHighEntropy || res.Hits[0].Source != "rule:high_entropy" {
		t.Fatalf("高熵应命中: %+v", res.Hits)
	}
	if strings.Contains(res.Text, secret) || !hasPlaceholderPrefix(res.Text, KindHighEntropy) {
		t.Fatalf("高熵替换异常: %q", res.Text)
	}

	unchanged := []string{
		// SHA-1 40 hex
		"a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		// SHA-256 64 hex
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		// UUID
		"550e8400-e29b-41d4-a716-446655440000",
		// data URL 图片
		"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==",
		// 短 token
		"Ab3dE5fG7hI9jK1l",
	}
	for _, u := range unchanged {
		res, err := engine.RedactText(u, NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 0 {
			t.Errorf("预期高熵不命中 %q，got %+v", u, res.Hits)
		}
	}
}

// --- PII ---

func TestDetectPII(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{})

	cases := []struct {
		name      string
		input     string
		kind      string
		unchanged bool
	}{
		// IPv4
		{name: "公网IP", input: "host=10.0.1.24", kind: KindIP},
		{name: "内网IP", input: "addr 192.168.1.1:8080", kind: KindIP},
		{name: "IP 127", input: "127.0.0.1", unchanged: true},
		{name: "IP 0.0.0.0", input: "0.0.0.0", unchanged: true},
		{name: "IP 广播", input: "255.255.255.255", unchanged: true},
		{name: "IP 版本v前缀", input: "v1.2.3.4", unchanged: true},
		{name: "IP version词", input: "version 1.2.3.4", unchanged: true},
		{name: "IP version JSON", input: `{"version": "1.2.3.4"}`, unchanged: true},
		{name: "IP 五段数字", input: "1.2.3.4.5", unchanged: true},
		{name: "IP 越界", input: "999.1.1.1", unchanged: true},
		{name: "IP 前导零", input: "01.2.3.4", unchanged: true},
		{name: "IP 句末句号", input: "server 10.0.0.5.", kind: KindIP},
		// Email
		{name: "邮箱", input: "mail alice@corp.com.", kind: KindEmail},
		{name: "邮箱子域", input: "dev@eng.corp.io", kind: KindEmail},
		{name: "邮箱 noreply", input: "noreply@corp.com", unchanged: true},
		{name: "邮箱 no-reply", input: "no-reply@corp.com", unchanged: true},
		{name: "邮箱 example.com", input: "alice@example.com", unchanged: true},
		{name: "邮箱 example.org子域", input: "a@sub.example.org", unchanged: true},
		{name: "邮箱 example.net", input: "bob@example.net", unchanged: true},
		{name: "邮箱 localhost", input: "root@localhost", unchanged: true},
		{name: "邮箱 非法TLD", input: "a@b.c", unchanged: true},
		// 手机号
		{name: "手机号", input: "电话13800138000", kind: KindPhone},
		{name: "手机号 +86", input: "tel=+8613800138000", kind: KindPhone},
		{name: "手机号 order_id", input: "order_id=13800138000", unchanged: true},
		{name: "手机号 trace_id", input: `"trace_id": "13800138000"`, unchanged: true},
		{name: "手机号 trace 空格", input: "trace 13800138000", unchanged: true},
		{name: "手机号 req", input: "req=13800138000", unchanged: true},
		{name: "手机号 路径", input: "/users/13800138000/profile", unchanged: true},
		{name: "手机号 金额", input: "amount=13800138000", unchanged: true},
		{name: "手机号 元", input: "13800138000元", unchanged: true},
		{name: "手机号 字节", input: "size=13800138000", unchanged: true},
		{name: "手机号 字节后缀", input: "13800138000 bytes", unchanged: true},
		{name: "手机号 金额前缀", input: "¥13800138000", unchanged: true},
		{name: "手机号 tel键", input: "tel=13800138000", kind: KindPhone},
		{name: "手机号 号段非法", input: "12800138000", unchanged: true},
		{name: "手机号 12位", input: "138001380001", unchanged: true},
		// 身份证
		{name: "身份证合法", input: "id 11010519491231002X end", kind: KindIDCard},
		{name: "身份证校验失败", input: "id 110105194912310021 end", unchanged: true},
		{name: "身份证日期非法", input: "id 11010519490230002X end", unchanged: true},
		// 银行卡
		{name: "银行卡Visa", input: "card 4111111111111111", kind: KindBankCard},
		{name: "银行卡分组", input: "card 4111 1111 1111 1111", kind: KindBankCard},
		{name: "银行卡Luhn失败", input: "card 4111111111111112", unchanged: true},
		{name: "银行卡 order上下文", input: "order_id=4111111111111111", unchanged: true},
		{name: "银行卡 amount上下文", input: "amount: 4111111111111111", unchanged: true},
		{name: "银行卡 20位", input: "41111111111111111111", unchanged: true},
		{name: "银行卡 首位1", input: "1411111111111116", unchanged: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := engine.RedactText(tc.input, NewRequestTable(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.unchanged {
				if len(res.Hits) != 0 || res.Text != tc.input {
					t.Fatalf("预期不命中，got hits=%+v text=%q", res.Hits, res.Text)
				}
				return
			}
			if len(res.Hits) != 1 || res.Hits[0].Kind != tc.kind {
				t.Fatalf("预期命中 1 处 %s，got %+v\noutput=%q", tc.kind, res.Hits, res.Text)
			}
			if !hasPlaceholderPrefix(res.Text, tc.kind) {
				t.Fatalf("输出缺少占位符: %q", res.Text)
			}
		})
	}
}

func TestOptInHomePathAndMAC(t *testing.T) {
	offEngine, _ := newTestEngine(t, PolicySpec{})
	for _, s := range []string{"/Users/alice/projects/app", "/home/bob", `C:\Users\carol\dev`, "00:1A:2B:3C:4D:5E"} {
		res, err := offEngine.RedactText(s, NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 0 {
			t.Errorf("默认关闭类别不应命中 %q: %+v", s, res.Hits)
		}
	}

	engine, _ := newTestEngine(t, PolicySpec{Categories: map[string]Action{
		CategoryHomePath: ActionMask,
		CategoryMAC:      ActionMask,
	}})
	cases := []struct {
		input string
		want  string
		kind  string
	}{
		{"/Users/alice/projects/app", "/Users/", KindHomePath},
		{"/home/bob", "/home/", KindHomePath},
		{`C:\Users\carol\dev`, `C:\Users\`, KindHomePath},
		{"00:1A:2B:3C:4D:5E", "", KindMAC},
	}
	for _, tc := range cases {
		res, err := engine.RedactText(tc.input, NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 1 || res.Hits[0].Kind != tc.kind {
			t.Fatalf("%q 命中异常: %+v -> %q", tc.input, res.Hits, res.Text)
		}
		if !strings.Contains(res.Text, "__AIGW_"+tc.kind+"_") {
			t.Fatalf("%q 输出缺少占位符: %q", tc.input, res.Text)
		}
	}
	// 数字用户名与非具体用户名不命中
	for _, s := range []string{"/home/123456", "/Users/Public/x", "/home/${USER}/x"} {
		res, err := engine.RedactText(s, NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 0 {
			t.Errorf("%q 不应命中: %+v", s, res.Hits)
		}
	}
}

// --- 自定义词表/规则/白名单 ---

func TestCustomWordsRulesAndNeverMask(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{
		CustomWords: []CustomWordSpec{
			{Value: "Nightjar", IgnoreCase: true, WholeWord: true, Action: ActionMask},
			{Value: "代号甲", IgnoreCase: false, WholeWord: false, Action: ActionRedact},
		},
		CustomRules: []CustomRuleSpec{
			{Name: "INTERNAL_TOKEN", Prefix: "corp_tk_", Action: ActionMask},
			{Name: "TICKET_ID", Pattern: `INT-[0-9]{4}`, Action: ActionMask},
		},
		NeverMask: []NeverMaskSpec{
			{Value: "10.0.0.1"},
			{Value: `203\.0\.113\.\d+`, IsRegex: true},
		},
	})

	input := "nightjar nightjarX xnightjar Nightjar 代号甲 corp_tk_abc123 INT-1234"
	res, err := engine.RedactText(input, NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 5 {
		t.Fatalf("预期 5 处命中，got %d: %+v\noutput=%q", len(res.Hits), res.Hits, res.Text)
	}
	if strings.HasPrefix(res.Text, "nightjar") || strings.Contains(res.Text, " Nightjar") {
		t.Fatalf("Nightjar 应被全部替换: %q", res.Text)
	}
	if !strings.Contains(res.Text, "nightjarX") || !strings.Contains(res.Text, "xnightjar") {
		t.Fatalf("wholeWord 误伤子串: %q", res.Text)
	}
	if !hasPlaceholderPrefix(res.Text, KindTerm) || !hasPlaceholderPrefix(res.Text, "INTERNAL_TOKEN") || !hasPlaceholderPrefix(res.Text, "TICKET_ID") {
		t.Fatalf("输出缺少预期占位符: %q", res.Text)
	}
	if !strings.Contains(res.Text, "__AIGW_REDACTED_TERM__") {
		t.Fatalf("中文词应不可逆掩码: %q", res.Text)
	}
	if !strings.Contains(res.Text, KindTerm) {
		t.Fatalf("TERM 占位符缺失")
	}

	// neverMask 白名单优先于 IP 检测。
	ipRes, err := engine.RedactText("a 10.0.0.1 b 203.0.113.5 c 10.0.0.2", NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ipRes.Hits) != 1 || ipRes.Hits[0].Kind != KindIP {
		t.Fatalf("预期仅 10.0.0.2 命中，got %+v -> %q", ipRes.Hits, ipRes.Text)
	}
	if !strings.Contains(ipRes.Text, "10.0.0.1") || !strings.Contains(ipRes.Text, "203.0.113.5") {
		t.Fatalf("白名单项被误脱敏: %q", ipRes.Text)
	}

	// 白名单字面量同样豁免自定义词与外部注入区间。
	wordEngine, _ := newTestEngine(t, PolicySpec{
		CustomWords: []CustomWordSpec{{Value: "SecretWord", Action: ActionMask}},
		NeverMask:   []NeverMaskSpec{{Value: "SecretWord"}},
	})
	wr, err := wordEngine.RedactText("SecretWord", NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(wr.Hits) != 0 || wr.Text != "SecretWord" {
		t.Fatalf("白名单未豁免自定义词: %+v", wr)
	}
	ir, err := wordEngine.RedactText("hello world", NewRequestTable(), []Span{
		{Start: 0, End: 5, Kind: "PERSON", Action: ActionMask, Source: "layer2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ir.Hits) != 1 || ir.Hits[0].Kind != "PERSON" {
		t.Fatalf("外部区间应生效: %+v", ir)
	}
}

// --- 引擎行为 ---

func TestEngineMaskDeterministicAndRestore(t *testing.T) {
	engine, vault := newTestEngine(t, PolicySpec{})
	tbl := NewRequestTable()
	input := "a 10.0.1.24 b 10.0.1.24 c 10.0.1.25"
	res, err := engine.RedactText(input, tbl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 3 {
		t.Fatalf("Hits = %d, want 3", len(res.Hits))
	}
	if res.Hits[0].Placeholder != res.Hits[1].Placeholder {
		t.Fatalf("相同值应得到相同占位符: %+v", res.Hits)
	}
	if res.Hits[0].Placeholder == res.Hits[2].Placeholder {
		t.Fatalf("不同值不应得到相同占位符")
	}
	if tbl.Count() != 2 {
		t.Fatalf("RequestTable Count = %d, want 2", tbl.Count())
	}
	for _, hit := range res.Hits {
		if raw, ok := tbl.Lookup(hit.Placeholder); !ok {
			t.Fatalf("RequestTable 无法还原 %s", hit.Placeholder)
		} else if raw != input[hit.Start:hit.End] {
			t.Fatalf("还原值不符: %q vs %q", raw, input[hit.Start:hit.End])
		}
		if raw, ok := vault.Lookup(hit.Placeholder); !ok || raw != input[hit.Start:hit.End] {
			t.Fatalf("Vault 无法还原 %s: %q %v", hit.Placeholder, raw, ok)
		}
		if _, hash8, ok := ParsePlaceholder(hit.Placeholder); !ok || len(hash8) != 8 {
			t.Fatalf("占位符格式非法: %s", hit.Placeholder)
		}
		if hit.Preview == "" || strings.Contains(hit.Preview, "10.0.1.24") {
			t.Fatalf("Preview 泄露原值: %q", hit.Preview)
		}
	}
	// 再次扫描已脱敏文本：不重复替换、不重复计数。
	tbl2 := NewRequestTable()
	res2, err := engine.RedactText(res.Text, tbl2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Hits) != 0 || res2.Text != res.Text || tbl2.Count() != 0 {
		t.Fatalf("幂等性失败: hits=%+v text=%q", res2.Hits, res2.Text)
	}

	// 已有 __AIGW_*__ 不应被自定义词规则再次匹配。
	wordEngine, _ := newTestEngine(t, PolicySpec{
		CustomWords: []CustomWordSpec{{Value: "IP", IgnoreCase: true}},
	})
	ph := res.Hits[0].Placeholder
	wr, err := wordEngine.RedactText("x "+ph+" y", NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(wr.Hits) != 0 || wr.Text != "x "+ph+" y" {
		t.Fatalf("已有占位符被重复处理: %+v", wr)
	}
}

func TestEngineActions(t *testing.T) {
	// redact：不可逆掩码、不写表
	t.Run("redact", func(t *testing.T) {
		engine, vault := newTestEngine(t, PolicySpec{Categories: map[string]Action{CategoryIP: ActionRedact}})
		tbl := NewRequestTable()
		res, err := engine.RedactText("host=10.1.2.3", tbl, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Text != "host=__AIGW_REDACTED_IP__" {
			t.Fatalf("redact 输出 = %q", res.Text)
		}
		if tbl.Count() != 0 || vault.Len() != 0 {
			t.Fatalf("redact 不应写入还原表: table=%d vault=%d", tbl.Count(), vault.Len())
		}
	})
	// warn：保持原文，零拷贝，仅计数
	t.Run("warn", func(t *testing.T) {
		engine, vault := newTestEngine(t, PolicySpec{Categories: map[string]Action{CategoryIP: ActionWarn}})
		tbl := NewRequestTable()
		input := "host=10.1.2.3"
		res, err := engine.RedactText(input, tbl, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Text != input || len(res.Hits) != 1 || res.Hits[0].Action != ActionWarn {
			t.Fatalf("warn 结果异常: %+v", res)
		}
		if unsafe.StringData(res.Text) != unsafe.StringData(input) {
			t.Fatalf("warn 零命中修改路径应复用原字符串底层数据")
		}
		if tbl.Count() != 0 || vault.Len() != 0 {
			t.Fatalf("warn 不应写入还原表")
		}
	})
	// warn + mask 混合
	t.Run("warn+mask", func(t *testing.T) {
		engine, _ := newTestEngine(t, PolicySpec{Categories: map[string]Action{
			CategoryIP:     ActionWarn,
			CategoryAPIKey: ActionMask,
		}})
		input := "ip=10.1.2.3 key=sk-proj-xxxx1234"
		res, err := engine.RedactText(input, NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 2 {
			t.Fatalf("Hits = %d, want 2: %+v", len(res.Hits), res.Hits)
		}
		if !strings.Contains(res.Text, "10.1.2.3") {
			t.Fatalf("warn 项应保留原文: %q", res.Text)
		}
		if strings.Contains(res.Text, "sk-proj-xxxx1234") {
			t.Fatalf("mask 项应替换: %q", res.Text)
		}
	})
	// block：返回 BlockedError，错误不含原文，不写还原表
	t.Run("block", func(t *testing.T) {
		engine, vault := newTestEngine(t, PolicySpec{Categories: map[string]Action{CategoryAPIKey: ActionBlock}})
		tbl := NewRequestTable()
		secret := "sk-proj-verySecretValue1234"
		input := "key=" + secret
		res, err := engine.RedactText(input, tbl, nil)
		if err == nil {
			t.Fatal("预期返回 BlockedError")
		}
		var be *BlockedError
		if !errors.As(err, &be) {
			t.Fatalf("错误类型不是 BlockedError: %T %v", err, err)
		}
		if !res.Blocked || res.BlockedReason != KindAPIKey {
			t.Fatalf("结果阻断标记异常: %+v", res)
		}
		if be.Kind != KindAPIKey || be.Preview == "" {
			t.Fatalf("BlockedError 缺字段: %+v", be)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "verySecret") {
			t.Fatalf("错误信息泄露原文: %v", err)
		}
		if strings.Contains(res.Text, secret) {
			t.Fatalf("阻断结果仍含原文: %q", res.Text)
		}
		if !strings.Contains(res.Text, "__AIGW_REDACTED_API_KEY__") {
			t.Fatalf("阻断项应替换为不可逆掩码: %q", res.Text)
		}
		if tbl.Count() != 0 || vault.Len() != 0 {
			t.Fatalf("阻断请求不应写入还原表")
		}
	})
	// off：关闭类别
	t.Run("off", func(t *testing.T) {
		engine, _ := newTestEngine(t, PolicySpec{Categories: map[string]Action{CategoryIP: ActionOff}})
		res, err := engine.RedactText("10.1.2.3", NewRequestTable(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 0 || res.Text != "10.1.2.3" {
			t.Fatalf("off 类别不应命中: %+v", res)
		}
	})
}

func TestEngineExtraSpansAndOverlap(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{})
	input := "hello alice, mail alice@corp.com"
	tbl := NewRequestTable()
	res, err := engine.RedactText(input, tbl, []Span{
		{Start: 6, End: 11, Kind: "person", Action: ActionMask, Source: "ner", Priority: 10},
		// alice@corp.com 处于 18..33，与 Layer2 重叠的低优先级区间应让位于更早更长的邮箱检测。
		{Start: 24, End: 28, Kind: "ENTITY", Action: ActionMask, Source: "ner"},
		// 越界/空区间被忽略
		{Start: -5, End: 0, Kind: "ENTITY", Action: ActionMask},
		{Start: 100, End: 200, Kind: "ENTITY", Action: ActionMask},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("Hits = %d, want 2: %+v\noutput=%q", len(res.Hits), res.Hits, res.Text)
	}
	if res.Hits[0].Kind != "PERSON" || res.Hits[1].Kind != KindEmail {
		t.Fatalf("命中类别/顺序异常: %+v", res.Hits)
	}
	if raw, ok := tbl.Lookup(res.Hits[0].Placeholder); !ok || raw != "alice" {
		t.Fatalf("外部区间还原失败: %q %v", raw, ok)
	}
	if !strings.Contains(res.Text, "__AIGW_PERSON_") || !strings.Contains(res.Text, KindEmail) {
		t.Fatalf("输出占位符异常: %q", res.Text)
	}

	// 非法外部动作返回错误
	if _, err := engine.RedactText("abc", NewRequestTable(), []Span{
		{Start: 0, End: 3, Kind: "X", Action: "bad"},
	}); err == nil {
		t.Fatal("非法外部动作应返回错误")
	}

	// 同一值在不同 KIND 下占位符不同
	res1, err := engine.RedactText("alice@corp.com", NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := engine.RedactText("alice@corp.com", NewRequestTable(), []Span{
		{Start: 0, End: 15, Kind: "CUSTOM_EMAIL", Action: ActionMask, Priority: 100, Source: "layer2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Hits[0].Placeholder == res2.Hits[0].Placeholder {
		t.Fatalf("不同 KIND 不应产生相同占位符")
	}
}

func TestEngineZeroCopyAndNilInputs(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{})
	input := "func main() { println(\"hello\") }"
	res, err := engine.RedactText(input, NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 || res.Text != input {
		t.Fatalf("无命中结果异常: %+v", res)
	}
	if unsafe.StringData(res.Text) != unsafe.StringData(input) {
		t.Fatalf("零命中应复用原字符串（零拷贝）")
	}

	// nil table 与 nil vault（使用默认 Vault）均可用
	p, err := CompilePolicy(PolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	e2 := NewEngine(p, nil)
	res2, err := e2.RedactText("10.2.3.4", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Hits) != 1 || !hasPlaceholderPrefix(res2.Text, KindIP) {
		t.Fatalf("nil table/vault 处理失败: %+v", res2)
	}

	// CompiledPolicy 便捷入口
	res3, err := p.RedactText("10.2.3.5", NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Hits) != 1 {
		t.Fatalf("便捷入口失败: %+v", res3)
	}

	// nil policy / nil engine 应返回错误而非 panic
	var nilEngine *Engine
	if _, err := nilEngine.RedactText("x", nil, nil); err == nil {
		t.Fatal("nil engine 应返回错误")
	}
	var nilPolicy *CompiledPolicy
	if _, err := nilPolicy.RedactText("x", nil, nil); err == nil {
		t.Fatal("nil policy 应返回错误")
	}
	if _, err := NewEngine(nil, nil).RedactText("x", nil, nil); err == nil {
		t.Fatal("nil policy engine 应返回错误")
	}
}

func TestEngineBlockedWithMaskDoesNotCommitTable(t *testing.T) {
	engine, vault := newTestEngine(t, PolicySpec{Categories: map[string]Action{
		CategoryAPIKey: ActionBlock,
		CategoryIP:     ActionMask,
	}})
	tbl := NewRequestTable()
	res, err := engine.RedactText("ip 10.9.9.9 key sk-proj-abcdefgh12345678", tbl, nil)
	if err == nil {
		t.Fatal("预期阻断")
	}
	if !res.Blocked || len(res.Hits) != 2 {
		t.Fatalf("结果异常: %+v", res)
	}
	if tbl.Count() != 0 || vault.Len() != 0 {
		t.Fatalf("阻断后不应提交任何还原记录: table=%d vault=%d", tbl.Count(), vault.Len())
	}
}

// --- 并发 ---

func TestEngineConcurrent(t *testing.T) {
	engine, vault := newTestEngine(t, PolicySpec{
		CustomRules: []CustomRuleSpec{{Name: "INTERNAL_TOKEN", Prefix: "corp_tk_", Action: ActionMask}},
	})
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				input := fmt.Sprintf("ip=10.%d.%d.1 key=sk-proj-xxxx1234 token=corp_tk_abc%d", id, i%250+1, i)
				tbl := NewRequestTable()
				res, err := engine.RedactText(input, tbl, nil)
				if err != nil {
					t.Errorf("并发 RedactText 失败: %v", err)
					return
				}
				if len(res.Hits) != 3 {
					t.Errorf("并发命中数异常: %d %+v", len(res.Hits), res.Hits)
					return
				}
				for _, hit := range res.Hits {
					if hit.Action == ActionMask {
						if _, ok := tbl.Lookup(hit.Placeholder); !ok {
							t.Errorf("表无法还原")
							return
						}
						if _, ok := vault.Lookup(hit.Placeholder); !ok {
							t.Errorf("vault 无法还原")
							return
						}
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

// --- 100KB 文本与基准 ---

func buildLargeCleanText(target int) string {
	const line = "func handleRequest(ctx context.Context, req *Request) error { return process(ctx, req.Payload) }\n"
	var b strings.Builder
	b.Grow(target + len(line))
	for b.Len() < target {
		b.WriteString(line)
	}
	return b.String()
}

func buildLargeSensitiveText(target int) string {
	const line = "host=10.0.1.24 mail=alice@corp.com key=sk-proj-xxxx1234 password=hunter2\n"
	var b strings.Builder
	b.Grow(target + len(line))
	for b.Len() < target {
		b.WriteString(line)
	}
	return b.String()
}

func TestLargeInputRedaction(t *testing.T) {
	engine, _ := newTestEngine(t, PolicySpec{})
	clean := buildLargeCleanText(100 * 1024)
	if len(clean) < 100*1024 {
		t.Fatalf("测试文本长度不足")
	}
	res, err := engine.RedactText(clean, NewRequestTable(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 || res.Text != clean {
		t.Fatalf("100KB 干净文本不应命中: hits=%d", len(res.Hits))
	}

	sensitive := buildLargeSensitiveText(100 * 1024)
	tbl := NewRequestTable()
	res2, err := engine.RedactText(sensitive, tbl, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 每行 4 处命中
	lines := strings.Count(sensitive, "\n")
	if len(res2.Hits) != lines*4 {
		t.Fatalf("命中数 = %d, want %d", len(res2.Hits), lines*4)
	}
	if tbl.Count() != 4 {
		t.Fatalf("去重后 RequestTable 条目 = %d, want 4", tbl.Count())
	}
	if strings.Contains(res2.Text, "10.0.1.24") || strings.Contains(res2.Text, "sk-proj-xxxx1234") || strings.Contains(res2.Text, "hunter2") {
		t.Fatalf("脱敏后仍残留明文")
	}
}

func BenchmarkRedactText100KBNoHits(b *testing.B) {
	p, err := CompilePolicy(PolicySpec{})
	if err != nil {
		b.Fatal(err)
	}
	v, err := NewVaultWithSecret([]byte("bench"), 1000, time.Minute)
	if err != nil {
		b.Fatal(err)
	}
	engine := NewEngine(p, v)
	text := buildLargeCleanText(100 * 1024)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := engine.RedactText(text, nil, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedactText100KBWithHits(b *testing.B) {
	p, err := CompilePolicy(PolicySpec{})
	if err != nil {
		b.Fatal(err)
	}
	v, err := NewVaultWithSecret([]byte("bench"), 1000, time.Minute)
	if err != nil {
		b.Fatal(err)
	}
	engine := NewEngine(p, v)
	text := buildLargeSensitiveText(100 * 1024)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := engine.RedactText(text, NewRequestTable(), nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedactText100KBWithCustomRules(b *testing.B) {
	p, err := CompilePolicy(PolicySpec{
		CustomWords: []CustomWordSpec{
			{Value: "Nightjar", IgnoreCase: true, WholeWord: true, Action: ActionMask},
			{Value: "ProjectFalcon", Action: ActionMask},
		},
		CustomRules: []CustomRuleSpec{
			{Name: "INTERNAL_TOKEN", Prefix: "corp_tk_", Action: ActionMask},
		},
		NeverMask: []NeverMaskSpec{{Value: "10.0.0.1"}},
	})
	if err != nil {
		b.Fatal(err)
	}
	v, err := NewVaultWithSecret([]byte("bench"), 1000, time.Minute)
	if err != nil {
		b.Fatal(err)
	}
	engine := NewEngine(p, v)
	text := buildLargeCleanText(100 * 1024)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := engine.RedactText(text, nil, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVaultLookup(b *testing.B) {
	v, err := NewVaultWithSecret([]byte("bench"), 10000, time.Minute)
	if err != nil {
		b.Fatal(err)
	}
	ph, hash8 := v.Placeholder("IP", "10.0.1.24")
	v.Put(hash8, "IP", "10.0.1.24")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := v.Lookup(ph); !ok {
			b.Fatal("lookup miss")
		}
	}
}
