package containerop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 容器引擎包安装（D2 / ADR-0075）：沿用 ADR-0074 已裁决的 apt-get / dnf 受控形状，
// 包名只接受容器引擎闭集。插件自身不 exec 包管理器，只把「刷新索引 → 安装」两步
// 交给内核 root-action；执行后回读 dpkg-query / rpm 版本，未变化不得报成功。
//
// 安全口径：
//   - 闭集外（含 podman）E_UNSUPPORTED，不放宽为通用包名；
//   - 装前必须确认目标未安装（回滚目标是 package.remove，误装会删用户软件）；
//   - 写宿主动作在 info.json 声明 writes_host/target/purge_kind，进 changes.jsonl；
//   - 不提供引擎卸载方法，回滚由内核账本执行；装引擎 ≠ 容器编排（G-11 不做）。

// 包管理动作 id（与 info.json 逐字一致，root_action_declaration_test.go 守护）。
const (
	RootActionPkgAptUpdate    = "pkg-apt-update"
	RootActionPkgAptInstall   = "pkg-apt-install"
	RootActionPkgAptRemove    = "pkg-apt-remove"
	RootActionPkgDNFMakeCache = "pkg-dnf-makecache"
	RootActionPkgDNFInstall   = "pkg-dnf-install"
	RootActionPkgDNFRemove    = "pkg-dnf-remove"
)

// 包管理器标识。
const (
	engineManagerApt = "apt"
	engineManagerDNF = "dnf"
)

// RootPackageArgv 是包管理 root 动作的声明 argv（info.json 的唯一真源）。
// remove 形状只用于内核回滚执行，插件不暴露引擎卸载方法。
var RootPackageArgv = map[string][]string{
	RootActionPkgAptUpdate:    {"apt-get", "update"},
	RootActionPkgAptInstall:   {"apt-get", "install", "-y", "--no-install-recommends"},
	RootActionPkgAptRemove:    {"apt-get", "remove", "-y"},
	RootActionPkgDNFMakeCache: {"dnf", "makecache"},
	RootActionPkgDNFInstall:   {"dnf", "install", "-y"},
	RootActionPkgDNFRemove:    {"dnf", "remove", "-y"},
}

// EngineInstallPackages 是 ADR-0075 的容器引擎包闭集；podman 不在其中。
var EngineInstallPackages = []string{"docker.io", "docker-ce", "containerd.io"}

const engineInstallRisk = "安装会写入宿主系统（包 postinst / scriptlet 以 root 执行）；" +
	"成功后内核在 changes.jsonl 追加可回滚记录（package.remove）。" +
	"本能力不提供引擎卸载，回滚由内核执行；升级请用 container.engine.upgrade。"

// engineInstallParams 是 container.engine.install 的入参。
type engineInstallParams struct {
	Package string `json:"package"`
	DryRun  bool   `json:"dry_run"`
	Confirm bool   `json:"confirm"`
}

// EngineInstallPlan 是只读计划：dry_run 只返回它，不执行任何 root 动作。
type EngineInstallPlan struct {
	Package        string   `json:"package"`
	OSVersion      string   `json:"os_version,omitempty"`
	PackageManager string   `json:"package_manager"`
	Supported      bool     `json:"supported"`
	Installed      bool     `json:"installed"`
	CurrentVersion string   `json:"current_version,omitempty"`
	UpdateAction   string   `json:"update_action,omitempty"`
	InstallAction  string   `json:"install_action,omitempty"`
	RemoveAction   string   `json:"remove_action,omitempty"`
	Commands       []string `json:"commands"`
	Risk           string   `json:"risk"`
	BlockedReason  string   `json:"blocked_reason,omitempty"`
	ProbeError     string   `json:"probe_error,omitempty"`
	Hint           string   `json:"hint,omitempty"`
}

// EngineInstallResult 是真实执行结果：executed 表示命令退出 0，
// verified 才表示回读版本确实变化；两者分离，不把退出码当成功。
type EngineInstallResult struct {
	Package        string `json:"package"`
	PackageManager string `json:"package_manager"`
	Executed       bool   `json:"executed"`
	ExitCode       int    `json:"exit_code"`
	VersionBefore  string `json:"version_before,omitempty"`
	VersionAfter   string `json:"version_after,omitempty"`
	Verified       bool   `json:"verified"`
	Hint           string `json:"hint,omitempty"`
}

// EngineInstallConfig 是包管理探测的注入面（测试用；零值走系统默认）。
type EngineInstallConfig struct {
	// OSReleasePath 缺省 /etc/os-release。
	OSReleasePath string
	// LookPath 缺省 exec.LookPath。
	LookPath func(string) (string, error)
	// Probe 缺省通过 dpkg-query / rpm 查询；exit 1（未安装）归一为 installed=false。
	Probe func(manager, pkg string) (version string, installed bool, err error)
}

func (c EngineInstallConfig) lookPath() func(string) (string, error) {
	if c.LookPath != nil {
		return c.LookPath
	}
	return exec.LookPath
}

func (c EngineInstallConfig) probe() func(string, string) (string, bool, error) {
	if c.Probe != nil {
		return c.Probe
	}
	return systemEngineProbe
}

// callEngineInstall 处理 container.engine.install：闭集校验 → 计划 →
// dry_run 早退 / confirm 门禁 → 提权通道 → 刷新索引 → 安装 → 回读。
func (r *Runtime) callEngineInstall(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p engineInstallParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	pkg := strings.TrimSpace(p.Package)
	if pkg == "" {
		return nil, invalid("请用 package 指定要安装的容器引擎包（docker.io / docker-ce / containerd.io）")
	}
	if !engineInstallPackageAllowed(pkg) {
		return nil, unsupported(fmt.Sprintf("包 %q 不在容器引擎闭集内（允许：%s）；"+
			"podman 与任意包名均不受理（ADR-0075）", pkg, strings.Join(EngineInstallPackages, " / ")))
	}
	plan, perr := buildEngineInstallPlan(r.opts.EngineInstall, pkg)
	if perr != nil {
		return nil, perr
	}
	if p.DryRun {
		return encode(plan)
	}
	if !plan.Supported {
		reason := plan.BlockedReason
		if reason == "" {
			reason = "当前系统不支持容器引擎包安装"
		}
		return nil, unsupported(reason)
	}
	if plan.ProbeError != "" {
		return nil, upstream("装前无法确认目标引擎包的安装状态，拒绝执行：" + plan.ProbeError)
	}
	if plan.Installed {
		return nil, invalid(fmt.Sprintf("软件包 %s 已安装（版本 %s）；如需升级请使用 container.engine.upgrade",
			pkg, plan.CurrentVersion))
	}
	if !p.Confirm {
		return nil, invalid("安装容器引擎会写入宿主系统，需要二次确认：请传 confirm=true 后重试")
	}
	if r.opts.Root == nil {
		return nil, &pluginapi.Error{Code: pluginapi.E_NEED_ROOT,
			Message: "插件未获得内核 root-action 通道，无法安装容器引擎；" +
				"请由内核注入 KORE_KERNEL_SOCK / KORE_PLUGIN_TOKEN / KORE_PLUGIN_ID 后重试"}
	}
	return executeEngineInstall(r.opts.Root, r.opts.EngineInstall, plan)
}

// buildEngineInstallPlan 探测发行版与包管理器，选出目标包并给出可审阅步骤。
func buildEngineInstallPlan(cfg EngineInstallConfig, pkg string) (EngineInstallPlan, *pluginapi.Error) {
	plan := EngineInstallPlan{Package: pkg, Commands: []string{}, Risk: engineInstallRisk}
	id, version, idLike, err := readEngineOSRelease(cfg)
	plan.OSVersion = version
	plan.PackageManager = enginePackageManagerFor(id, idLike)
	if err != nil {
		plan.BlockedReason = "无法读取 /etc/os-release: " + err.Error()
		return plan, nil
	}
	if plan.PackageManager == "" {
		plan.BlockedReason = fmt.Sprintf("无法识别的发行版 %q（仅支持 apt / dnf 系）", id)
		return plan, nil
	}
	bin := engineManagerBinary(plan.PackageManager)
	if _, err := cfg.lookPath()(bin); err != nil {
		plan.BlockedReason = fmt.Sprintf("未找到 %s（包管理器不可用）", bin)
		return plan, nil
	}
	plan.Supported = true
	plan.UpdateAction, plan.InstallAction, plan.RemoveAction = enginePackageActionIDs(plan.PackageManager)
	plan.Commands = []string{
		engineUpdateCommand(plan.PackageManager),
		engineInstallCommand(plan.PackageManager, pkg),
	}
	current, installed, probeErr := cfg.probe()(plan.PackageManager, pkg)
	if probeErr != nil {
		plan.ProbeError = probeErr.Error()
		return plan, nil
	}
	plan.Installed = installed
	plan.CurrentVersion = current
	if installed {
		plan.Hint = "目标引擎包已安装；如需升级请使用 container.engine.upgrade。"
	}
	return plan, nil
}

// executeEngineInstall 执行「刷新索引 → 安装 → 回读版本」；任一步失败都不报成功。
func executeEngineInstall(root RootAction, cfg EngineInstallConfig, plan EngineInstallPlan) (json.RawMessage, *pluginapi.Error) {
	result := EngineInstallResult{
		Package: plan.Package, PackageManager: plan.PackageManager, VersionBefore: plan.CurrentVersion,
	}
	ctx := context.Background()

	// 先刷新索引：包列表过期会让安装落到旧版本，回读时才发现不一致。
	if out, err := root.RunRootAction(ctx, plan.UpdateAction, nil); err != nil {
		return nil, engineRootError(plan.UpdateAction, err)
	} else if out.ExitCode != 0 {
		return nil, upstream(fmt.Sprintf("%s 刷新索引失败，退出码 %d", plan.UpdateAction, out.ExitCode))
	}

	out, err := root.RunRootAction(ctx, plan.InstallAction, []string{plan.Package})
	result.ExitCode = out.ExitCode
	if err != nil {
		return nil, engineRootError(plan.InstallAction, err)
	}
	if out.ExitCode != 0 {
		message := fmt.Sprintf("%s %s 退出码 %d", plan.InstallAction, plan.Package, out.ExitCode)
		if detail := strings.TrimSpace(out.Stderr); detail != "" {
			message += "（" + truncateRunes(detail, 300) + "）"
		}
		if plan.PackageManager == engineManagerDNF {
			message += "；dnf 外部仓库（如 docker-ce 仓库）可能未配置或缺包，请先配置仓库后重试"
		}
		return nil, upstream(message)
	}
	result.Executed = true

	version, installed, probeErr := cfg.probe()(plan.PackageManager, plan.Package)
	result.VersionAfter = version
	if probeErr != nil {
		return nil, upstream("已执行 " + plan.InstallAction + "，但回读包版本失败：" + probeErr.Error())
	}
	if !installed || strings.TrimSpace(version) == "" {
		return nil, upstream(fmt.Sprintf("已执行 %s，但回读显示 %s 未安装或版本为空；不把命令退出 0 当作安装成功",
			plan.InstallAction, plan.Package))
	}
	if version == plan.CurrentVersion {
		result.Verified = false
		return nil, upstream(fmt.Sprintf("已执行 %s，但回读版本 %s 与安装前相同；不报告安装成功",
			plan.InstallAction, version))
	}
	result.Verified = true
	result.Hint = "引擎包已安装并回读确认。启动 / 重启引擎请用 container.engine.start / container.engine.restart；" +
		"本能力不提供引擎卸载，回滚由内核 changes.jsonl 的 package.remove 执行。"
	return encode(result)
}

// engineRootError 保留内核 E_* 错误码，其余归 E_UPSTREAM。
func engineRootError(actionID string, err error) *pluginapi.Error {
	message := err.Error()
	for _, code := range []string{pluginapi.E_NEED_ROOT, pluginapi.E_UNSUPPORTED,
		pluginapi.E_INVALID, pluginapi.E_UNAUTHORIZED, pluginapi.E_UPSTREAM} {
		if strings.HasPrefix(message, code) {
			return &pluginapi.Error{Code: code, Message: message}
		}
	}
	return upstream("执行 " + actionID + " 失败: " + truncateRunes(message, 300))
}

func engineInstallPackageAllowed(pkg string) bool {
	for _, candidate := range EngineInstallPackages {
		if pkg == candidate {
			return true
		}
	}
	return false
}

// readEngineOSRelease 读取 ID / VERSION_ID / ID_LIKE。
func readEngineOSRelease(cfg EngineInstallConfig) (id, version, idLike string, err error) {
	path := strings.TrimSpace(cfg.OSReleasePath)
	if path == "" {
		path = "/etc/os-release"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		switch key {
		case "ID":
			id = value
		case "VERSION_ID":
			version = value
		case "ID_LIKE":
			idLike = value
		}
	}
	if id == "" {
		return "", "", "", fmt.Errorf("缺少 ID 字段")
	}
	return id, version, idLike, nil
}

// enginePackageManagerFor 把发行版映射到包管理器；空串表示不支持。
func enginePackageManagerFor(id, idLike string) string {
	fields := append([]string{strings.ToLower(id)}, strings.Fields(strings.ToLower(idLike))...)
	for _, field := range fields {
		switch field {
		case "debian", "ubuntu", "linuxmint", "raspbian", "kali":
			return engineManagerApt
		case "rhel", "centos", "rocky", "almalinux", "fedora", "openeuler", "anolis", "ol":
			return engineManagerDNF
		}
	}
	return ""
}

func engineManagerBinary(manager string) string {
	if manager == engineManagerDNF {
		return "dnf"
	}
	return "apt-get"
}

func enginePackageActionIDs(manager string) (update, install, remove string) {
	if manager == engineManagerDNF {
		return RootActionPkgDNFMakeCache, RootActionPkgDNFInstall, RootActionPkgDNFRemove
	}
	return RootActionPkgAptUpdate, RootActionPkgAptInstall, RootActionPkgAptRemove
}

// 下面两条命令只用于 dry_run 展示，不参与执行。
func engineUpdateCommand(manager string) string {
	if manager == engineManagerDNF {
		return "dnf makecache"
	}
	return "apt-get update"
}

func engineInstallCommand(manager, pkg string) string {
	if manager == engineManagerDNF {
		return "dnf install -y " + pkg
	}
	return "apt-get install -y --no-install-recommends " + pkg
}

// systemEngineProbe 通过发行版包数据库只读查询版本；exit 1 归一为未安装。
func systemEngineProbe(manager, pkg string) (string, bool, error) {
	bin := "dpkg-query"
	args := []string{"-W", "-f=${Version}", pkg}
	if manager == engineManagerDNF {
		bin = "rpm"
		args = []string{"-q", "--qf", "%{VERSION}-%{RELEASE}", pkg}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("%s 查询 %s 失败: %v", bin, pkg, err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", false, fmt.Errorf("%s 查询 %s 返回空版本", bin, pkg)
	}
	return version, true, nil
}
