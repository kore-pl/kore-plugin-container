package containerop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 容器引擎生命周期（D1 版本发现 / D5 启停 / D10 升级）。
//
// 边界与容器方法一致：
//   - 读（版本 / 运行状态 / 开机自启）走插件进程自身的低权命令，不需要 root；
//   - 启停由内核 root-action 通道执行 `systemctl <动词> <unit>`（unit 走受控 Tail，
//     受保护单元在形状层拒绝），插件不自行 sudo；
//   - 升级只给**计划与可复制命令**，不代执行：ADR-0022 形状表没有包管理器，
//     插件无法在不扩内核形状的前提下真正升级引擎。

const (
	// DefaultDockerUnit 是 docker 引擎的缺省 systemd 单元名。
	DefaultDockerUnit = "docker"
	// DefaultDockerConfigPath 是引擎配置文件的常见位置（只用于展示，不读不写）。
	DefaultDockerConfigPath = "/etc/docker/daemon.json"
	// maxEngineOutput 是单条引擎探测命令的 stdout 保留上限。
	maxEngineOutput = 256 << 10
)

// RootAction 是容器插件对内核提权通道的调用面（ADR-0018 / ADR-0049）。
type RootAction interface {
	// RunRootAction 执行 info.json 声明过的动作，返回输出与退出码。
	RunRootAction(ctx context.Context, actionID string, args []string) (RootActionOutput, error)
}

// RootActionOutput 是内核 root-action 执行结果。
type RootActionOutput struct {
	// Stdout / Stderr 是内核采集的输出（内核侧已截断）。
	Stdout string
	// Stderr 是失败时的原始输出，用于可操作提示。
	Stderr string
	// ExitCode 是被调命令的真实退出码；-1 表示启动失败或超时被 kill。
	ExitCode int
}

// 声明的 root 动作 id（与 info.json 逐字一致，测试守护）。
const (
	RootActionSystemctlStart   = "systemctl-start"
	RootActionSystemctlStop    = "systemctl-stop"
	RootActionSystemctlRestart = "systemctl-restart"
)

// RootSystemctlArgv 是各 root 动作的声明 argv（info.json 的唯一真源，测试逐字比对）。
var RootSystemctlArgv = map[string][]string{
	RootActionSystemctlStart:   {"systemctl", "start"},
	RootActionSystemctlStop:    {"systemctl", "stop"},
	RootActionSystemctlRestart: {"systemctl", "restart"},
}

// EngineUnitAllowed 是允许控制/查询的引擎单元白名单。
//
// 不允许任意 unit：容器插件只管理容器引擎，不承担通用服务管理（那是 service 插件）。
var EngineUnitAllowed = map[string]bool{
	"docker":             true,
	"docker.service":     true,
	"containerd":         true,
	"containerd.service": true,
}

// EngineInfo 是 container.engine 的结果（D1 版本发现 + D5 运行状态）。
type EngineInfo struct {
	// Available 表示 docker CLI 与 daemon 都可用。
	Available bool `json:"available"`
	// CLIVersion 是 docker CLI 版本（不需要 daemon）。
	CLIVersion string `json:"cli_version"`
	// EngineVersion 是 dockerd 版本（daemon 不可达时为空）。
	EngineVersion string `json:"engine_version"`
	// APIVersion 是 daemon API 版本。
	APIVersion string `json:"api_version"`
	// OS / Arch 是引擎运行平台。
	OS   string `json:"os"`
	Arch string `json:"arch"`
	// StorageDriver / CgroupVersion / Rootless 是运行期形态。
	StorageDriver string `json:"storage_driver"`
	CgroupVersion string `json:"cgroup_version"`
	Rootless      bool   `json:"rootless"`
	// Unit 是探测/控制使用的 systemd 单元。
	Unit string `json:"unit"`
	// Active / Enabled 是单元运行态与开机自启态。
	Active  bool `json:"active"`
	Enabled bool `json:"enabled"`
	// ConfigPath 是引擎配置文件常见位置（只展示，不读写）。
	ConfigPath string `json:"config_path"`
	// Containers / Images 是引擎侧资源计数（拿不到为 0）。
	Containers int `json:"containers"`
	Images     int `json:"images"`
	// InstallHint 是引擎缺失时的安装建议。
	InstallHint string `json:"install_hint,omitempty"`
	// Hint 是本次探测的降级说明与下一步。
	Hint string `json:"hint,omitempty"`
	// ErrorCode 是机器可读状态：docker_missing / need_root / daemon_unreachable。
	ErrorCode string `json:"error_code,omitempty"`
}

// EngineUpgrade 是 container.engine.upgrade 的结果：只给计划，不代执行。
type EngineUpgrade struct {
	// Manager 是发现的包管理器：apt / dnf / unknown。
	Manager string `json:"manager"`
	// Package 是判断出需要升级的包名；无法判断为空。
	Package string `json:"package"`
	// Installed / Candidate 是包管理器报告的本机/候选版本。
	Installed string `json:"installed"`
	Candidate string `json:"candidate"`
	// Upgradable 表示包管理器给出可升级候选。
	Upgradable bool `json:"upgradable"`
	// Commands 是可直接复制的升级命令。
	Commands []string `json:"commands"`
	// Executed 恒为 false：插件不代执行包管理器（形状表无该命令）。
	Executed bool `json:"executed"`
	// Hint 是执行方式与风险说明。
	Hint string `json:"hint"`
}

// EngineActionResult 是 engine.start/stop/restart 的结果。
type EngineActionResult struct {
	Unit    string `json:"unit"`
	Action  string `json:"action"`
	OK      bool   `json:"ok"`
	Active  bool   `json:"active"`
	Enabled bool   `json:"enabled"`
	// EngineVersion 是动作后重新探测到的版本（尽力，拿不到为空）。
	EngineVersion string `json:"engine_version"`
	// Hint 是可操作提示。
	Hint string `json:"hint,omitempty"`
}

// EngineDriver 是引擎生命周期的执行面：生产是本机 CLI + 内核提权通道，测试可注入假数据。
type EngineDriver interface {
	// Info 探测引擎版本与运行状态（不返回错误，失败信息在结果里）。
	Info(ctx context.Context) EngineInfo
	// Upgrade 给出引擎升级计划（不执行）。
	Upgrade(ctx context.Context) EngineUpgrade
	// Control 启停引擎单元（start / stop / restart）。
	Control(ctx context.Context, action, unit string) error
}

// Engine 是本机 docker 引擎的生命周期实现。
type Engine struct {
	bin     string
	timeout time.Duration
	root    RootAction
}

// NewEngine 构造引擎执行面；root 为 nil 表示提权通道未注入（启停按 E_NEED_ROOT 降级）。
func NewEngine(bin string, timeout time.Duration, root RootAction) *Engine {
	if bin == "" {
		bin = DefaultDockerBin
	}
	if timeout <= 0 {
		timeout = DefaultDockerTimeout
	}
	return &Engine{bin: bin, timeout: timeout, root: root}
}

// Info 探测引擎版本、运行态与资源计数。
func (e *Engine) Info(ctx context.Context) EngineInfo {
	info := EngineInfo{
		Unit:       DefaultDockerUnit,
		ConfigPath: DefaultDockerConfigPath,
	}
	info.Active = e.serviceState(ctx, info.Unit, "is-active") == "active"
	info.Enabled = e.serviceState(ctx, info.Unit, "is-enabled") == "enabled"

	cliOut, _, err := e.run(ctx, e.bin, "--version")
	if err != nil {
		info.ErrorCode = "docker_missing"
		info.InstallHint = "安装 Docker 引擎：Ubuntu/Debian `sudo apt-get install -y docker.io`；" +
			"RHEL/CentOS `sudo dnf install -y docker-ce`（需先配置 docker-ce 仓库）。" +
			"安装后确认 `docker version` 能连上 daemon。"
		info.Hint = "未找到 docker 命令行：容器引擎未安装或不在 PATH（可用 " + EnvDockerBin + " 指定绝对路径）。"
		return info
	}
	info.CLIVersion = parseDockerCLIVersion(cliOut)

	versionOut, versionErr := e.runStdout(ctx, e.bin, "version", "--format", "{{json .}}")
	if versionErr != nil {
		code, hint := engineProbeFailure(versionErr)
		info.ErrorCode = code
		info.Hint = hint
		return info
	}
	info.Available = true
	clientVersion, serverVersion, apiVersion := parseDockerVersion(versionOut)
	if info.CLIVersion == "" {
		info.CLIVersion = clientVersion
	}
	info.EngineVersion = serverVersion
	info.APIVersion = apiVersion

	// docker info 只在 daemon 可用时调用；失败不影响版本结论。
	if infoOut, err := e.runStdout(ctx, e.bin, "info", "--format", "{{json .}}"); err == nil {
		parsed := parseDockerInfo(infoOut)
		info.StorageDriver = parsed.Driver
		info.CgroupVersion = parsed.CgroupVersion
		info.Rootless = parsed.Rootless
		info.OS = parsed.OSType
		info.Arch = parsed.Architecture
		info.Containers = parsed.Containers
		info.Images = parsed.Images
	}
	if !info.Active {
		info.Hint = "引擎 daemon 可用但 systemd 单元 " + info.Unit + " 未处于 active（可能是 rootless 或直接启动的 dockerd）。"
	}
	return info
}

// Upgrade 通过只读的包管理器查询给出版本与升级命令，绝不代执行。
func (e *Engine) Upgrade(ctx context.Context) EngineUpgrade {
	info := e.Info(ctx)
	result := EngineUpgrade{
		Installed: info.EngineVersion,
		Executed:  false,
	}
	switch {
	case lookPathOK("apt-cache") && lookPathOK("apt-get"):
		result.Manager = "apt"
		if policy, ok := aptEnginePolicy(ctx, e); ok {
			result.Package = policy.Package
			if policy.Installed != "" {
				result.Installed = policy.Installed
			}
			result.Candidate = policy.Candidate
			result.Upgradable = policy.Candidate != "" && policy.Candidate != policy.Installed &&
				policy.Candidate != "(none)" && policy.Installed != ""
		}
		pkg := result.Package
		if pkg == "" {
			pkg = "docker.io"
		}
		result.Commands = []string{
			"sudo apt-get update",
			"sudo apt-get install -y --only-upgrade " + pkg,
			"sudo systemctl restart " + DefaultDockerUnit,
		}
	case lookPathOK("dnf"):
		result.Manager = "dnf"
		pkg := "docker-ce"
		if installed := e.dnfInstalledPackage(ctx); installed != "" {
			pkg = installed
		}
		result.Package = pkg
		if candidate := e.dnfCandidate(ctx, pkg); candidate != "" {
			result.Candidate = candidate
			result.Upgradable = result.Installed != "" && candidate != result.Installed
		}
		result.Commands = []string{
			"sudo dnf upgrade -y " + pkg,
			"sudo systemctl restart " + DefaultDockerUnit,
		}
	default:
		result.Manager = "unknown"
		result.Commands = []string{
			"# 用发行版包管理器升级 docker 引擎",
			"sudo systemctl restart " + DefaultDockerUnit,
		}
	}
	result.Hint = "升级只给计划与可复制命令，插件不代执行：内核 root-action 形状表没有包管理器，" +
		"无法在不扩展内核形状的前提下升级引擎。" +
		"升级会重启 dockerd，正在运行的容器会短暂中断；生产环境请先确认容器重启策略。"
	return result
}

// Control 经内核提权通道执行 `systemctl <action> <unit>`。
func (e *Engine) Control(ctx context.Context, action, unit string) error {
	if !EngineUnitAllowed[unit] {
		return opErrorf(pluginapi.E_INVALID, "不支持的引擎单元 %q：只允许 docker / docker.service / containerd", unit)
	}
	actionID := ""
	switch action {
	case "start":
		actionID = RootActionSystemctlStart
	case "stop":
		actionID = RootActionSystemctlStop
	case "restart":
		actionID = RootActionSystemctlRestart
	default:
		return opErrorf(pluginapi.E_INVALID, "未知引擎动作 %q：只允许 start / stop / restart", action)
	}
	if e.root == nil {
		return opErrorf(pluginapi.E_NEED_ROOT,
			"引擎启停需要内核提权通道：请用 sudo 启动 kored（内核以 uid=0 执行声明过的 root_actions），"+
				"或手工执行 sudo systemctl %s %s；插件进程不会自行 sudo", action, unit)
	}
	out, err := e.root.RunRootAction(ctx, actionID, []string{unit})
	if err != nil {
		if strings.Contains(err.Error(), pluginapi.E_NEED_ROOT) {
			return opErrorf(pluginapi.E_NEED_ROOT,
				"系统未授权停止/启动容器引擎：请用 sudo 启动 kored，或手工执行 sudo systemctl %s %s（%s）",
				action, unit, truncateRunes(err.Error(), 300))
		}
		return opErrorf(pluginapi.E_UPSTREAM, "调用内核 root-action 失败（%s）", truncateRunes(err.Error(), 300))
	}
	if out.ExitCode != 0 {
		message := strings.TrimSpace(out.Stderr)
		if message == "" {
			message = strings.TrimSpace(out.Stdout)
		}
		return opErrorf(pluginapi.E_UPSTREAM, "systemctl %s %s 退出码 %d（%s）",
			action, unit, out.ExitCode, truncateRunes(message, 300))
	}
	return nil
}

// run 执行一条命令，返回 stdout / stderr 与错误（超时统一转 E_UPSTREAM）。
func (e *Engine) run(ctx context.Context, name string, args ...string) (string, string, error) {
	runCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return "", "", opErrorf(pluginapi.E_UPSTREAM, "%s 超时（%s），已终止", name, e.timeout)
	}
	out := stdout.String()
	if len(out) > maxEngineOutput {
		out = out[:maxEngineOutput]
	}
	return out, stderr.String(), runErr
}

// runStdout 只关心 stdout；失败时把 stderr 拼进错误，供上层分类。
func (e *Engine) runStdout(ctx context.Context, name string, args ...string) (string, error) {
	out, stderr, err := e.run(ctx, name, args...)
	if err != nil {
		text := strings.TrimSpace(stderr)
		if text == "" {
			text = err.Error()
		}
		return "", errors.New(sanitizeStderr(text))
	}
	return out, nil
}

// serviceState 执行 systemctl 只读查询并返回首行（失败返回空串）。
func (e *Engine) serviceState(ctx context.Context, unit, verb string) string {
	out, _, err := e.run(ctx, "systemctl", verb, unit)
	if err != nil && strings.TrimSpace(out) == "" {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
}

// dnfInstalledPackage 判断 docker 引擎来自 docker-ce 还是 docker。
func (e *Engine) dnfInstalledPackage(ctx context.Context) string {
	for _, pkg := range []string{"docker-ce", "docker"} {
		if out, _, err := e.run(ctx, "rpm", "-q", pkg); err == nil && strings.TrimSpace(out) != "" {
			return pkg
		}
	}
	return ""
}

// dnfCandidate 读取可升级版本（只读查询，失败返回空串）。
func (e *Engine) dnfCandidate(ctx context.Context, pkg string) string {
	out, _, err := e.run(ctx, "dnf", "-q", "list", "--available", pkg)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == pkg {
			return fields[1]
		}
	}
	return ""
}

// lookPathOK 判断命令是否在 PATH 内。
func lookPathOK(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// engineProbeFailure 把 daemon 探测失败映射为机器可读状态与可操作提示。
func engineProbeFailure(err error) (string, string) {
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "permission denied") &&
		(strings.Contains(lower, "docker.sock") || strings.Contains(lower, "unix:///var/run/docker")):
		return "need_root", "无权访问 Docker socket：请由管理员通过内核提权通道（root_actions）授权，" +
			"或按最小权限原则配置；容器插件不会自行 sudo。"
	case isDockerConnectFailure(lower):
		return "daemon_unreachable", "Docker daemon 不可达：请启动 dockerd（常见发行版 `systemctl start docker`，" +
			"rootless 用 `systemctl --user start docker`），并检查 DOCKER_HOST / docker context。"
	default:
		return "daemon_unreachable", "docker version 执行失败：" + truncateRunes(err.Error(), 300)
	}
}

// dockerCLIVersionRE 从 `Docker version 27.1.1, build 6312585` 提取版本号。
var dockerCLIVersionRE = regexp.MustCompile(`(?i)docker\s+version\s+([0-9][^\s,]*)`)

// parseDockerCLIVersion 提取 CLI 版本。
func parseDockerCLIVersion(out string) string {
	if match := dockerCLIVersionRE.FindStringSubmatch(out); match != nil {
		return match[1]
	}
	return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
}

// dockerVersionPayload 是 `docker version --format '{{json .}}'` 的结果子集。
type dockerVersionPayload struct {
	Client struct {
		Version    string `json:"Version"`
		APIVersion string `json:"APIVersion"`
	} `json:"Client"`
	Server struct {
		Version    string `json:"Version"`
		APIVersion string `json:"APIVersion"`
	} `json:"Server"`
}

// parseDockerVersion 提取 Client/Server 版本与 API 版本。
func parseDockerVersion(raw string) (client, server, api string) {
	var payload dockerVersionPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return "", "", ""
	}
	api = payload.Server.APIVersion
	if api == "" {
		api = payload.Client.APIVersion
	}
	return payload.Client.Version, payload.Server.Version, api
}

// dockerInfoPayload 是 `docker info --format '{{json .}}'` 的结果子集。
type dockerInfoPayload struct {
	ServerVersion string `json:"ServerVersion"`
	Driver        string `json:"Driver"`
	CgroupVersion string `json:"CgroupVersion"`
	Architecture  string `json:"Architecture"`
	OSType        string `json:"OSType"`
	Rootless      bool   `json:"Rootless"`
	Containers    int    `json:"Containers"`
	Images        int    `json:"Images"`
}

// parseDockerInfo 解析 docker info JSON。
func parseDockerInfo(raw string) dockerInfoPayload {
	var payload dockerInfoPayload
	_ = json.Unmarshal([]byte(raw), &payload)
	return payload
}

// aptPolicyEntry 是一条 `apt-cache policy` 输出。
type aptPolicyEntry struct {
	Package   string
	Installed string
	Candidate string
}

// parseAptPolicy 解析 `apt-cache policy <pkg...>` 的块状输出。
func parseAptPolicy(out string) []aptPolicyEntry {
	entries := make([]aptPolicyEntry, 0, 2)
	var current *aptPolicyEntry
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			if !strings.HasSuffix(strings.TrimSpace(line), ":") {
				continue
			}
			entries = append(entries, aptPolicyEntry{Package: strings.TrimSuffix(strings.TrimSpace(line), ":")})
			current = &entries[len(entries)-1]
			continue
		}
		if current == nil {
			continue
		}
		fields := strings.SplitN(strings.TrimSpace(line), ":", 2)
		if len(fields) != 2 {
			continue
		}
		key, value := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
		switch key {
		case "Installed":
			current.Installed = value
		case "Candidate":
			current.Candidate = value
		}
	}
	return entries
}

// aptEnginePolicy 查询本机 docker 包的已装/候选版本（只读）。优先 docker-ce，其次 docker.io。
func aptEnginePolicy(ctx context.Context, e *Engine) (aptPolicyEntry, bool) {
	out, _, err := e.run(ctx, "apt-cache", "policy", "docker-ce", "docker.io")
	if err != nil {
		return aptPolicyEntry{}, false
	}
	entries := parseAptPolicy(out)
	fallback := aptPolicyEntry{}
	for _, entry := range entries {
		if entry.Installed == "" || entry.Installed == "(none)" {
			if fallback.Package == "" {
				fallback = entry
			}
			continue
		}
		return entry, true
	}
	if fallback.Package != "" {
		return fallback, true
	}
	return aptPolicyEntry{}, false
}

// 编译期断言：Engine 实现 EngineDriver。
var _ EngineDriver = (*Engine)(nil)
