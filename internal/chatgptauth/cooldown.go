package chatgptauth

import (
	"errors"
	"strconv"
	"time"
)

// ErrAccountCooldown 表示账户处于共享冷却中，不再准入新的请求。
var ErrAccountCooldown = errors.New("ChatGPT OAuth 账户冷却中")

// CooldownClass 描述 ChatGPT OAuth 账户的共享冷却原因。
type CooldownClass string

const (
	CooldownUsageLimit CooldownClass = "usage_limit"
	CooldownQuota      CooldownClass = "quota"
	CooldownAuth       CooldownClass = "auth"
	CooldownRateLimit  CooldownClass = "rate_limit"
	CooldownRefresh    CooldownClass = "refresh"
)

const (
	// EventCooldown 是账户进入非普通限流冷却的事件；同一异常冷却期间只产生一次。
	EventCooldown = "account_cooldown"
	// EventCooldownCleared 是手动解除冷却的事件；到期结束不产生事件。
	EventCooldownCleared = "account_cooldown_cleared"

	DefaultCooldown   = 60 * time.Second
	AuthCooldown      = 300 * time.Second
	QuotaCooldown     = 60 * time.Second
	RateLimitCooldown = 30 * time.Second
	RefreshCooldown   = 30 * time.Second
	// MaxCooldown 是单次共享冷却的上限，防止异常的上游时间把账户锁死。
	MaxCooldown = 30 * 24 * time.Hour
)

// SetSharedCooldown 为兼容旧调用方保留。账户冷却现已按 ADR 0004 常开，不能关闭。
func (m *Manager) SetSharedCooldown(enabled bool) {
	// ADR 0004：旧配置字段仅兼容解析，账户共享冷却始终开启。
}

// SharedCooldownEnabled 报告共享冷却是否开启；按 ADR 0004 恒为 true。
func (m *Manager) SharedCooldownEnabled() bool { return true }

// ReportUsageLimit 保留兼容入口，将额度耗尽结果作为 429 usage_limit 冷却上报。
func (m *Manager) ReportUsageLimit(ticket *InvocationTicket, until time.Time) time.Time {
	return m.ReportAccountCooldown(ticket, CooldownUsageLimit, 429, until)
}

// ReportAccountCooldown 根据分类与上游截止时间报告账户共享冷却。截止时间缺失或已过期时
// 使用分类默认时长；除 auth 固定 300 秒外，其余分类的截止时间最长不超过 30 天。
// 冷却只延长不缩短，已被手动解除或凭据替换隔离的迟到结果会被忽略。
func (m *Manager) ReportAccountCooldown(ticket *InvocationTicket, class CooldownClass, status int, until time.Time) time.Time {
	if ticket == nil || ticket.item == nil {
		return time.Time{}
	}
	if class == CooldownRefresh {
		// 临时刷新失败走 ReportRefreshCooldown，不应以普通上游冷却入口重复发出异常事件。
		return time.Time{}
	}
	duration, valid := cooldownDefault(class)
	if !valid {
		return time.Time{}
	}
	now := m.now()
	if class == CooldownAuth {
		until = now.Add(AuthCooldown)
	} else if until.IsZero() || !until.After(now) {
		until = now.Add(duration)
	}
	if class != CooldownAuth {
		if limit := now.Add(MaxCooldown); until.After(limit) {
			until = limit
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	item := ticket.item
	if m.accounts[item.ID] != item || ticket.seq <= item.cooldownFloor {
		return time.Time{}
	}

	active := item.cooldownUntil.After(now)
	wasRateLimit := active && item.cooldownReason == CooldownRateLimit
	updateUntil := !active || until.After(item.cooldownUntil)
	if updateUntil {
		item.cooldownUntil = until
		item.cooldownReason = class
		item.cooldownStatus = status
	} else if wasRateLimit && class != CooldownRateLimit {
		// 普通限流升级为异常冷却时保留较晚截止时间，但记录升级后的原因。
		item.cooldownReason = class
		item.cooldownStatus = status
	}

	abnormal := class == CooldownUsageLimit || class == CooldownQuota || class == CooldownAuth
	if abnormal {
		m.invocationMu.Lock()
		if ticket.seq > item.cooldownAbnormalSeq {
			item.cooldownAbnormalSeq = ticket.seq
		}
		m.invocationMu.Unlock()
	}
	wakeAdmissionWatchersLocked(item, ErrAccountCooldown)

	if abnormal && (!active || wasRateLimit) {
		m.emit(Event{Kind: EventCooldown, AccountIDs: []string{item.ID}, Account: accountLabelLocked(item), Provider: ticket.provider,
			Detail: cooldownEventDetail(class, status, item.cooldownUntil)})
	}
	return item.cooldownUntil
}

func cooldownDefault(class CooldownClass) (time.Duration, bool) {
	switch class {
	case CooldownUsageLimit:
		return DefaultCooldown, true
	case CooldownQuota:
		return QuotaCooldown, true
	case CooldownAuth:
		return AuthCooldown, true
	case CooldownRateLimit:
		return RateLimitCooldown, true
	case CooldownRefresh:
		return RefreshCooldown, true
	default:
		return 0, false
	}
}

func cooldownEventDetail(class CooldownClass, status int, until time.Time) string {
	var detail string
	switch class {
	case CooldownUsageLimit:
		detail = "上游报告用量额度已耗尽"
	case CooldownQuota:
		detail = "上游返回付费或配额拒绝"
	case CooldownAuth:
		detail = "上游拒绝账户鉴权或权限"
	default:
		detail = "上游报告账户异常"
	}
	if status > 0 {
		detail += "（HTTP " + strconv.Itoa(status) + "）"
	}
	return detail + "，账户冷却至 " + until.UTC().Format(time.RFC3339) + "，同账户全部 Provider 暂停准入"
}

// ReportRefreshCooldown 为临时令牌刷新失败添加短暂冷却。调用方须确认刷新错误不是取消或 invalid_grant；
// 刷新失败本身已有独立事件，因此不重复发出 EventCooldown。手动解除冷却后、序号下限前发生的刷新结果不会重新建立冷却。
func (m *Manager) ReportRefreshCooldown(id, provider string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.accounts[id]
	seq := m.invocationSeq.Load()
	if item == nil || seq <= item.cooldownFloor {
		return time.Time{}
	}
	now := m.now()
	until := now.Add(RefreshCooldown)
	active := item.cooldownUntil.After(now)
	if !active || until.After(item.cooldownUntil) {
		item.cooldownUntil = until
		item.cooldownReason = CooldownRefresh
		item.cooldownStatus = 0
	}
	wakeAdmissionWatchersLocked(item, ErrAccountCooldown)
	return item.cooldownUntil
}

// CooldownInfo 返回账户仍未到期的冷却截止时间、原因和 HTTP 状态码。
func (m *Manager) CooldownInfo(id string) (until time.Time, reason CooldownClass, status int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item := m.accounts[id]
	if item == nil {
		return time.Time{}, "", 0
	}
	until = m.cooldownUntilLocked(item)
	if until.IsZero() {
		return time.Time{}, "", 0
	}
	return until, item.cooldownReason, item.cooldownStatus
}

// CooldownUntil 保持兼容，返回账户仍未到期的共享冷却截止时间。
func (m *Manager) CooldownUntil(id string) time.Time {
	until, _, _ := m.CooldownInfo(id)
	return until
}

// cooldownUntilLocked 调用方至少持有 m.mu 读锁。
func (m *Manager) cooldownUntilLocked(item *account) time.Time {
	if !item.cooldownUntil.After(m.now()) {
		return time.Time{}
	}
	return item.cooldownUntil
}

// ClearCooldown 手动解除账户冷却并记录请求序号下限。返回最新视图和是否改变。
func (m *Manager) ClearCooldown(id string) (AccountView, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.accounts[id]
	if item == nil {
		return AccountView{}, false, ErrAccountNotFound
	}
	changed := !m.cooldownUntilLocked(item).IsZero()
	item.cooldownUntil = time.Time{}
	item.cooldownReason = ""
	item.cooldownStatus = 0
	item.cooldownFloor = m.invocationSeq.Load()
	if changed {
		m.emit(Event{Kind: EventCooldownCleared, AccountIDs: []string{item.ID}, Account: accountLabelLocked(item),
			Detail: "已手动解除账户冷却；解除前发出的请求迟到结果不再生效"})
	}
	return m.viewOf(item), changed, nil
}
