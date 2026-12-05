//go:build linux

// 真实故障套件（task-138）的公共夹具：环境门控、skip 打印、真实 docker 调用与小工具。
//
// 容器插件的执行面是本机 docker CLI，真实故障落在五个边界上：daemon 不可达
// （错误 DOCKER_HOST）、真实容器停机（alpine 运行中被 stop）、docker CLI 子进程
// 被 SIGKILL、docker CLI 子进程超时被生产预算终止并回收、systemd 用户 scope 内存
// 限额的 memory.high 软限（节流，不制造内核 OOM）。五类都由 KORE_REAL_FAULT=1 门控：未开启时 `go test ./tests/fault/...`
// 只跑进程内注入用例，真实用例逐条打印 skip 原因后跳过——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realDockerTimeout 是真实用例单条 docker 命令的超时预算；
	// 比生产缺省 20s 短，但足够覆盖 alpine 启停与 stats 采样。
	realDockerTimeout = 15 * time.Second
)

// requireContainerRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireContainerRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实 docker daemon/真实容器/真实 SIGKILL 子进程）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipContainerRealFault 打印不可用环境的原因（含复现命令与原文）并跳过当前用例。
func skipContainerRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireContainerBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireContainerBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// requireDockerDaemon 确认 daemon 可用；不可用时 skip——真实用例不能用「本来就连不上」
// 的宿主通过，那会把环境毛病伪装成故障路径已验证。
func requireDockerDaemon(t *testing.T, docker string) {
	t.Helper()
	out, err := exec.Command(docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput()
	if err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：docker daemon 不可用（%v；原文：%s）",
			err, containerLastLine(string(out))))
	}
}

// requireDockerImage 确认本机已预置镜像；不联网拉取，缺失时 skip 并给出拉取命令。
func requireDockerImage(t *testing.T, docker, image string) {
	t.Helper()
	out, err := exec.Command(docker, "image", "inspect", "--format", "{{.Id}}", image).CombinedOutput()
	if err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：本机无 %s 镜像（%v；原文：%s）；复现命令 `docker pull %s`",
			image, err, containerLastLine(string(out)), image))
	}
}

// containerLastLine 取命令输出的最后一行，避免大段原文刷屏。
func containerLastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}

// containerRealOptions 构造走生产 docker CLI 执行面的运行期配置（exec 传 nil）。
func containerRealOptions(docker string) containerop.Options {
	return containerop.Options{DockerBin: docker, Timeout: realDockerTimeout}
}

// callContainer 调一次插件方法，exec 传 nil 表示使用生产 Client（本机 docker CLI）。
func callContainer(method, params string, opts containerop.Options) (json.RawMessage, *pluginapi.Error) {
	return containerop.Call(method, json.RawMessage(params), opts, nil)
}

// containerErrorReason 读取结构化错误的 detail.reason；没有 detail 时返回空串。
func containerErrorReason(t *testing.T, perr *pluginapi.Error) string {
	t.Helper()
	if len(perr.Detail) == 0 {
		return ""
	}
	var detail struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(perr.Detail, &detail); err != nil {
		t.Fatalf("错误 detail 不是合法 JSON：%v（原文：%s）", err, perr.Detail)
	}
	return detail.Reason
}

// dockerRunning 读取容器真实运行状态（docker inspect，不经过插件）。
func dockerRunning(docker, name string) (bool, error) {
	out, err := exec.Command(docker, "inspect", "--format", "{{.State.Running}}", name).Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// waitDockerRunning 在预算内等待容器进入期望运行状态；超时即失败。
// 断言用 docker 自身状态取证，不复用插件返回值，避免「插件自说自话」。
func waitDockerRunning(t *testing.T, docker, name string, want bool, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	var lastErr error
	for time.Now().Before(deadline) {
		running, err := dockerRunning(docker, name)
		if err == nil && running == want {
			return
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待容器 %s 进入 running=%v 超时（%s；最后一次错误：%v）", name, want, budget, lastErr)
}

// freeTCPPort 取一个当前空闲的 127.0.0.1 TCP 端口，用于制造「连接被拒」的 DOCKER_HOST。
func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请空闲端口失败：%v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("释放探测端口失败：%v", err)
	}
	return port
}

// writeDockerShim 写一个 0755 的可执行 docker CLI 替身，返回其绝对路径。
// 替身只负责确定性触发子进程故障（自 SIGKILL / 挂起），不模拟 docker 语义。
func writeDockerShim(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入 docker 替身 %s 失败：%v", path, err)
	}
	return path
}

// mustReadPid 读取替身写下的自身 PID 文件（单行整数），解析失败即失败。
func mustReadPid(t *testing.T, pidFile string) int {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("读取替身 PID 文件 %s 失败：%v", pidFile, err)
	}
	var pid int
	text := strings.TrimSpace(string(data))
	if _, err := fmt.Sscanf(text, "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("替身 PID 文件内容不是合法 PID：%q（%v）", text, err)
	}
	return pid
}

// waitProcGone 轮询 /proc/<pid>，确认进程已真正消失（不是僵尸残留）；
// 预算内消失返回 true，否则 false（调用方负责失败断言）。
func waitProcGone(pid int, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); os.IsNotExist(err) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return os.IsNotExist(err)
}
