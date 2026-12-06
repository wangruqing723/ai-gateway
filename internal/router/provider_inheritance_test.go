package router

import (
	"ai-gateway/internal/config"
	"testing"
)

func TestCandidateProviderInheritance(t *testing.T) {
	for _, format := range []string{"", "anthropic", "gemini"} {
		for _, headers := range []bool{false, true} {
			for _, body := range []bool{false, true} {
				p := &config.Provider{Format: "anthropic", UserAgent: "provider-agent", ExtraHeaders: map[string]string{"X-Test": "provider"}, ExtraBody: map[string]any{"provider_only": true, "shared": "provider"}}
				target := config.Target{Format: format, InheritProviderHeaders: headers, InheritProviderBody: body, ExtraBody: map[string]any{"shared": "target"}}
				c := buildCandidate(target, config.Route{ExtraBody: map[string]any{"route_only": true}}, p, "model", "", false)
				wantHeaders := format != "gemini" || headers
				wantBody := format != "gemini" || body
				if (c.Provider.UserAgent != "") != wantHeaders || (len(c.Provider.ExtraHeaders) > 0) != wantHeaders {
					t.Fatalf("头继承错误：%s %v", format, headers)
				}
				if (c.ExtraBody["provider_only"] != nil) != wantBody {
					t.Fatalf("体继承错误：%s %v", format, body)
				}
				if c.ExtraBody["shared"] != "target" || c.ExtraBody["route_only"] != true {
					t.Fatal("路由与候选覆盖丢失")
				}
				if c.Provider.RuntimeSource != p || p.UserAgent != "provider-agent" || p.ExtraBody["shared"] != "provider" {
					t.Fatal("源配置或共享身份被修改")
				}
			}
		}
	}
}
