package config

import (
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
)

func TestTargetInheritanceTransfer(t *testing.T) {
	for _, headers := range []bool{false, true} {
		for _, body := range []bool{false, true} {
			cfg := transferTestConfig(t)
			cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", InheritProviderHeaders: headers, InheritProviderBody: body}}}}
			data, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := DecodeAndValidate(data)
			if err != nil {
				t.Fatal(err)
			}
			data, err = ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := PlanTransfer(transferTestConfig(t), data, TransferOptions{Mode: "replace"}, nil)
			if err != nil || !plan.CanApply {
				t.Fatalf("迁移失败：%v", err)
			}
			target := plan.Config.Routes[0].Targets[0]
			if target.InheritProviderHeaders != headers || target.InheritProviderBody != body {
				t.Fatal("迁移丢失继承字段")
			}
		}
	}
}

func TestTargetInheritanceRejectsWrongTypes(t *testing.T) {
	cfg := transferTestConfig(t)
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", InheritProviderHeaders: true, InheritProviderBody: true}}}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"inheritProviderHeaders", "inheritProviderBody"} {
		for _, bad := range []string{"1", `"true"`, "[]"} {
			invalid := strings.Replace(string(data), field+": true", field+": "+bad, 1)
			if _, err := DecodeAndValidate([]byte(invalid)); err == nil {
				t.Fatalf("应拒绝 %s=%s", field, bad)
			}
		}
	}
}

func TestTargetDisableStreamValidationAndTransfer(t *testing.T) {
	// 1. 默认 false 不应物化进 YAML
	cfg := transferTestConfig(t)
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m"}}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "disableStream") {
		t.Fatalf("默认 false 不应写入 YAML:\n%s", raw)
	}

	// 2. true 经解码、导出、迁移后保持不变
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", DisableStream: true}}}}
	raw, err = yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := DecodeAndValidate(raw)
	if err != nil {
		t.Fatalf("disableStream=true 应合法: %v", err)
	}
	if !loaded.Routes[0].Targets[0].DisableStream {
		t.Fatal("解码后丢失 disableStream=true")
	}
	exported, err := ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanTransfer(transferTestConfig(t), exported, TransferOptions{Mode: "replace"}, nil)
	if err != nil || !plan.CanApply {
		t.Fatalf("迁移失败: %v", err)
	}
	if !plan.Config.Routes[0].Targets[0].DisableStream {
		t.Fatal("迁移后丢失 disableStream=true")
	}

	// 3. 错误类型拒绝
	for _, bad := range []string{"1", `"true"`, "[]"} {
		invalid := strings.Replace(string(raw), "disableStream: true", "disableStream: "+bad, 1)
		if _, err := DecodeAndValidate([]byte(invalid)); err == nil {
			t.Fatalf("应拒绝 disableStream=%s", bad)
		}
	}

	// 4. chatgptOAuth 候选禁止启用 disableStream
	oauthCfg := transferTestConfig(t)
	oauthCfg.Providers["codex"] = &Provider{
		BaseURL:   "https://chatgpt.com/backend-api/codex",
		Format:    "openai-responses",
		AuthType:  "chatgptOAuth",
		AccountID: "acc-1",
	}
	oauthCfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "codex", Model: "gpt-5", DisableStream: true}}}}
	oauthRaw, err := yaml.Marshal(oauthCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAndValidate(oauthRaw); err == nil || !strings.Contains(err.Error(), "disableStream") {
		t.Fatalf("chatgptOAuth + disableStream=true 应报错，实际: %v", err)
	}
}

func TestMaxReasoningEffortValidationAndTransfer(t *testing.T) {
	// 1. 留空不物化进 YAML
	cfg := transferTestConfig(t)
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m"}}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "maxReasoningEffort") {
		t.Fatalf("默认空值不应写入 YAML:\n%s", raw)
	}

	// 2. 合法枚举经解码、导出、迁移后保持不变
	for _, level := range []string{"minimal", "low", "medium", "high", "xhigh"} {
		cfg := transferTestConfig(t)
		cfg.Providers["primary"].MaxReasoningEffort = level
		cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", MaxReasoningEffort: level}}}}
		data, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := DecodeAndValidate(data)
		if err != nil {
			t.Fatalf("maxReasoningEffort=%q 应合法: %v", level, err)
		}
		if loaded.Providers["primary"].MaxReasoningEffort != level || loaded.Routes[0].Targets[0].MaxReasoningEffort != level {
			t.Fatalf("解码后丢失 maxReasoningEffort=%q", level)
		}
		exported, err := ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := PlanTransfer(transferTestConfig(t), exported, TransferOptions{Mode: "replace"}, nil)
		if err != nil || !plan.CanApply {
			t.Fatalf("迁移失败: %v", err)
		}
		if plan.Config.Providers["primary"].MaxReasoningEffort != level || plan.Config.Routes[0].Targets[0].MaxReasoningEffort != level {
			t.Fatalf("迁移后丢失 maxReasoningEffort=%q", level)
		}
	}

	// 3. 非法值被拒绝（Provider 与 Target 均校验）
	for _, bad := range []string{"max", "none", "HIGH", "ultra"} {
		badProvider := transferTestConfig(t)
		badProvider.Providers["primary"].MaxReasoningEffort = bad
		if data, err := yaml.Marshal(badProvider); err != nil {
			t.Fatal(err)
		} else if _, err := DecodeAndValidate(data); err == nil || !strings.Contains(err.Error(), "maxReasoningEffort") {
			t.Fatalf("Provider maxReasoningEffort=%q 应报错，实际: %v", bad, err)
		}

		badTarget := transferTestConfig(t)
		badTarget.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", MaxReasoningEffort: bad}}}}
		if data, err := yaml.Marshal(badTarget); err != nil {
			t.Fatal(err)
		} else if _, err := DecodeAndValidate(data); err == nil || !strings.Contains(err.Error(), "maxReasoningEffort") {
			t.Fatalf("Target maxReasoningEffort=%q 应报错，实际: %v", bad, err)
		}
	}
}
