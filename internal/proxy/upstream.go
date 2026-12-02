package proxy

import (
	"net/http"
	"net/url"
	"strings"

	"ai-gateway/internal/config"
)

// BuildGeminiBaseURL 统一保留显式 API 版本，未指定时使用 v1beta。
func BuildGeminiBaseURL(baseURL string) string {
	base := baseURL
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	for _, version := range []string{"/v1", "/v1beta", "/v1alpha"} {
		if strings.HasSuffix(base, version) {
			return base
		}
	}
	return base + "/v1beta"
}

// NormalizeGeminiModel 去掉模型资源前缀，供各出网路径统一使用。
func NormalizeGeminiModel(model string) string {
	return strings.TrimPrefix(strings.TrimSpace(model), "models/")
}

func buildUpstreamURLForTarget(p *config.Provider, targetModel string, isStreaming bool) (base, path string) {
	if p.Format == "gemini" {
		base = BuildGeminiBaseURL(p.BaseURL)
		path = "/models/" + url.PathEscape(NormalizeGeminiModel(targetModel))
		if isStreaming {
			return base, path + ":streamGenerateContent?alt=sse"
		}
		return base, path + ":generateContent"
	}
	return buildUpstreamURL(p)
}

// buildUpstreamURL 去掉末尾 /v1，再按 provider format 选择对应的上游 API 端点。
func buildUpstreamURL(p *config.Provider) (base, path string) {
	base = p.BaseURL
	if !strings.HasPrefix(base, "http") {
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	if p.AuthType == "chatgptOAuth" {
		return base, "/responses"
	}
	base = strings.TrimSuffix(base, "/v1")
	switch p.Format {
	case "anthropic":
		return base, "/v1/messages"
	case "openai-responses":
		return base, "/v1/responses"
	default: // 配置校验已保证其余合法值只能是 openai。
		return base, "/v1/chat/completions"
	}
}

// setUpstreamHeaders 保留旧调用入口，供探测性单元测试锁定未配置全局项时的行为。
// 正常转发使用 setUpstreamHeadersWithGlobal，把全局默认层插到既有 Provider 扩展之前。
func setUpstreamHeaders(req *http.Request, p *config.Provider, clientUserAgent string) {
	setUpstreamHeadersWithGlobal(req, p, clientUserAgent, "", nil)
}

// setUpstreamHeadersWithGlobal 按 provider 格式设置鉴权头，并按固定优先级设置
// User-Agent：Provider > 全局 > 客户端 > Go 默认。globalHeaders 是最低优先级的
// 格式默认头，必须在既有 Provider.ExtraHeaders 之前写入。
func setUpstreamHeadersWithGlobal(req *http.Request, p *config.Provider, clientUserAgent, globalUserAgent string, globalHeaders map[string]string) {
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	} else if globalUserAgent != "" {
		req.Header.Set("User-Agent", globalUserAgent)
	} else if clientUserAgent != "" {
		req.Header.Set("User-Agent", clientUserAgent)
	}
	SetUpstreamAuthHeaders(req.Header, p.Format, p.APIKey)
	// 先写全局默认，再保留 Provider 的既有最终覆盖位置。两层均复用同一运行时
	// 黑名单，鉴权与 User-Agent 不会被配置改坏。
	ApplyExtraHeaders(req.Header, globalHeaders)
	ApplyExtraHeaders(req.Header, p.ExtraHeaders)
}

// SetUpstreamAuthHeaders 按 provider 格式设置鉴权头，三条出网路径（转发、模型列表
// 查询、健康检测）共用。
//
// anthropic 格式下同时发 x-api-key 和 Authorization: Bearer，两个头都带。
//
// 原因：第三方中转对「Anthropic 格式」的鉴权头实现并不统一。new-api / one-api 系
// （anyrouter、agentrouter 等）主要按 Authorization 取令牌——Claude Code 对接它们时
// 官方文档让用户设 ANTHROPIC_AUTH_TOKEN 而不是 ANTHROPIC_API_KEY，前者发的就是
// Authorization: Bearer。只发 x-api-key 会让这类上游认不出令牌。
//
// 两个头都带是否有副作用，三个真实端点实测过（均用假 key，只看它对头组合的反应）：
//
//	api.anthropic.com  只带 x-api-key → 401 authentication_error；两个都带 → 同一错误
//	anyrouter.top      只带 x-api-key / 只带 Bearer / 两个都带 → 均 401「无效的令牌」
//	agentrouter.org    三种组合 → 均 401 unauthorized_client_error
//
// 三处都没有出现「鉴权头冲突」这类新错误，官方端点对多余的 Authorization 直接忽略。
// 此前代码里「两个头都带可能被部分上游判为冲突」的注释是保守推断，已被上述实测证伪。
func SetUpstreamAuthHeaders(h http.Header, format, apiKey string) {
	if format == "gemini" {
		if apiKey != "" {
			h.Set("x-goog-api-key", apiKey)
		}
		return
	}
	if format == "anthropic" {
		h.Set("x-api-key", apiKey)
		// anthropic-version 官方必填，缺了会 400；中转带上无害。
		h.Set("anthropic-version", "2023-06-01")
		// key 为空时不补 Authorization，保持这条路径的原有行为。空 key 是可达状态
		// （provider.apiKey 留空且客户端也没带鉴权头，转发不会因此阻断），典型场景是
		// 本地不校验鉴权的 Anthropic 兼容服务；给它多发一个 "Bearer "（空令牌）可能
		// 被解析成非法 Authorization 而 400，比不发更糟。
		if apiKey == "" {
			return
		}
	}
	// 其余情况都带 Authorization：OpenAI 风味端点与各类中转都认这个头。
	// openai 系 key 为空时仍写空 Bearer，与改造前逐字节一致。
	h.Set("authorization", "Bearer "+apiKey)
}

// ApplyExtraHeaders 把 provider 配置的自定义头写入 h，跳过黑名单内的头。
//
// 三条出网路径（转发、模型列表查询、健康检测）共用本函数：上游按头做准入时
// 不区分请求由谁发起，漏掉任一条都会让该 provider 的探测被误判。
// 黑名单在这里再挡一遍而不只依赖配置校验：校验只在加载时跑，运行时兜底能保证
// 即使将来多出别的配置入口，鉴权头也绝不会被覆盖。
func ApplyExtraHeaders(h http.Header, extra map[string]string) {
	for key, value := range extra {
		name := strings.TrimSpace(key)
		if name == "" || config.ExtraHeaderBlocked(name) {
			continue
		}
		h.Set(name, value)
	}
}

// ApplyExtraBody 把 provider 的 extraBody 浅合并进已构建好的上游请求体 body。
//
// 在网关写完 model / messages / max_tokens 等字段之后调用，配置值最终生效；
// 但 model / messages / input / stream / max_tokens 系列由黑名单挡住，运行时
// 再挡一遍而不只依赖配置校验，理由同 ApplyExtraHeaders：热重载或未来新增的
// 配置入口漏了校验也不会把网关自己的决策改坏。值原样写入，保留 JSON 类型。
func ApplyExtraBody(body map[string]any, extra map[string]any) {
	for key, value := range extra {
		name := strings.TrimSpace(key)
		if name == "" || config.ExtraBodyBlocked(name) {
			continue
		}
		if strings.EqualFold(name, "generationConfig") {
			if values, ok := value.(map[string]any); ok {
				// 复制后合并，避免修改请求体或配置快照中共享的嵌套 map。
				merged := make(map[string]any)
				if existing, ok := body["generationConfig"].(map[string]any); ok {
					for subName, subValue := range existing {
						merged[subName] = subValue
					}
				}
				for subKey, subValue := range values {
					subName := strings.TrimSpace(subKey)
					if subName == "" || config.ExtraBodyGenerationConfigBlocked(subName) {
						continue
					}
					merged[subName] = subValue
				}
				body["generationConfig"] = merged
				continue
			}
		}
		body[name] = value
	}
}
