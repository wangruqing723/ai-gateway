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

func TestTargetMergeToolAdditionsValidationAndTransfer(t *testing.T) {
	// 1. 默认 false 不应物化进 YAML
	cfg := transferTestConfig(t)
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m"}}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mergeToolAdditions") {
		t.Fatalf("默认 false 不应写入 YAML:\n%s", raw)
	}

	// 2. provider 为 anthropic 时合法，经解码、导出、迁移后保持不变
	anthropicCfg := transferTestConfig(t)
	anthropicCfg.Providers["primary"].Format = "anthropic"
	anthropicCfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", MergeToolAdditions: true}}}}
	raw, err = yaml.Marshal(anthropicCfg)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := DecodeAndValidate(raw)
	if err != nil {
		t.Fatalf("anthropic + mergeToolAdditions=true 应合法: %v", err)
	}
	if !loaded.Routes[0].Targets[0].MergeToolAdditions {
		t.Fatal("解码后丢失 mergeToolAdditions=true")
	}
	exported, err := ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanTransfer(transferTestConfig(t), exported, TransferOptions{Mode: "replace"}, nil)
	if err != nil || !plan.CanApply {
		t.Fatalf("迁移失败: %v", err)
	}
	if !plan.Config.Routes[0].Targets[0].MergeToolAdditions {
		t.Fatal("迁移后丢失 mergeToolAdditions=true")
	}

	// 3. 非法非布尔值拒绝
	for _, bad := range []string{"1", `"true"`, "[]"} {
		invalid := strings.Replace(string(raw), "mergeToolAdditions: true", "mergeToolAdditions: "+bad, 1)
		if _, err := DecodeAndValidate([]byte(invalid)); err == nil {
			t.Fatalf("应拒绝 mergeToolAdditions=%s", bad)
		}
	}

	// 4. provider 默认协议非 anthropic 且未覆写 format 时拒绝
	for _, format := range []string{"openai", "openai-responses", "gemini"} {
		badCfg := transferTestConfig(t)
		badCfg.Providers["primary"].Format = format
		badCfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", MergeToolAdditions: true}}}}
		badRaw, err := yaml.Marshal(badCfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeAndValidate(badRaw); err == nil || !strings.Contains(err.Error(), "mergeToolAdditions") {
			t.Fatalf("provider format=%s + mergeToolAdditions=true 应报错，实际: %v", format, err)
		}
	}

	// 5. provider 为 anthropic 但 target.format 覆写为非 anthropic 时拒绝
	overrideBad := transferTestConfig(t)
	overrideBad.Providers["primary"].Format = "anthropic"
	overrideBad.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", Format: "openai", MergeToolAdditions: true}}}}
	overrideBadRaw, err := yaml.Marshal(overrideBad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAndValidate(overrideBadRaw); err == nil || !strings.Contains(err.Error(), "mergeToolAdditions") {
		t.Fatalf("target.format 覆写为 openai + mergeToolAdditions=true 应报错，实际: %v", err)
	}

	// 6. provider 为 openai 但 target.format 覆写为 anthropic 时合法
	overrideOK := transferTestConfig(t)
	overrideOK.Providers["primary"].Format = "openai"
	overrideOK.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", Format: "anthropic", MergeToolAdditions: true}}}}
	overrideOKRaw, err := yaml.Marshal(overrideOK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeAndValidate(overrideOKRaw); err != nil {
		t.Fatalf("target.format 覆写为 anthropic + mergeToolAdditions=true 应合法: %v", err)
	}
}

func TestStripEncryptedContentTransfer(t *testing.T) {
	cfg := transferTestConfig(t)
	cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", Format: "openai-responses"}}}}
	raw, err := yaml.Marshal(cfg)
	if err != nil || strings.Contains(string(raw), "stripEncryptedContent") {
		t.Fatalf("默认值不应写入 YAML: %v", err)
	}
	cfg.Providers["primary"].StripEncryptedContent = true
	cfg.Routes[0].Targets[0].StripEncryptedContent = boolPtr(false)
	raw, err = yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := DecodeAndValidate(raw)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanTransfer(transferTestConfig(t), exported, TransferOptions{Mode: "replace"}, nil)
	if err != nil || !plan.CanApply {
		t.Fatalf("迁移失败: %v", err)
	}
	if !plan.Config.Providers["primary"].StripEncryptedContent || BoolOr(plan.Config.Routes[0].Targets[0].StripEncryptedContent, true) {
		t.Fatal("Provider 开启和候选显式关闭应在配置往返后保留")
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

func TestTokenEstimatorValidationAndTransfer(t *testing.T) {
	cfg := transferTestConfig(t)
	cfg.Providers["primary"].TokenEstimator = TokenEstimatorO200K
	cfg.Routes = []Route{{Match: "*", TokenEstimator: TokenEstimatorHeuristic, Targets: []Target{{Provider: "primary", Model: "m", TokenEstimator: TokenEstimatorO200K}}}}
	data, err := ExportTransfer(cfg, TransferExportRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanTransfer(transferTestConfig(t), data, TransferOptions{Mode: "replace"}, nil)
	if err != nil || !plan.CanApply || plan.Config.Providers["primary"].TokenEstimator != TokenEstimatorO200K || plan.Config.Routes[0].TokenEstimator != TokenEstimatorHeuristic || plan.Config.Routes[0].Targets[0].TokenEstimator != TokenEstimatorO200K {
		t.Fatalf("计数配置迁移失败: %v", err)
	}
	for _, v := range []*string{&cfg.Providers["primary"].TokenEstimator, &cfg.Routes[0].TokenEstimator, &cfg.Routes[0].Targets[0].TokenEstimator} {
		orig := *v
		*v = "other"
		b, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		*v = orig
		if _, err := DecodeAndValidate(b); err == nil || !strings.Contains(err.Error(), "tokenEstimator") {
			t.Fatalf("未拒绝无效计数方式: %v", err)
		}
	}
}

func TestEncryptedContentPolicyValidationAndTransfer(t *testing.T) {
	for _, policy := range []string{"", "preserve", "smart", "strip", "invalid"} {
		for _, level := range []string{"provider", "target"} {
			t.Run(level+"/"+policy, func(t *testing.T) {
				cfg := transferTestConfig(t)
				cfg.Routes = []Route{{Match: "*", Targets: []Target{{Provider: "primary", Model: "m", Format: "openai-responses"}}}}
				if level == "provider" {
					cfg.Providers["primary"].EncryptedContentPolicy = policy
				} else {
					cfg.Routes[0].Targets[0].EncryptedContentPolicy = policy
				}
				raw, err := yaml.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if policy == "" && strings.Contains(string(raw), "encryptedContentPolicy") {
					t.Fatal("默认值不应落盘")
				}
				loaded, err := DecodeAndValidate(raw)
				if policy == "invalid" {
					if err == nil || !strings.Contains(err.Error(), "encryptedContentPolicy") {
						t.Fatalf("非法策略未拒绝: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				exported, err := ExportTransfer(loaded, TransferExportRequest{Scope: "all"})
				if err != nil {
					t.Fatal(err)
				}
				plan, err := PlanTransfer(transferTestConfig(t), exported, TransferOptions{Mode: "replace"}, nil)
				if err != nil || !plan.CanApply {
					t.Fatalf("迁移失败: %v", err)
				}
				if plan.Config.Providers["primary"].EncryptedContentPolicy != cfg.Providers["primary"].EncryptedContentPolicy || plan.Config.Routes[0].Targets[0].EncryptedContentPolicy != cfg.Routes[0].Targets[0].EncryptedContentPolicy {
					t.Fatal("配置迁移改变了策略")
				}
			})
		}
	}
}
