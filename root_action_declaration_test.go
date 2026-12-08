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
	WritesHost   bool     `json:"writes_host"`
	Target       string   `json:"target"`
	PurgeKind    string   `json:"purge_kind"`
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

// declaredArgv 合并 systemd 与包管理两族 root 动作：声明必须与代码一一对应。
func declaredArgv() map[string][]string {
	merged := make(map[string][]string, len(containerop.RootSystemctlArgv)+len(containerop.RootPackageArgv))
	for id, argv := range containerop.RootSystemctlArgv {
		merged[id] = argv
	}
	for id, argv := range containerop.RootPackageArgv {
		merged[id] = argv
	}
	return merged
}

// TestRootActionsMatchCode 锁定「声明 ↔ 代码」一一对应。
//
// 注：本仓 go.mod 固定的 SDK v0.5.0 尚未收录 ADR-0074/0075 的 apt/dnf 形状与
// purge_kind 字段（本机 kore 已提交 d720287 扩展形状表）；因此 systemd 动作继续走
// SDK ValidateRootAction，包管理动作按代码常量逐字锁定声明，待 SDK 版本跟进后
// 再恢复全量 ValidateInfoFile 校验。这里不伪造「已过 SDK 校验」的结论。
func TestRootActionsMatchCode(t *testing.T) {
	info := loadDeclaredInfo(t)
	if !info.RequiresRoot {
		t.Fatal("声明了 root_actions 时必须 requires_root=true")
	}
	if len(info.RootActions) > pluginapitest.MaxRootActions {
		t.Fatalf("root_actions 条数=%d，超过单插件上限 %d", len(info.RootActions), pluginapitest.MaxRootActions)
	}
	expected := declaredArgv()
	if len(info.RootActions) != len(expected) {
		t.Fatalf("info.json 声明 %d 条 root_actions，代码引用 %d 条（必须一一对应）",
			len(info.RootActions), len(expected))
	}
	systemdIDs := map[string]bool{
		containerop.RootActionSystemctlStart:   true,
		containerop.RootActionSystemctlStop:    true,
		containerop.RootActionSystemctlRestart: true,
	}
	installIDs := map[string]bool{
		containerop.RootActionPkgAptInstall: true,
		containerop.RootActionPkgDNFInstall: true,
	}
	for _, action := range info.RootActions {
		wantArgv, ok := expected[action.ID]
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
			t.Fatalf("%s 声明为不可逆：可回滚/可重复执行的动作应为 false", action.ID)
		}
		if action.Description == "" {
			t.Fatalf("%s 缺少 description（启用确认要展示给用户）", action.ID)
		}
		// ADR-0075 §2.2 第 4 条：安装写宿主必须声明回滚，否则不进 changes.jsonl。
		if installIDs[action.ID] {
			if !action.WritesHost || action.Target == "" || action.PurgeKind != "package.remove" {
				t.Fatalf("%s 必须声明 writes_host=true + target + purge_kind=package.remove，实际 %+v",
					action.ID, action)
			}
		} else if action.WritesHost || action.Target != "" || action.PurgeKind != "" {
			t.Fatalf("%s 不应声明写宿主/回滚字段，实际 %+v", action.ID, action)
		}
		if systemdIDs[action.ID] {
			if err := pluginapi.ValidateRootAction(pluginapi.RootAction{
				ID: action.ID, Argv: action.Argv, TimeoutS: action.TimeoutS,
				Description: action.Description, Irreversible: action.Irreversible,
			}); err != nil {
				t.Fatalf("systemd 声明未通过 SDK 校验：%v", err)
			}
		}
	}
	for id := range expected {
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

// TestEnginePackageArgvDeclarations 逐字锁定包管理声明与引擎闭集；
// 这里不调用 SDK 形状校验，原因见 TestRootActionsMatchCode 的注释。
func TestEnginePackageArgvDeclarations(t *testing.T) {
	want := map[string][]string{
		containerop.RootActionPkgAptUpdate:    {"apt-get", "update"},
		containerop.RootActionPkgAptInstall:   {"apt-get", "install", "-y", "--no-install-recommends"},
		containerop.RootActionPkgAptRemove:    {"apt-get", "remove", "-y"},
		containerop.RootActionPkgDNFMakeCache: {"dnf", "makecache"},
		containerop.RootActionPkgDNFInstall:   {"dnf", "install", "-y"},
		containerop.RootActionPkgDNFRemove:    {"dnf", "remove", "-y"},
	}
	for id, argv := range want {
		got, ok := containerop.RootPackageArgv[id]
		if !ok || len(got) != len(argv) {
			t.Fatalf("包管理动作 %s 声明缺失或长度不符：%v", id, got)
		}
		for i := range argv {
			if got[i] != argv[i] {
				t.Fatalf("%s 的 argv[%d]=%q，期望 %q", id, i, got[i], argv[i])
			}
		}
	}
	for _, pkg := range containerop.EngineInstallPackages {
		if pkg == "podman" {
			t.Fatal("podman 不得进入容器引擎闭集（ADR-0075）")
		}
	}
	for _, pkg := range []string{"podman", "openssh-server"} {
		for _, allowed := range containerop.EngineInstallPackages {
			if pkg == allowed {
				t.Fatalf("闭集外 %q 不应出现在允许列表", pkg)
			}
		}
	}
}
