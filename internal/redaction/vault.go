package redaction

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 占位符与不可逆掩码格式常量。
const (
	// PlaceholderPrefix 是可逆占位符前缀：__AIGW_<KIND>_<HASH8>__。
	PlaceholderPrefix = "__AIGW_"
	// PlaceholderSuffix 是占位符与掩码共用的后缀。
	PlaceholderSuffix = "__"
	// RedactedPrefix 是不可逆掩码前缀：__AIGW_REDACTED_<KIND>__。
	RedactedPrefix = "__AIGW_REDACTED_"
	// PlaceholderHashLen 是 HASH8 固定长度（4 字节 hex）。
	PlaceholderHashLen = 8
	// PlaceholderMaxLen 是宽容解析允许的最大 token 长度（含边界多余空格）。
	PlaceholderMaxLen = 128
)

// 兜底还原表默认参数，与 API_SPEC 保持一致。
const (
	DefaultVaultMaxEntries = 10000
	DefaultVaultTTL        = 30 * time.Minute
)

// FormatPlaceholder 按规范拼接可逆占位符 __AIGW_<KIND>_<HASH8>__。
func FormatPlaceholder(kind, hash8 string) string {
	k := normalizeKind(kind)
	return PlaceholderPrefix + k + "_" + strings.ToLower(strings.TrimSpace(hash8)) + PlaceholderSuffix
}

// FormatRedactedMask 按规范拼接不可逆掩码 __AIGW_REDACTED_<KIND>__。
func FormatRedactedMask(kind string) string {
	return RedactedPrefix + normalizeKind(kind) + PlaceholderSuffix
}

// isHash8 判断是否恰为 8 位小写十六进制。
func isHash8(s string) bool {
	if len(s) != PlaceholderHashLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

// ParsePlaceholder 严格解析可逆占位符 __AIGW_<KIND>_<HASH8>__。
// KIND 必须为大写字母/数字/下划线，HASH8 必须为 8 位小写十六进制。
// 不可逆掩码 __AIGW_REDACTED_<KIND>__ 不会被本函数识别。
func ParsePlaceholder(token string) (kind, hash8 string, ok bool) {
	if len(token) < len(PlaceholderPrefix)+len(PlaceholderSuffix)+3 || len(token) > PlaceholderMaxLen {
		return "", "", false
	}
	if !strings.HasPrefix(token, PlaceholderPrefix) || !strings.HasSuffix(token, PlaceholderSuffix) {
		return "", "", false
	}
	inner := token[len(PlaceholderPrefix) : len(token)-len(PlaceholderSuffix)]
	idx := strings.LastIndexByte(inner, '_')
	if idx <= 0 || idx >= len(inner)-1 {
		return "", "", false
	}
	kind = inner[:idx]
	hash8 = inner[idx+1:]
	if !isValidKind(kind) || !isHash8(hash8) {
		return "", "", false
	}
	return kind, hash8, true
}

// ParsePlaceholderLenient 宽容解析可逆占位符：
// 允许整体大小写走样、首尾空白以及 KIND/HASH 边界处的多余空格
// （例如 __aigw_ip_a3f9c1e2__、__AIGW_IP_ a3f9c1e2 __）。
// 解析成功后返回大写的 KIND 与小写的 HASH8；是否还原仍由调用方按哈希精确命中表项决定。
func ParsePlaceholderLenient(token string) (kind, hash8 string, ok bool) {
	token = strings.TrimSpace(token)
	if len(token) < len(PlaceholderPrefix)+len(PlaceholderSuffix)+3 || len(token) > PlaceholderMaxLen {
		return "", "", false
	}
	if !strings.EqualFold(token[:len(PlaceholderPrefix)], PlaceholderPrefix) {
		return "", "", false
	}
	if !strings.HasSuffix(token, PlaceholderSuffix) {
		return "", "", false
	}
	inner := token[len(PlaceholderPrefix) : len(token)-len(PlaceholderSuffix)]
	idx := strings.LastIndexByte(inner, '_')
	if idx <= 0 || idx >= len(inner)-1 {
		return "", "", false
	}
	kind = strings.ToUpper(strings.TrimSpace(inner[:idx]))
	hash8 = strings.ToLower(strings.TrimSpace(inner[idx+1:]))
	if !isValidKind(kind) || !isHash8(hash8) {
		return "", "", false
	}
	return kind, hash8, true
}

// ParseRedactedMask 严格解析不可逆掩码 __AIGW_REDACTED_<KIND>__。
func ParseRedactedMask(token string) (kind string, ok bool) {
	if len(token) < len(RedactedPrefix)+len(PlaceholderSuffix)+1 || len(token) > PlaceholderMaxLen {
		return "", false
	}
	if !strings.HasPrefix(token, RedactedPrefix) || !strings.HasSuffix(token, PlaceholderSuffix) {
		return "", false
	}
	kind = token[len(RedactedPrefix) : len(token)-len(PlaceholderSuffix)]
	if !isValidKind(kind) {
		return "", false
	}
	return kind, true
}

// ParseRedactedMaskLenient 宽容解析不可逆掩码（忽略大小写与首尾空白）。
func ParseRedactedMaskLenient(token string) (kind string, ok bool) {
	token = strings.TrimSpace(token)
	if len(token) < len(RedactedPrefix)+len(PlaceholderSuffix)+1 || len(token) > PlaceholderMaxLen {
		return "", false
	}
	if !strings.EqualFold(token[:len(RedactedPrefix)], RedactedPrefix) || !strings.HasSuffix(token, PlaceholderSuffix) {
		return "", false
	}
	kind = strings.ToUpper(strings.TrimSpace(token[len(RedactedPrefix) : len(token)-len(PlaceholderSuffix)]))
	if !isValidKind(kind) {
		return "", false
	}
	return kind, true
}

// IsRedactedMask 判断 token 是否是严格格式的不可逆掩码，供残余扫描使用。
func IsRedactedMask(token string) bool {
	_, ok := ParseRedactedMask(token)
	return ok
}

// VaultOptions 是 Vault 的构造参数；零值字段使用默认值。
type VaultOptions struct {
	// MaxEntries 是 LRU 条目上限，<=0 时使用 DefaultVaultMaxEntries。
	MaxEntries int
	// TTL 是条目存活时间，<=0 时使用 DefaultVaultTTL。
	TTL time.Duration
	// Secret 为 32 字节进程密钥；为空时由 crypto/rand 生成。
	// 非 32 字节时会经 SHA-256 派生，仅用于测试或外部注入场景。
	Secret []byte
	// Now 为时间源，默认 time.Now（测试 TTL 时可注入假时钟）。
	Now func() time.Time
}

type vaultEntry struct {
	hash8     string
	kind      string
	raw       string
	expiresAt time.Time
	elem      *list.Element
}

// Vault 是进程内短期 LRU 兜底还原表。
//
// 它持有 32 字节进程随机密钥（仅驻留内存），用于计算确定性 HASH8：
//
//	HASH8 = hex(HMAC-SHA256(processSecret, KIND + "\x00" + raw)[:4])
//
// Vault 只接受可逆占位符对应的哈希键；不提供任何导出全量明文的 API。
type Vault struct {
	secret     [32]byte
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu      sync.RWMutex
	entries map[string]*vaultEntry
	order   *list.List // 队首最近使用，队尾最久未使用
}

// NewVault 创建一个使用随机进程密钥的兜底还原表。
func NewVault(maxEntries int, ttl time.Duration) (*Vault, error) {
	return NewVaultWithOptions(VaultOptions{MaxEntries: maxEntries, TTL: ttl})
}

// NewVaultWithSecret 使用指定密钥创建兜底还原表，便于测试确定性哈希。
func NewVaultWithSecret(secret []byte, maxEntries int, ttl time.Duration) (*Vault, error) {
	return NewVaultWithOptions(VaultOptions{Secret: secret, MaxEntries: maxEntries, TTL: ttl})
}

// NewVaultWithOptions 按选项创建兜底还原表。
func NewVaultWithOptions(opts VaultOptions) (*Vault, error) {
	var secret [32]byte
	switch {
	case len(opts.Secret) == 0:
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, fmt.Errorf("redaction: 生成进程随机密钥失败: %w", err)
		}
	case len(opts.Secret) == len(secret):
		copy(secret[:], opts.Secret)
	default:
		secret = sha256.Sum256(opts.Secret)
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultVaultMaxEntries
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultVaultTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Vault{
		secret:     secret,
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		entries:    make(map[string]*vaultEntry),
		order:      list.New(),
	}, nil
}

var (
	defaultVaultOnce sync.Once
	defaultVaultVal  *Vault
)

// DefaultVault 返回进程级默认兜底还原表（同步只初始化一次）。
// 生产路径建议通过 NewVault 按配置的 vaultMaxEntries / vaultTTLSeconds 创建并注入 Engine；
// DefaultVault 供未显式注入 Vault 的场景与兼容入口使用。
func DefaultVault() *Vault {
	defaultVaultOnce.Do(func() {
		v, err := NewVault(DefaultVaultMaxEntries, DefaultVaultTTL)
		if err != nil {
			panic("redaction: 初始化默认兜底还原表失败: " + err.Error())
		}
		defaultVaultVal = v
	})
	return defaultVaultVal
}

// Hash 计算敏感值在指定 KIND 下的 8 位小写十六进制短哈希。
func (v *Vault) Hash(kind, value string) string {
	if v == nil {
		return ""
	}
	k := normalizeKind(kind)
	mac := hmac.New(sha256.New, v.secret[:])
	mac.Write([]byte(k))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:4])
}

// Placeholder 返回 (可逆占位符, HASH8)。
func (v *Vault) Placeholder(kind, value string) (placeholder, hash8 string) {
	k := normalizeKind(kind)
	h := v.Hash(k, value)
	return FormatPlaceholder(k, h), h
}

// Put 写入或刷新一条兜底记录；hash8 为空时由 kind/raw 重新计算。
// 超过 maxEntries 时淘汰最久未使用的条目；同一条目重复写入会刷新 TTL 并移到队首。
func (v *Vault) Put(hash8, kind, raw string) {
	if v == nil {
		return
	}
	kind = normalizeKind(kind)
	hash8 = strings.ToLower(strings.TrimSpace(hash8))
	if hash8 == "" {
		hash8 = v.Hash(kind, raw)
	}
	now := v.now()
	expires := now.Add(v.ttl)

	v.mu.Lock()
	defer v.mu.Unlock()

	if ent, ok := v.entries[hash8]; ok {
		ent.kind = kind
		ent.raw = raw
		ent.expiresAt = expires
		if ent.elem != nil {
			v.order.MoveToFront(ent.elem)
		}
		return
	}

	ent := &vaultEntry{hash8: hash8, kind: kind, raw: raw, expiresAt: expires}
	ent.elem = v.order.PushFront(ent)
	v.entries[hash8] = ent

	// 从队尾做有限次惰性过期清理，避免每次 Put 全表扫描。
	for i := 0; i < 4 && v.order.Len() > 0; i++ {
		back := v.order.Back()
		be := back.Value.(*vaultEntry)
		if !now.Before(be.expiresAt) {
			v.order.Remove(back)
			delete(v.entries, be.hash8)
			continue
		}
		break
	}
	for v.order.Len() > v.maxEntries {
		back := v.order.Back()
		be := back.Value.(*vaultEntry)
		v.order.Remove(back)
		delete(v.entries, be.hash8)
	}
}

// LookupByHash 按 HASH8 精确查找原值并刷新 LRU 位置；过期条目视为未命中并移除。
func (v *Vault) LookupByHash(hash8 string) (raw string, ok bool) {
	raw, _, ok = v.lookupByHashKind(hash8, "")
	return raw, ok
}

// lookupByHashKind 按哈希查找；expectKind 非空时额外校验存储的 KIND 一致。
func (v *Vault) lookupByHashKind(hash8, expectKind string) (raw, kind string, ok bool) {
	if v == nil {
		return "", "", false
	}
	hash8 = strings.ToLower(strings.TrimSpace(hash8))
	v.mu.Lock()
	defer v.mu.Unlock()

	ent, exists := v.entries[hash8]
	if !exists {
		return "", "", false
	}
	if !v.now().Before(ent.expiresAt) {
		if ent.elem != nil {
			v.order.Remove(ent.elem)
		}
		delete(v.entries, hash8)
		return "", "", false
	}
	if expectKind != "" && ent.kind != expectKind {
		return "", "", false
	}
	if ent.elem != nil {
		v.order.MoveToFront(ent.elem)
	}
	return ent.raw, ent.kind, true
}

// Lookup 按占位符查找：先严格解析，失败后尝试宽容解析（大小写/边界空格），
// 最终仍要求 HASH8 与 KIND 精确命中表项。
func (v *Vault) Lookup(placeholder string) (raw string, ok bool) {
	if v == nil {
		return "", false
	}
	kind, hash8, parsed := ParsePlaceholder(placeholder)
	if !parsed {
		kind, hash8, parsed = ParsePlaceholderLenient(placeholder)
	}
	if !parsed {
		return "", false
	}
	raw, _, ok = v.lookupByHashKind(hash8, kind)
	return raw, ok
}

// Clear 清空兜底表并返回清空前的未过期条目数。
func (v *Vault) Clear() int {
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneExpiredLocked(v.now())
	n := len(v.entries)
	v.entries = make(map[string]*vaultEntry)
	v.order = list.New()
	return n
}

// Len 返回当前未过期的条目数（会顺带清理过期条目）。
func (v *Vault) Len() int {
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneExpiredLocked(v.now())
	return len(v.entries)
}

// pruneExpiredLocked 清理所有已过期条目（调用方需持有写锁）。
func (v *Vault) pruneExpiredLocked(now time.Time) {
	for e := v.order.Back(); e != nil; {
		prev := e.Prev()
		ent := e.Value.(*vaultEntry)
		if !now.Before(ent.expiresAt) {
			v.order.Remove(e)
			delete(v.entries, ent.hash8)
		}
		e = prev
	}
}

// FallbackVault 是设计文档中对进程级兜底还原表的称呼，等同于 Vault。
type FallbackVault = Vault

// RequestRestoreTable 是设计文档中对单次请求级还原表的称呼，等同于 RequestTable。
type RequestRestoreTable = RequestTable

// RequestTable 是单次请求级还原表，随请求结束释放。
// 可附加一个兜底 Vault：查找时先查请求级表项，未命中再回退查 Vault。
// 方法均为并发安全；nil 指针安全（Lookup 返回未命中，Record 为空操作）。
type RequestTable struct {
	mu            sync.RWMutex
	byPlaceholder map[string]requestEntry
	byHash        map[string]requestEntry
	fallback      *Vault
}

type requestEntry struct {
	placeholder string
	hash8       string
	kind        string
	raw         string
}

// NewRequestTable 创建单次请求级还原表。
// 可选传入 vault 作为未命中时的兜底还原表。
func NewRequestTable(fallbackVault ...*Vault) *RequestTable {
	t := &RequestTable{
		byPlaceholder: make(map[string]requestEntry),
		byHash:        make(map[string]requestEntry),
	}
	if len(fallbackVault) > 0 {
		t.fallback = fallbackVault[0]
	}
	return t
}

// SetFallbackVault 设置请求级表未命中时的兜底 Vault（Engine 会自动绑定自身 Vault）。
func (t *RequestTable) SetFallbackVault(v *Vault) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.fallback = v
	t.mu.Unlock()
}

// Record 记录一条占位符 -> 原值映射。
// 若 placeholder / hash8 / kind 有缺失，会尽量从彼此或占位符本身推导补齐。
func (t *RequestTable) Record(placeholder, hash8, kind, raw string) {
	if t == nil {
		return
	}
	if kind == "" || hash8 == "" {
		if k, h, ok := ParsePlaceholder(placeholder); ok {
			if kind == "" {
				kind = k
			}
			if hash8 == "" {
				hash8 = h
			}
		}
	}
	kind = normalizeKind(kind)
	if placeholder == "" && hash8 != "" {
		placeholder = FormatPlaceholder(kind, hash8)
	}
	if placeholder == "" || hash8 == "" {
		return
	}
	ent := requestEntry{placeholder: placeholder, hash8: hash8, kind: kind, raw: raw}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byPlaceholder == nil {
		t.byPlaceholder = make(map[string]requestEntry)
	}
	if t.byHash == nil {
		t.byHash = make(map[string]requestEntry)
	}
	t.byPlaceholder[placeholder] = ent
	t.byHash[hash8] = ent
}

// Lookup 按占位符查找原值：先精确匹配请求级表，再宽容解析后按哈希精确查找，
// 仍未命中时回退查兜底 Vault。
func (t *RequestTable) Lookup(placeholder string) (raw string, ok bool) {
	if t == nil {
		return "", false
	}
	t.mu.RLock()
	ent, exists := t.byPlaceholder[placeholder]
	t.mu.RUnlock()
	if exists {
		return ent.raw, true
	}
	kind, hash8, parsed := ParsePlaceholder(placeholder)
	if !parsed {
		kind, hash8, parsed = ParsePlaceholderLenient(placeholder)
	}
	if !parsed {
		return "", false
	}
	return t.lookupByHashKind(hash8, kind)
}

// LookupByHash 按 HASH8 精确查找原值；未命中时回退查兜底 Vault。
func (t *RequestTable) LookupByHash(hash8 string) (raw string, ok bool) {
	if t == nil {
		return "", false
	}
	return t.lookupByHashKind(hash8, "")
}

func (t *RequestTable) lookupByHashKind(hash8, expectKind string) (raw string, ok bool) {
	t.mu.RLock()
	ent, exists := t.byHash[hash8]
	fallback := t.fallback
	t.mu.RUnlock()
	if exists {
		if expectKind != "" && ent.kind != expectKind {
			return "", false
		}
		return ent.raw, true
	}
	if fallback != nil {
		raw, _, found := fallback.lookupByHashKind(hash8, expectKind)
		return raw, found
	}
	return "", false
}

// LookupRestore 按「先查 RequestTable，再回退查 Vault」的顺序还原占位符。
// 供响应还原器（非流式/流式）直接复用。
func LookupRestore(placeholder string, table *RequestTable, vault *Vault) (raw string, ok bool) {
	if raw, ok := table.Lookup(placeholder); ok {
		return raw, true
	}
	if vault != nil {
		return vault.Lookup(placeholder)
	}
	return "", false
}

// Count 返回表中的条目数。
func (t *RequestTable) Count() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.byPlaceholder)
}

// Clear 清空请求级还原表并返回清空前的条目数。
func (t *RequestTable) Clear() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(t.byPlaceholder)
	t.byPlaceholder = make(map[string]requestEntry)
	t.byHash = make(map[string]requestEntry)
	return n
}
