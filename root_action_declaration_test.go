package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
	"github.com/pengtang1024/kore/pkg/pluginapi/pluginapitest"
)

// declaredRootAction / declaredInfo 是 info.json 里本仓关心的声明字段（显式定形，G-24）。
type declaredRootAction struct {
	ID           string   `json:"id"`
	Argv         []string `json:"argv"`
	TimeoutS     int      `json:"timeout_s"`
	Description  string   `json:"description"`
	Irreversible bool     `json:"irreversible"`
}

type declaredInfo struct {
	ID           string               `json:"id"`
	Version      string               `json:"version"`
	RequiresRoot bool                 `json:"requires_root"`
	RootActions  []declaredRootAction `json:"root_actions"`
}

// loadDeclaredInfo 读取并解析仓根 info.json。
func loadDeclaredInfo(t *testing.T) declaredInfo {
	t.Helper()
	raw, err := os.ReadFile("info.json")
	if err != nil {
		t.Fatalf("读取 info.json: %v", err)
	}
	var info declaredInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("解析 info.json: %v", err)
	}
	return info
}

// TestRootActionsMatchCode 锁定「声明 ↔ 代码」一一对应，并过 SDK 的同一套形状校验。
func TestRootActionsMatchCode(t *testing.T) {
	info := loadDeclaredInfo(t)
	if err := pluginapitest.ValidateInfoFile("info.json"); err != nil {
		t.Fatalf("info.json 未通过 SDK 自检: %v", err)
	}
	if !info.RequiresRoot {
		t.Fatal("声明了 root_actions 时必须 requires_root=true")
	}
	if len(info.RootActions) != len(containerop.RootSystemctlArgv) {
		t.Fatalf("info.json 声明 %d 条 root_actions，代码引用 %d 条（必须一一对应）",
			len(info.RootActions), len(containerop.RootSystemctlArgv))
	}
	for _, action := range info.RootActions {
		wantArgv, ok := containerop.RootSystemctlArgv[action.ID]
		if !ok {
			t.Fatalf("声明 %q 在代码中没有对应常量/调用点（声明未使用）", action.ID)
		}
		if len(action.Argv) != len(wantArgv) {
			t.Fatalf("%s 的 argv 长度=%d，代码常量=%d", action.ID, len(action.Argv), len(wantArgv))
		}
		for index := range action.Argv {
			if action.Argv[index] != wantArgv[index] {
				t.Fatalf("%s 的 argv[%d]=%q，代码常量=%q", action.ID, index, action.Argv[index], wantArgv[index])
			}
		}
		if action.TimeoutS < 1 || action.TimeoutS > 300 {
			t.Fatalf("%s 的 timeout_s=%d 超出协议区间 1–300", action.ID, action.TimeoutS)
		}
		if action.Irreversible {
			t.Fatalf("%s 声明为不可逆：启停动作可重复执行，应为 false", action.ID)
		}
		if action.Description == "" {
			t.Fatalf("%s 缺少 description（启用确认要展示给用户）", action.ID)
		}
		if err := pluginapi.ValidateRootAction(pluginapi.RootAction{
			ID:           action.ID,
			Argv:         action.Argv,
			TimeoutS:     action.TimeoutS,
			Description:  action.Description,
			Irreversible: action.Irreversible,
		}); err != nil {
			t.Fatalf("声明未通过 SDK 校验（schema + ADR-0022 形状）：%v", err)
		}
	}
	for id := range containerop.RootSystemctlArgv {
		found := false
		for _, action := range info.RootActions {
			if action.ID == id {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("代码常量 %q 未在 info.json 声明", id)
		}
	}
}

// TestBlockedContainerEngineActionsRejectedByPolicy 钉住「包管理器不开放」的安全边界：
// 真正升级引擎需要 apt/dnf，而形状表没有它们；声明出来会被安装期拒绝。
func TestBlockedContainerEngineActionsRejectedByPolicy(t *testing.T) {
	blocked := [][]string{
		{"apt-get", "install", "-y", "docker-ce"},
		{"dnf", "upgrade", "-y", "docker-ce"},
		{"/usr/bin/apt", "upgrade"},
	}
	for _, argv := range blocked {
		err := pluginapi.ValidateRootAction(pluginapi.RootAction{
			ID: "blocked-probe", Argv: argv, TimeoutS: 15,
		})
		if err == nil {
			t.Fatalf("ADR-0022 形状表不应接受 %q——若已扩展，请同步升级能力并更新本用例", argv)
		}
	}
}
