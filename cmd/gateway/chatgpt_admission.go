package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-gateway/internal/chatgptauth"
	"ai-gateway/internal/config"
	"ai-gateway/internal/queue"
	"ai-gateway/internal/router"
)

// 第五阶段：账户共享约束、共享冷却与额度感知排序（DESIGN 6.4）。

// applyChatGPTAccountLimits 把账户共享约束同步到队列和账户管理器。调用方不得持有 cfgMu，
// 账户锁不与配置锁嵌套。
func (s *server) applyChatGPTAccountLimits(cfg *config.Config) {
	if cfg == nil {
		return
	}
	limits := cfg.ChatGPTAccountLimits
	if s.qm != nil {
		s.qm.SetGroupLimits(queue.GroupLimits{MaxConcurrent: limits.ConcurrencyLimit(), MaxPerSecond: limits.MaxPerSecond})
	}
	if s.chatgptAuth != nil {
		// ADR 0004：账户共享冷却常开，SetSharedCooldown 为空操作，旧配置字段仅兼容解析。
		s.chatgptAuth.SetSharedCooldown(limits.SharedCooldown)
	}
}

// candidateAccountCooldown 返回候选全部绑定账户中最早的共享冷却截止时间；非 OAuth 或无冷却时为零值。
func (s *server) candidateAccountCooldown(p *config.Provider) time.Time {
	if p == nil || p.AuthType != "chatgptOAuth" || s.chatgptAuth == nil {
		return time.Time{}
	}
	var soonest time.Time
	for _, id := range p.BoundAccountIDs() {
		until := s.chatgptAuth.CooldownUntil(id)
		if !until.IsZero() && (soonest.IsZero() || until.Before(soonest)) {
			soonest = until
		}
	}
	return soonest
}

// candidateAccountBlocked 判断候选是否一定会因账户暂停、重授权或冷却被跳过。
func (s *server) candidateAccountBlocked(p *config.Provider) bool {
	if p == nil || p.AuthType != "chatgptOAuth" || s.chatgptAuth == nil {
		return false
	}
	return s.chatgptAuth.SelectAccount(p.BoundAccountIDs(), nil).AccountID == ""
}

// usageLimitError 是 usage_limit_reached 错误对象（扁平 error 与 response.error 嵌套形态共用）。
type usageLimitError struct {
	Type            string          `json:"type"`
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds json.RawMessage `json:"resets_in_seconds"`
}

// usageLimitResetAt 解析 ChatGPT 的额度耗尽错误正文：HTTP 429 且 error.type 为
// usage_limit_reached 时返回 ok，并给出 resets_at、resets_in_seconds、Retry-After 中最晚的截止时间；
// 三者都没有时返回零值，由账户管理器使用默认冷却。兼容流式 response.failed 的
// response.error 嵌套形态。其他错误一律不识别。
func usageLimitResetAt(status int, body string, retryAfter time.Duration, now time.Time) (time.Time, bool) {
	if status != http.StatusTooManyRequests || body == "" {
		return time.Time{}, false
	}
	var payload struct {
		Error    *usageLimitError `json:"error"`
		Response *struct {
			Error *usageLimitError `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return time.Time{}, false
	}
	errObj := payload.Error
	if errObj == nil && payload.Response != nil {
		errObj = payload.Response.Error
	}
	if errObj == nil || errObj.Type != "usage_limit_reached" {
		return time.Time{}, false
	}
	var until time.Time
	later := func(candidate time.Time) {
		if candidate.After(until) {
			until = candidate
		}
	}
	if seconds, ok := jsonNumber(errObj.ResetsAt); ok && seconds > 0 {
		if seconds > 1e12 {
			seconds /= 1000 // 毫秒时间戳
		}
		// 超远的时间由账户管理器夹到冷却上限；这里只防止整数溢出。
		if seconds < math.MaxInt32*4 {
			later(time.Unix(int64(seconds), 0))
		}
	}
	if seconds, ok := jsonNumber(errObj.ResetsInSeconds); ok && seconds > 0 && seconds < float64(chatgptauth.MaxCooldown/time.Second)*2 {
		later(now.Add(time.Duration(seconds * float64(time.Second))))
	}
	if retryAfter > 0 {
		later(now.Add(retryAfter))
	}
	if !until.After(now) {
		until = time.Time{}
	}
	return until, true
}

// isAccountRelatedFailure 判断上游状态码是否属于账户级失败（触发候选内账户切换与冷却）。
func isAccountRelatedFailure(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired ||
		status == http.StatusForbidden || status == http.StatusTooManyRequests
}

// classifyAccountCooldown 把账户相关失败映射为共享冷却分类、截止时间与稳定 reason 枚举。
// 429 额度耗尽使用上游重置时间；其余按分类默认时长由账户管理器处理，Retry-After 仅在正值时透传。
func classifyAccountCooldown(status int, body string, retryAfter time.Duration, now time.Time) (class chatgptauth.CooldownClass, until time.Time, reason string, ok bool) {
	switch status {
	case http.StatusTooManyRequests:
		if resetAt, matched := usageLimitResetAt(status, body, retryAfter, now); matched {
			return chatgptauth.CooldownUsageLimit, resetAt, "429/usage_limit", true
		}
		if retryAfter > 0 {
			until = now.Add(retryAfter)
		}
		return chatgptauth.CooldownRateLimit, until, "429/account_rate_limit", true
	case http.StatusUnauthorized, http.StatusForbidden:
		// 鉴权拒绝忽略 Retry-After，账户管理器固定冷却 300 秒。
		return chatgptauth.CooldownAuth, time.Time{}, fmt.Sprintf("%d/account_auth", status), true
	case http.StatusPaymentRequired:
		if retryAfter > 0 {
			until = now.Add(retryAfter)
		}
		return chatgptauth.CooldownQuota, until, "402/account_quota", true
	default:
		return "", time.Time{}, "", false
	}
}

// chatGPTReauthFailure 判断取令牌错误是否属于需要重新授权或账户缺失类。
func chatGPTReauthFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, chatgptauth.ErrReauthorizationRequired) || errors.Is(err, chatgptauth.ErrAccountNotFound) {
		return true
	}
	return chatgptauth.DescribeCredentialError(err).Category == "authorization"
}

// writeAccountReauthRequired 写出全部候选绑定的 ChatGPT OAuth 账户需要重新授权或无可用账户的终态。
func writeAccountReauthRequired(w http.ResponseWriter) string {
	message := "全部候选上游绑定的 ChatGPT OAuth 账户需要重新授权或不可用"
	writeJSONError(w, http.StatusServiceUnavailable, "account_reauth_required", message)
	return message
}

// jsonNumber 接受 JSON 数字或数字字符串。
func jsonNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var number float64
	if json.Unmarshal(raw, &number) == nil {
		return number, true
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

// writeAccountUsageLimited 写出全部候选因账户共享冷却而没有可用请求的终态。
func writeAccountUsageLimited(w http.ResponseWriter, soonest time.Time) string {
	message := "全部候选上游绑定的 ChatGPT OAuth 账户额度已耗尽或处于冷却中"
	if !soonest.IsZero() {
		remaining := time.Until(soonest)
		seconds := int((remaining + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("retry-after", strconv.Itoa(seconds))
	}
	writeJSONError(w, http.StatusTooManyRequests, "account_usage_limited", message)
	return message
}

// handleChatGPTAccountCooldown 手动解除账户共享冷却：DELETE /api/chatgpt/accounts/{id}/cooldown。
func (s *server) handleChatGPTAccountCooldown(w http.ResponseWriter, r *http.Request, escapedID string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodDelete {
		writeMethodNotAllowed(w, http.MethodDelete)
		return
	}
	if !configTransferOriginAllowed(r) {
		writeForbiddenOrigin(w)
		return
	}
	id, err := url.PathUnescape(escapedID)
	if err != nil || !validChatGPTAccountID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_id", "账户 ID 无效")
		return
	}
	view, changed, err := s.chatgptAuth.ClearCooldown(id)
	if errors.Is(err, chatgptauth.ErrAccountNotFound) {
		writeJSONError(w, http.StatusNotFound, "account_not_found", "ChatGPT OAuth 账户不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "account_cooldown_clear_failed", "解除账户冷却失败")
		return
	}
	s.cfgMu.RLock()
	view.Providers = append([]string(nil), chatGPTAccountReferences(s.cfg)[id]...)
	s.cfgMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"account": view, "changed": changed}})
}

// chatGPTAdmissionView 是账户统计接口的准入快照（API_SPEC 2.2）。
type chatGPTAdmissionView struct {
	Limited        bool   `json:"limited"`
	Running        int    `json:"running"`
	Queued         int    `json:"queued"`
	MaxConcurrent  int    `json:"maxConcurrent,omitempty"`
	MaxPerSecond   int    `json:"maxPerSecond,omitempty"`
	SharedCooldown bool   `json:"sharedCooldown"`
	CooldownUntil  string `json:"cooldownUntil,omitempty"`
	CooldownReason string `json:"cooldownReason,omitempty"`
	CooldownStatus int    `json:"cooldownStatus,omitempty"`
}

func (s *server) chatGPTAdmission(id string) chatGPTAdmissionView {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	// ADR 0004：账户共享冷却常开，旧前端据此展示冷却状态。
	var view chatGPTAdmissionView
	view.SharedCooldown = true
	if cfg != nil {
		limits := cfg.ChatGPTAccountLimits
		// 直通模式跳过本地排队，账户并发与速率不生效（D04）。
		if limits.Enabled() && !cfg.DirectMode {
			view.Limited = true
			view.MaxConcurrent = limits.ConcurrencyLimit()
			view.MaxPerSecond = limits.MaxPerSecond
			if s.qm != nil {
				status := s.qm.GroupStatusOf(id)
				view.Running, view.Queued = status.Running, status.Queued
			}
		}
	}
	if s.chatgptAuth != nil {
		if until, reason, status := s.chatgptAuth.CooldownInfo(id); !until.IsZero() {
			view.CooldownUntil = until.UTC().Format(time.RFC3339)
			view.CooldownReason = string(reason)
			view.CooldownStatus = status
		}
	}
	return view
}

// applyQuotaOrder 在策略顺序之后按账户额度做稳定分层：正常、偏低、已耗尽，层内保持原顺序。
// sticky 是粘性命中的候选下标，命中时保持在队首；它是否可准入由候选循环的跳过逻辑决定。
func (s *server) applyQuotaOrder(matched *router.Match, order []int, sticky int) []int {
	if matched == nil || !matched.QuotaAware || len(order) <= 1 || s.chatgptAuth == nil {
		return order
	}
	tiers := make(map[int]int, len(order))
	for _, index := range order {
		p := matched.Candidates[index].Provider
		if p != nil && p.AuthType == "chatgptOAuth" {
			tiers[index] = s.chatgptAuth.BestQuotaTier(p.BoundAccountIDs())
		}
	}
	out := append([]int(nil), order...)
	start := 0
	if sticky >= 0 && len(out) > 0 && out[0] == sticky {
		start = 1
	}
	rest := out[start:]
	sort.SliceStable(rest, func(a, b int) bool { return tiers[rest[a]] < tiers[rest[b]] })
	return out
}
