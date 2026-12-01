//go:build linux

// 真实 cgroup 用例：docker CLI 替身被生产 Client 拉起后 exec systemd-run --user
// --scope（同 PID 换映像），在带内存硬限额的 transient scope 里跑内存暴涨替身：
//
//	systemd-run --user --scope --unit=<name> \
//	  -p MemoryMax=32M -p MemorySwapMax=0 -p OOMPolicy=continue -- <hog> "$@"
//
// hog 先落三件证据（已执行 / 自身 PID / 未标记正常完成），再把 300 MiB 拉进内存：
// MemoryMax=32M 触发内核 memcg OOM，受害者（cgroup 内占内存最大的 hog）被内核
// SIGKILL。systemd-run --scope 对命令是 exec 而非 fork（本机 systemd 实测：scope
// 存活期间不存在 systemd-run 进程），hog 就是预检 / 生产 Client 的直接子进程——
// 内核 OOM 的 SIGKILL 直接落在 WaitStatus 上（壳层 $? 显示 137=128+9，Go 进程状态
// 为 signal: killed），生产 Client 把 stderr 原文映射为可读 E_UPSTREAM；scope 随
// 受害者退出被 systemd 回收，不留残留单元。
//
// SIGKILL 归因不用猜：用户 journal 里该 scope 单元会出现 systemd 记录的
// 「The kernel OOM killer killed some processes in this unit.」行，用例直接取该行
// 作证据；hog PID 从 /proc 消失与「正常完成」标记缺失共同排除正常退出路径。
//
// 可用性预检（与 requireDockerDaemon 同哲学）：先用同一形态的替身链直接真跑一次
// 最小 OOM，确认本机 systemd 用户 scope 能真正施加 MemoryMax=32M、内核 OOM 会
// SIGKILL 受害者、journal 能给出 OOM 归因行，才进生产断言；systemd 用户会话、
// 内存限额或 journal 不可用时 skip 并打印原文与复现命令——不让环境毛病伪装成
// 故障路径已验证。
package fault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realCgroupMemoryMax 是 scope 的内存硬上限（触发内核 memcg OOM 的限额）。
	realCgroupMemoryMax = "32M"

	// realCgroupHogBytes 是替身拉进内存的字节数，远超 32M 限额：越限时内核 OOM
	// 的受害者必然是 cgroup 内占内存最大的 hog shell（head/tr 只持有管道小缓冲）。
	realCgroupHogBytes = 300000000

	// realCgroupCallTimeout 是生产调用本用例替身的超时预算；OOM 路径亚秒返回，
	// 预算只兜底异常路径。
	realCgroupCallTimeout = 10 * time.Second

	// realCgroupEvidenceBudget 是 journal 归因行与 scope 回收两项轮询取证的总预算。
	realCgroupEvidenceBudget = 5 * time.Second
)

// TestRealDockerCLICgroupOom 真实 cgroup OOM：生产 Client 拉起的 docker 替身在
// systemd 用户 scope（MemoryMax=32M）内被内核 OOM SIGKILL，container.list 返回
// 可读 E_UPSTREAM 且无结果体，scope 无残留。
func TestRealDockerCLICgroupOom(t *testing.T) {
	requireContainerRealFault(t)
	systemdRun := requireContainerBin(t, "systemd-run",
		"复现命令：安装 systemd（systemd-run 为标准组件）后，在桌面会话内 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	journalctl := requireContainerBin(t, "journalctl",
		"复现命令：安装 systemd-journald（journalctl 为标准组件）后重试")
	ensureUserSessionEnv(t)

	// 统一命名：前缀与其它 fault 仓对齐，可枚举、可清理；pid+纳秒仍保证并发唯一。
	unitBase := newFaultScopeUnit("oom")
	registerFaultScopeCleanup(t, unitBase)
	stopUnit := stopScopeUnit(t)

	// 可用性预检：同一形态的替身链直接真跑一次最小 OOM（不经生产 Client），
	// 预检成功（内核 SIGKILL 终止，或 fork 模型变体的 128+SIGKILL=137）才进生产断言。
	probeUnit := unitBase + "-probe"
	probe := runCgroupOomProbe(t, systemdRun, probeUnit)
	stopUnit(probeUnit + ".scope")
	if !probe.sigKilled && probe.exitCode != 137 {
		skipContainerRealFault(t, fmt.Sprintf(
			"不可用环境：预检 scope OOM 未得到内核 SIGKILL（信号终止=%v、退出码 %d；原文末行：%s）；"+
				"复现命令：`systemd-run --user --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- /bin/sh -c 'HOG=$(head -c %d /dev/zero | tr \"\\0\" A)'` 应被信号终止（壳层 $? 为 137）",
			probe.sigKilled, probe.exitCode, containerLastLine(probe.output), probeUnit, realCgroupMemoryMax, realCgroupHogBytes))
	}
	if !journalHasOomKillLine(t, journalctl, probeUnit+".scope", realCgroupEvidenceBudget) {
		skipContainerRealFault(t, fmt.Sprintf(
			"不可用环境：用户 journal 未记录 scope %s 的内核 OOM killer 归因行（`journalctl --user -u %s`），无法把失败归因到真实内核 OOM；复现命令同上",
			probeUnit, probeUnit))
	}

	// 真实故障：生产 Client 经替身链把 hog 放进 MemoryMax=32M 的 scope。
	realUnit := unitBase
	evidenceDir := t.TempDir()
	marker := filepath.Join(evidenceDir, "hog-ran")
	pidFile := filepath.Join(evidenceDir, "hog-pid")
	cleanFile := filepath.Join(evidenceDir, "hog-clean")
	hog := writeDockerShim(t, fmt.Sprintf(
		"#!/bin/sh\nprintf started > %q\necho $$ > %q\nHOG=$(head -c %d /dev/zero | tr '\\0' 'A')\nprintf clean > %q\n",
		marker, pidFile, realCgroupHogBytes, cleanFile))
	wrapper := writeDockerShim(t, fmt.Sprintf(
		"#!/bin/sh\nexec %s --user --collect --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- %s \"$@\"\n",
		systemdRun, realUnit, realCgroupMemoryMax, hog))
	stopUnit(realUnit + ".scope") // 失败路径兜底：测试结束时强制清理真实 scope。

	raw, perr := callContainer("container.list", `{"all":true}`,
		containerop.Options{DockerBin: wrapper, Timeout: realCgroupCallTimeout})

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("docker 替身未执行到启动标记（%v）；生产调用结果：%s", err, describeError(perr))
	}
	if perr == nil {
		// 唯一可解释的成功形态：hog 正常退出（32M 限额未生效）→ 环境退化，skip。
		if _, statErr := os.Stat(cleanFile); statErr == nil {
			skipContainerRealFault(t, fmt.Sprintf(
				"不可用环境：hog 替身正常退出，内存暴涨未被 %s 限额拦下，未触发内核 OOM；"+
					"复现命令：`systemd-run --user --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- /bin/true` 后检查 LoadState 与 memory.events",
				realCgroupMemoryMax, realUnit, realCgroupMemoryMax))
		}
		t.Fatalf("scope 内替身已执行但 container.list 返回成功（结果=%s），预期内核 OOM SIGKILL", raw)
	}
	if raw != nil {
		t.Fatalf("内核 OOM 场景不应带结果体：%s", raw)
	}
	if perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("错误码=%q，期望 %q（message=%q）", perr.Code, pluginapi.E_UPSTREAM, perr.Message)
	}
	if !strings.Contains(perr.Message, "docker 命令失败") {
		t.Fatalf("错误信息不是可读的上游失败说明：%q", perr.Message)
	}
	if !strings.Contains(perr.Message, realUnit) {
		t.Fatalf("错误信息未保留 systemd-run 原文中的 scope 单元名 %q：%q", realUnit, perr.Message)
	}
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("内核 OOM 场景落到超时分支：%q", perr.Message)
	}
	if strings.Contains(perr.Message, "Docker daemon 不可达") {
		t.Fatalf("内核 OOM 场景落到 daemon 不可达分支：%q", perr.Message)
	}
	// SIGKILL 证据一：hog 未走完正常路径（「正常完成」标记缺失）。
	if _, err := os.Stat(cleanFile); !os.IsNotExist(err) {
		t.Fatalf("hog 标记了正常完成，失败不是内核 OOM SIGKILL（message=%q）", perr.Message)
	}
	// SIGKILL 证据二：受害者 PID 从 /proc 消失（内核 OOM 回收）。
	pid := mustReadPid(t, pidFile)
	if !waitProcGone(pid, realCgroupEvidenceBudget) {
		t.Fatalf("hog 进程 %d 仍存活：内核 OOM 未回收受害者（message=%q）", pid, perr.Message)
	}
	// SIGKILL 证据三（权威归因）：用户 journal 记录了 systemd 的内核 OOM killer 行。
	if !journalHasOomKillLine(t, journalctl, realUnit+".scope", realCgroupEvidenceBudget) {
		t.Fatalf("用户 journal 未记录 scope %s 的内核 OOM killer 归因行，无法证明 SIGKILL 来自内核 OOM（message=%q）",
			realUnit, perr.Message)
	}
	// 无残留：scope 单元必须已被 systemd 回收。
	waitScopeGone(t, realUnit+".scope", realCgroupEvidenceBudget)

	t.Logf("真实 cgroup OOM 证据：MemoryMax=%s scope 内 hog 进程 %d 被内核 OOM SIGKILL（journal 归因行已记录），"+
		"container.list 返回 %s（%q），结果体为空，scope %s 已回收（LoadState=not-found）",
		realCgroupMemoryMax, pid, perr.Code, perr.Message, realUnit)
}

// ensureUserSessionEnv 保证 systemd-run --user 能找到用户总线：测试 shell 常缺
// XDG_RUNTIME_DIR；/run/user/<uid> 存在时补上，已设置 XDG_RUNTIME_DIR 或
// DBUS_SESSION_BUS_ADDRESS 时不动，两者皆无则 skip。
func ensureUserSessionEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("XDG_RUNTIME_DIR") != "" || os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return
	}
	runtimeDir := fmt.Sprintf("/run/user/%d", os.Getuid())
	if _, err := os.Stat(runtimeDir); err != nil {
		skipContainerRealFault(t, fmt.Sprintf(
			"不可用环境：无 systemd 用户会话（XDG_RUNTIME_DIR 未设置、DBUS_SESSION_BUS_ADDRESS 未设置，且 %s 不存在：%v）；复现命令：在桌面会话内 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...",
			runtimeDir, err))
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
}

// oomProbeResult 是预检的退出形态判定。
type oomProbeResult struct {
	// sigKilled 表示预检子进程被 SIGKILL 终止：exec 模型下 systemd-run 即 hog 本体，
	// 内核 OOM 的 SIGKILL 直接落在 WaitStatus 上。
	sigKilled bool
	// exitCode 是正常退出码；信号终止 / 启动失败 / 超时时为 -1。
	exitCode int
	// output 是合并输出原文，供 skip 信息引用。
	output string
}

// runCgroupOomProbe 用与生产链同形态的替身（wrapper exec systemd-run --scope -- hog）
// 直接真跑一次最小 OOM。exec 模型的 systemd（本机实测）里 systemd-run 与 hog 同 PID，
// SIGKILL 表现为信号终止；fork 模型的 systemd 变体表现为正常退出 137（128+SIGKILL），
// 两种形态都作为「内核 OOM 已生效」的预检证据。
func runCgroupOomProbe(t *testing.T, systemdRun, unit string) oomProbeResult {
	t.Helper()
	evidenceDir := t.TempDir()
	hog := writeDockerShim(t, fmt.Sprintf(
		"#!/bin/sh\nprintf started > %q\necho $$ > %q\nHOG=$(head -c %d /dev/zero | tr '\\0' 'A')\nprintf clean > %q\n",
		filepath.Join(evidenceDir, "probe-ran"),
		filepath.Join(evidenceDir, "probe-pid"),
		realCgroupHogBytes,
		filepath.Join(evidenceDir, "probe-clean")))
	wrapper := writeDockerShim(t, fmt.Sprintf(
		"#!/bin/sh\nexec %s --user --collect --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- %s \"$@\"\n",
		systemdRun, unit, realCgroupMemoryMax, hog))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, wrapper).CombinedOutput()
	result := oomProbeResult{output: string(out)}
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		result.exitCode = -1
		result.output += "\n(预检 20s 超时未返回)"
	case errors.As(err, &exitErr):
		result.exitCode = exitErr.ExitCode()
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGKILL {
			result.sigKilled = true
		}
	case err != nil:
		result.exitCode = -1
		result.output += "\n(预检启动失败：" + err.Error() + ")"
	}
	return result
}

// journalHasOomKillLine 轮询用户 journal，确认该 scope 单元出现 systemd 记录的
// 内核 OOM killer 归因行（「The kernel OOM killer killed some processes in this
// unit.」），作为 SIGKILL 的权威证据；预算内未出现返回 false。
func journalHasOomKillLine(t *testing.T, journalctl, fullUnit string, budget time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(budget)
	var lastOut string
	for time.Now().Before(deadline) {
		out, err := exec.Command(journalctl, "--user", "-u", fullUnit, "--no-pager").CombinedOutput()
		if err == nil && strings.Contains(strings.ToLower(string(out)), "oom killer") {
			return true
		}
		lastOut = containerLastLine(string(out))
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("journal 轮询 %s 未命中 OOM 归因行（末次输出行：%s）", fullUnit, lastOut)
	return false
}

// waitScopeGone 轮询 systemctl --user show，确认 transient scope 单元已被 systemd
// 回收（LoadState=not-found），保证无残留单元。
func waitScopeGone(t *testing.T, fullUnit string, budget time.Duration) {
	t.Helper()
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 systemctl（%v），无法核验 scope 回收", err))
	}
	deadline := time.Now().Add(budget)
	var lastOut string
	for time.Now().Before(deadline) {
		out, runErr := exec.Command(systemctl, "--user", "show", fullUnit, "--property=LoadState").CombinedOutput()
		if runErr == nil && strings.Contains(string(out), "not-found") {
			return
		}
		lastOut = containerLastLine(string(out))
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("scope %s 未被回收（%s 内 LoadState 未到 not-found，末次输出行：%s）", fullUnit, budget, lastOut)
}

// stopScopeUnit 返回 best-effort 的 scope 清理函数（systemctl --user stop），
// 用于预检与真实 scope 的失败路径清理；systemctl 缺失时为空操作。
func stopScopeUnit(t *testing.T) func(string) {
	t.Helper()
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return func(string) {}
	}
	return func(fullUnit string) {
		_ = exec.Command(systemctl, "--user", "stop", fullUnit).Run()
		// stop 只停单元，不清 failed 记账；OOM 产物必须 reset-failed 才算收干净。
		// 幂等，失败不影响用例判定（收尾属基础设施，不是故障断言的一部分）。
		resetFailedFaultScope(fullUnit)
	}
}

// describeError 把可能为 nil 的协议错误格式化成短摘要，供失败信息引用。
func describeError(perr *pluginapi.Error) string {
	if perr == nil {
		return "成功（perr=nil）"
	}
	return fmt.Sprintf("%s（%q）", perr.Code, perr.Message)
}
