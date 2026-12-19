package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func accountTestProvider() *Provider {
	return &Provider{BaseURL: "https://chatgpt.com/backend-api/codex", Format: "openai-responses", AuthType: "chatgptOAuth"}
}

func TestProviderAccountAccessors(t *testing.T) {
	tests := []struct {
		name     string
		provider *Provider
		usesList bool
		bound    []string
		primary  string
		contains string
		wantHas  bool
	}{
		{name: "nil"},
		{name: "non OAuth ignores bindings", provider: &Provider{AccountID: "legacy", AccountIDs: []string{"listed"}}, usesList: true},
		{name: "unbound OAuth", provider: accountTestProvider()},
		{name: "single", provider: &Provider{AuthType: "chatgptOAuth", AccountID: "acc-1"}, bound: []string{"acc-1"}, primary: "acc-1", contains: "acc-1", wantHas: true},
		{name: "list", provider: &Provider{AuthType: "chatgptOAuth", AccountIDs: []string{"acc-1", "acc-2"}}, usesList: true, bound: []string{"acc-1", "acc-2"}, primary: "acc-1", contains: "acc-2", wantHas: true},
		{name: "list missing value", provider: &Provider{AuthType: "chatgptOAuth", AccountIDs: []string{"acc-1"}}, usesList: true, bound: []string{"acc-1"}, primary: "acc-1", contains: "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.provider.UsesAccountList(); got != tt.usesList {
				t.Fatalf("UsesAccountList() = %v, want %v", got, tt.usesList)
			}
			got := tt.provider.BoundAccountIDs()
			if !reflect.DeepEqual(got, tt.bound) {
				t.Fatalf("BoundAccountIDs() = %#v, want %#v", got, tt.bound)
			}
			if got := tt.provider.PrimaryAccountID(); got != tt.primary {
				t.Fatalf("PrimaryAccountID() = %q, want %q", got, tt.primary)
			}
			if got := tt.provider.HasBoundAccount(tt.contains); got != tt.wantHas {
				t.Fatalf("HasBoundAccount(%q) = %v, want %v", tt.contains, got, tt.wantHas)
			}
			if len(got) > 0 {
				got[0] = "mutated"
				if tt.provider.AuthType == "chatgptOAuth" && len(tt.provider.AccountIDs) > 0 && tt.provider.AccountIDs[0] == "mutated" {
					t.Fatal("BoundAccountIDs() 返回了共享底层切片")
				}
			}
		})
	}
}

func TestProviderWithInheritanceCopiesAccountIDs(t *testing.T) {
	provider := accountTestProvider()
	provider.AccountIDs = []string{"acc-1", "acc-2"}
	view := ProviderWithInheritance(provider, "", false, false)
	view.AccountIDs[0] = "changed"
	if provider.AccountIDs[0] != "acc-1" {
		t.Fatal("ProviderWithInheritance 返回了共享 AccountIDs 底层切片")
	}
}

func TestValidateProviderAccountBindings(t *testing.T) {
	validList := func(ids ...string) *Provider {
		p := accountTestProvider()
		p.AccountIDs = ids
		return p
	}
	disabled := boolPtr(false)
	tests := []struct {
		name    string
		p       *Provider
		wantErr string
	}{
		{name: "single item accountIds", p: validList("acc_1")},
		{name: "maximum accounts", p: validList(makeAccountIDs(maxProviderAccounts)...)},
		{name: "too many accounts", p: validList(makeAccountIDs(maxProviderAccounts + 1)...), wantErr: "providers.p.accountIds 最多 100 个"},
		{name: "empty item", p: validList("acc_1", ""), wantErr: "providers.p.accountIds[1] 不能为空"},
		{name: "whitespace item", p: validList("acc_1", " acc_2"), wantErr: "providers.p.accountIds[1] 格式不合法"},
		{name: "trailing whitespace", p: validList("acc_1", "acc_2 "), wantErr: "providers.p.accountIds[1] 格式不合法"},
		{name: "control character", p: validList("acc_1", "acc_2\n"), wantErr: "providers.p.accountIds[1] 格式不合法"},
		{name: "slash", p: validList("acc_1", "acc/2"), wantErr: "providers.p.accountIds[1] 格式不合法"},
		{name: "too long", p: validList("acc_1", strings.Repeat("x", 129)), wantErr: "providers.p.accountIds[1] 格式不合法"},
		{name: "duplicate", p: validList("acc_1", "acc_1"), wantErr: "providers.p.accountIds[1] 重复: acc_1"},
		{name: "single and list conflict", p: func() *Provider { p := validList("acc_2"); p.AccountID = "acc_1"; return p }(), wantErr: "providers.p 不能同时配置 accountId 与 accountIds"},
		{name: "enabled without binding", p: accountTestProvider(), wantErr: "须配置 accountId 或 accountIds"},
		{name: "disabled without binding", p: func() *Provider { p := accountTestProvider(); p.Enabled = disabled; return p }()},
		{name: "non OAuth accountId", p: &Provider{BaseURL: "https://example.invalid", Format: "openai", AccountID: "acc_1"}, wantErr: "accountId 仅可与 authType: chatgptOAuth"},
		{name: "non OAuth accountIds", p: &Provider{BaseURL: "https://example.invalid", Format: "openai", AccountIDs: []string{"acc_1"}}, wantErr: "accountIds 仅可与 authType: chatgptOAuth"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProvider("p", tt.p, false)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("validateProvider() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("validateProvider() error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func makeAccountIDs(count int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("acc_%03d", i)
	}
	return ids
}

func TestProviderAccountIDsStrictDecodeAndLegacyCooldown(t *testing.T) {
	base := validConfigYAML()
	yamlConfig := strings.Replace(base, "https://api.example.com", "https://chatgpt.com/backend-api/codex", 1)
	yamlConfig = strings.Replace(yamlConfig, "    format: openai\n", "    format: openai-responses\n    authType: chatgptOAuth\n    accountIds: [\"acc_1\"]\n", 1)
	if _, err := DecodeAndValidate([]byte(yamlConfig)); err != nil {
		t.Fatalf("单元素 accountIds 严格解码失败：%v", err)
	}
	legacy := strings.Replace(base, "routes:\n", "chatgptAccountLimits:\n  sharedCooldown: false\nroutes:\n", 1)
	cfg, err := DecodeAndValidate([]byte(legacy))
	if err != nil || cfg.ChatGPTAccountLimits.SharedCooldown {
		t.Fatalf("旧 sharedCooldown: false 未兼容解析：cfg=%#v err=%v", cfg, err)
	}
	encoded, err := json.Marshal(&Provider{AuthType: "chatgptOAuth", AccountIDs: []string{"acc_1", "acc_2"}})
	if err != nil || !bytes.Contains(encoded, []byte(`"accountIds":["acc_1","acc_2"]`)) {
		t.Fatalf("JSON 未正确序列化 accountIds：%s err=%v", encoded, err)
	}
	var roundTrip Provider
	if err := yaml.Unmarshal([]byte("accountIds: [acc_1, acc_2]\n"), &roundTrip); err != nil || !reflect.DeepEqual(roundTrip.AccountIDs, []string{"acc_1", "acc_2"}) {
		t.Fatalf("YAML accountIds round-trip 失败：%#v err=%v", roundTrip.AccountIDs, err)
	}
}

func oauthTransferProvider(ids ...string) *Provider {
	return &Provider{
		BaseURL: "https://chatgpt.com/backend-api/codex", Format: "openai-responses", AuthType: "chatgptOAuth",
		AccountIDs: append([]string(nil), ids...), MaxConcurrent: 5, MaxQueueWait: 30000,
	}
}

func findTransferIssue(issues []TransferIssue, code string) *TransferIssue {
	for index := range issues {
		if issues[index].Code == code {
			return &issues[index]
		}
	}
	return nil
}

func TestTransferMultiAccountCatalogAndMapping(t *testing.T) {
	current := transferTestConfig(t)
	provider := oauthTransferProvider("src-b", "src-a")
	content := transferTestBundle(t, map[string]*Provider{"oauth-pool": provider}, nil)
	plan, err := PlanTransfer(current, content, TransferOptions{AccountMappings: map[string]string{"src-b": "dst-b", "src-a": "dst-a"}}, map[string]bool{"dst-a": true, "dst-b": true})
	if err != nil || !plan.CanApply {
		t.Fatalf("逐项多账户映射未能应用：err=%v plan=%#v", err, plan)
	}
	got := plan.Config.Providers["oauth-pool"].AccountIDs
	if !reflect.DeepEqual(got, []string{"dst-b", "dst-a"}) {
		t.Fatalf("账户映射丢失原顺序：%#v", got)
	}
	if !reflect.DeepEqual(plan.Catalog.Providers[0].SourceAccountIDs, []string{"src-b", "src-a"}) || plan.Catalog.Providers[0].SourceAccountID != "" {
		t.Fatalf("Provider 源账户目录不匹配：%#v", plan.Catalog.Providers[0])
	}
	single := transferTestBundle(t, map[string]*Provider{"oauth-single": func() *Provider { p := accountTestProvider(); p.AccountID = "src-single"; return p }()}, nil)
	singlePlan, err := PlanTransfer(current, single, TransferOptions{}, map[string]bool{"src-single": true})
	if err != nil || !singlePlan.CanApply || singlePlan.Catalog.Providers[0].SourceAccountID != "src-single" || !reflect.DeepEqual(singlePlan.Catalog.Providers[0].SourceAccountIDs, []string{"src-single"}) {
		t.Fatalf("单账户目录未保持兼容字段：plan=%#v err=%v", singlePlan, err)
	}
	if !reflect.DeepEqual(plan.Catalog.SourceAccountIDs, []string{"src-a", "src-b"}) {
		t.Fatalf("全局源账户目录未排序去重：%#v", plan.Catalog.SourceAccountIDs)
	}
	if provider.AccountIDs[0] != "src-b" {
		t.Fatal("映射修改了调用方源 Provider")
	}
	plan.Config.Providers["oauth-pool"].AccountIDs[0] = "mutated"
	if provider.AccountIDs[0] != "src-b" {
		t.Fatal("迁移结果与源 Provider 共享 AccountIDs 底层切片")
	}
	entryJSON, err := json.Marshal(plan.Catalog.Providers[0])
	if err != nil || !bytes.Contains(entryJSON, []byte(`"sourceAccountIds":["src-b","src-a"]`)) {
		t.Fatalf("迁移预览未输出 sourceAccountIds：%s err=%v", entryJSON, err)
	}
}

func TestTransferMultiAccountMissingAndDuplicateMappings(t *testing.T) {
	current := transferTestConfig(t)
	content := transferTestBundle(t, map[string]*Provider{"oauth-pool": oauthTransferProvider("src-a", "src-b")}, nil)
	tests := []struct {
		name     string
		mappings map[string]string
		accounts map[string]bool
		code     string
		message  string
	}{
		{name: "unmapped", accounts: map[string]bool{"src-a": true}, code: "unresolved_account_mapping"},
		{name: "missing target account", mappings: map[string]string{"src-a": "dst-a", "src-b": "dst-missing"}, accounts: map[string]bool{"dst-a": true}, code: "unresolved_account_mapping"},
		{name: "duplicate target", mappings: map[string]string{"src-a": "dst-a", "src-b": "dst-a"}, accounts: map[string]bool{"dst-a": true}, code: "duplicate_account_mapping", message: "多个源账户不能映射到同一个目标账户"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := PlanTransfer(current, content, TransferOptions{AccountMappings: tt.mappings}, tt.accounts)
			if err != nil {
				t.Fatal(err)
			}
			issue := findTransferIssue(plan.Blockers, tt.code)
			if plan.CanApply || issue == nil || issue.Provider != "oauth-pool" || issue.Field != "accountIds" || (tt.message != "" && issue.Message != tt.message) {
				t.Fatalf("映射阻断不正确：plan=%#v issue=%#v", plan, issue)
			}
		})
	}
}

func TestTransferDisabledUnboundOAuthProviderAllowed(t *testing.T) {
	current := transferTestConfig(t)
	provider := accountTestProvider()
	provider.Enabled = boolPtr(false)
	content := transferTestBundle(t, map[string]*Provider{"oauth-disabled": provider}, nil)
	plan, err := PlanTransfer(current, content, TransferOptions{}, nil)
	if err != nil || !plan.CanApply || plan.Config.Providers["oauth-disabled"].IsEnabled() || len(plan.Config.Providers["oauth-disabled"].BoundAccountIDs()) != 0 {
		t.Fatalf("停用且未绑定账户的 OAuth Provider 未能迁移：plan=%#v err=%v", plan, err)
	}
}

func TestTransferOAuthMultiAccountExportImport(t *testing.T) {
	current := transferTestConfig(t)
	current.Providers["oauth-pool"] = oauthTransferProvider("acc-a", "acc-b")
	current.Routes = []Route{{Match: "oauth-*", Provider: "oauth-pool", Model: "m"}}
	before, err := yaml.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := ExportTransfer(current, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	after, err := yaml.Marshal(current)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("导出修改源配置：err=%v", err)
	}
	doc, err := decodeTransfer(encoded)
	if err != nil || !reflect.DeepEqual(doc.config.Providers["oauth-pool"].AccountIDs, []string{"acc-a", "acc-b"}) {
		t.Fatalf("导出文件未保留多账户绑定：accounts=%#v err=%v", doc.config.Providers["oauth-pool"].AccountIDs, err)
	}
	plan, err := PlanTransfer(transferTestConfig(t), encoded, TransferOptions{Mode: "replace"}, map[string]bool{"acc-a": true, "acc-b": true})
	if err != nil || !plan.CanApply || !reflect.DeepEqual(plan.Config.Providers["oauth-pool"].AccountIDs, []string{"acc-a", "acc-b"}) {
		t.Fatalf("导入未保留多账户绑定：plan=%#v err=%v", plan, err)
	}
}
