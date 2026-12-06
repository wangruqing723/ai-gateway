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
