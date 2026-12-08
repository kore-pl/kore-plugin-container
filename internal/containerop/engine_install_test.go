package containerop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 引擎包安装的进程内测试：fake RootAction + 注入 os-release / LookPath / Probe，
// 不触宿主包管理器、不触内核提权通道，只验证调用序列、闭集门禁与回读诚实性。

type pkgRootCall struct {
	id   string
	args []string
}

type fakePackageRoot struct {
	calls        []pkgRootCall
	installed    *string
	versionAfter string
	installExit  int
	installErr   error
	updateExit   int
}

func (f *fakePackageRoot) RunRootAction(_ context.Context, id string, args []string) (RootActionOutput, error) {
	f.calls = append(f.calls, pkgRootCall{id: id, args: append([]string(nil), args...)})
	switch id {
	case RootActionPkgAptUpdate, RootActionPkgDNFMakeCache:
		return RootActionOutput{ExitCode: f.updateExit}, nil
	case RootActionPkgAptInstall, RootActionPkgDNFInstall:
		if f.installed != nil && len(args) == 1 {
			*f.installed = args[0]
		}
		if f.installErr != nil {
			return RootActionOutput{ExitCode: f.installExit}, f.installErr
		}
		return RootActionOutput{Stdout: "ok", ExitCode: f.installExit}, nil
	default:
		return RootActionOutput{ExitCode: -1}, errors.New("unknown action " + id)
	}
}

// newEngineInstallOptions 构造注入面；installed 为空串表示目标未安装。
func newEngineInstallOptions(t *testing.T, osRelease string, installed *string, versionAfter string) (Options, *fakePackageRoot) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte(osRelease), 0o600); err != nil {
		t.Fatalf("写 os-release: %v", err)
	}
	root := &fakePackageRoot{installed: installed, versionAfter: versionAfter}
	cfg := EngineInstallConfig{
		OSReleasePath: path,
		LookPath:      func(string) (string, error) { return "/usr/bin/pkg", nil },
		Probe: func(manager, pkg string) (string, bool, error) {
			if *installed != "" && *installed == pkg {
				return versionAfter, true, nil
			}
			return "", false, nil
		},
	}
	return Options{GOOS: "linux", Root: root, EngineInstall: cfg}, root
}

func callInstall(t *testing.T, opts Options, params any) (json.RawMessage, *pluginapi.Error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("序列化参数: %v", err)
	}
	return Call("container.engine.install", raw, opts, nil)
}

// TestEngineInstallCloseSet 钉住闭集：三个引擎包放行，podman 与任意包名拒绝。
func TestEngineInstallCloseSet(t *testing.T) {
	for _, pkg := range EngineInstallPackages {
		if !engineInstallPackageAllowed(pkg) {
			t.Fatalf("闭集包 %q 应放行", pkg)
		}
	}
	for _, pkg := range []string{"podman", "openssh-server", "docker.io=1.2.3", "docker.io nginx"} {
		installed := ""
		opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "")
		_, perr := callInstall(t, opts, engineInstallParams{Package: pkg, Confirm: true})
		if perr == nil || perr.Code != pluginapi.E_UNSUPPORTED {
			t.Fatalf("闭集外 %q 应 E_UNSUPPORTED，实际 %+v", pkg, perr)
		}
		if len(root.calls) != 0 {
			t.Fatalf("闭集外 %q 不应执行任何 root 动作：%v", pkg, root.calls)
		}
	}
}

// TestEngineInstallDryRunDoesNotExecute：dry_run 只给包管理器/包名/命令/风险。
func TestEngineInstallDryRunDoesNotExecute(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=debian\n", &installed, "")
	raw, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", DryRun: true})
	if perr != nil {
		t.Fatalf("dry_run 失败: %v", perr)
	}
	var plan EngineInstallPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if !plan.Supported || plan.PackageManager != "apt" || plan.Package != "docker.io" {
		t.Fatalf("计划错误: %+v", plan)
	}
	if len(plan.Commands) != 2 || plan.Commands[0] != "apt-get update" ||
		plan.Commands[1] != "apt-get install -y --no-install-recommends docker.io" {
		t.Fatalf("命令计划错误: %v", plan.Commands)
	}
	if plan.Risk == "" {
		t.Fatal("dry_run 必须给出风险说明")
	}
	if len(root.calls) != 0 {
		t.Fatalf("dry_run 不得执行 root 动作：%v", root.calls)
	}
}

// TestEngineInstallExecutesUpdateThenInstall：调用序列、id、args 与回读证据。
func TestEngineInstallExecutesUpdateThenInstall(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "24.0.7-0ubuntu4")
	raw, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", Confirm: true})
	if perr != nil {
		t.Fatalf("install 失败: %v", perr)
	}
	var result EngineInstallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if !result.Executed || !result.Verified || result.VersionAfter != "24.0.7-0ubuntu4" {
		t.Fatalf("应执行并回读成功: %+v", result)
	}
	if len(root.calls) != 2 || root.calls[0].id != RootActionPkgAptUpdate || len(root.calls[0].args) != 0 ||
		root.calls[1].id != RootActionPkgAptInstall || len(root.calls[1].args) != 1 ||
		root.calls[1].args[0] != "docker.io" {
		t.Fatalf("动作调用序列错误: %+v", root.calls)
	}
}

// TestEngineInstallDNFUsesMakecache：RHEL 系走 dnf makecache → dnf install。
func TestEngineInstallDNFUsesMakecache(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", &installed, "5:27.1.1")
	raw, perr := callInstall(t, opts, engineInstallParams{Package: "docker-ce", Confirm: true})
	if perr != nil {
		t.Fatalf("dnf install 失败: %v", perr)
	}
	var result EngineInstallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if result.PackageManager != "dnf" || !result.Verified {
		t.Fatalf("应为 dnf 且回读成功: %+v", result)
	}
	if len(root.calls) != 2 || root.calls[0].id != RootActionPkgDNFMakeCache ||
		root.calls[1].id != RootActionPkgDNFInstall || root.calls[1].args[0] != "docker-ce" {
		t.Fatalf("dnf 动作调用错误: %+v", root.calls)
	}
}

// TestEngineInstallRejectsAlreadyInstalled：回滚按 package.remove 误删用户软件，装前必须拒装。
func TestEngineInstallRejectsAlreadyInstalled(t *testing.T) {
	installed := "docker.io"
	opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "24.0.7")
	_, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", Confirm: true})
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("已安装应 E_INVALID，实际 %+v", perr)
	}
	if len(root.calls) != 0 {
		t.Fatalf("被拒装不应执行动作: %v", root.calls)
	}
}

// TestEngineInstallRequiresConfirm：真实执行必须二次确认。
func TestEngineInstallRequiresConfirm(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "")
	_, perr := callInstall(t, opts, engineInstallParams{Package: "containerd.io"})
	if perr == nil || perr.Code != pluginapi.E_INVALID || !strings.Contains(perr.Message, "confirm=true") {
		t.Fatalf("缺 confirm 应 E_INVALID，实际 %+v", perr)
	}
	if len(root.calls) != 0 {
		t.Fatalf("缺 confirm 不应执行动作: %v", root.calls)
	}
}

// TestEngineInstallRequiresRootChannel：通道缺失 E_NEED_ROOT。
func TestEngineInstallRequiresRootChannel(t *testing.T) {
	installed := ""
	opts, _ := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "")
	opts.Root = nil
	_, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", Confirm: true})
	if perr == nil || perr.Code != pluginapi.E_NEED_ROOT {
		t.Fatalf("无通道应 E_NEED_ROOT，实际 %+v", perr)
	}
}

// TestEngineInstallUnchangedVersionNotSuccess：回读版本未变化不得报成功。
func TestEngineInstallUnchangedVersionNotSuccess(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "24.0.7")
	// 前探测报版本号但标记未安装；安装后回读同一版本 => 不得 verified。
	probeCalls := 0
	opts.EngineInstall.Probe = func(manager, pkg string) (string, bool, error) {
		probeCalls++
		if probeCalls == 1 {
			return "24.0.7", false, nil
		}
		return "24.0.7", true, nil
	}
	_, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", Confirm: true})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("版本未变应 E_UPSTREAM，实际 %+v", perr)
	}
	if len(root.calls) != 2 {
		t.Fatalf("安装动作已执行但结果不应成功：%v", root.calls)
	}
}

// TestEngineInstallUpstreamFailure：dnf 外部仓库缺包等非 0 退出码归 E_UPSTREAM。
func TestEngineInstallUpstreamFailure(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=rocky\nID_LIKE=rhel\n", &installed, "")
	root.installExit = 100
	root.installErr = nil
	_, perr := callInstall(t, opts, engineInstallParams{Package: "docker-ce", Confirm: true})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM || !strings.Contains(perr.Message, "外部仓库") {
		t.Fatalf("dnf 缺包应 E_UPSTREAM 且提示外部仓库，实际 %+v", perr)
	}
}

// TestEngineInstallPreservesKernelErrorCode：通道返回的 E_* 原样透传。
func TestEngineInstallPreservesKernelErrorCode(t *testing.T) {
	installed := ""
	opts, root := newEngineInstallOptions(t, "ID=ubuntu\n", &installed, "")
	root.installErr = errors.New(pluginapi.E_INVALID + ": 追加参数不合法")
	_, perr := callInstall(t, opts, engineInstallParams{Package: "docker.io", Confirm: true})
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("应透传内核 E_INVALID，实际 %+v", perr)
	}
}
