//go:build linux

// 真实容器停机用例：启动真实 alpine 容器（sleep 30）→ 生产 Client 读到 running →
// 外部 docker stop 制造真实停机 → 插件 health/stats 必须如实报告 exited / PIDs=0，
// 不能把已停容器说成运行中 → 插件 start 真实恢复 → 插件 stop 再真实停机。
//
// docker daemon / 镜像 / 启动失败一律 skip 并打印原因与复现命令；停机之后的断言是硬的
// ——「容器已停但插件仍报 running」或「stats 仍报有进程」都会直接失败。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
)

const (
	// realStopImage 是本机需预置的镜像（不联网拉取）。
	realStopImage = "alpine"

	// realStopReadyBudget 是 alpine 容器进入 running 的上限。
	realStopReadyBudget = 20 * time.Second
)

// TestRealContainerStopOutage 真实容器停机与恢复：alpine sleep 30 被 stop 后，
// container.health / container.stats / container.inspect 必须反映真实停机状态；
// container.start 真实拉起，container.stop 真实停下。
func TestRealContainerStopOutage(t *testing.T) {
	requireContainerRealFault(t)
	docker := requireContainerBin(t, "docker",
		"复现命令 `docker run -d --name kore-ct-real alpine sleep 30` 后 `docker stop <name>`")
	requireDockerDaemon(t, docker)
	requireDockerImage(t, docker, realStopImage)

	name := fmt.Sprintf("kore-ct-real-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", name).Run() })

	if out, err := exec.Command(docker, "run", "-d", "--name", name, realStopImage, "sleep", "30").CombinedOutput(); err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：alpine 容器启动失败（%v；原文：%s）",
			err, containerLastLine(string(out))))
	}
	waitDockerRunning(t, docker, name, true, realStopReadyBudget)

	opts := containerRealOptions(docker)

	// 对照组：停机前生产路径必须读到 running——排除「一开始就是停的」假故障。
	raw, perr := callContainer("container.inspect", fmt.Sprintf(`{"id":%q}`, name), opts)
	if perr != nil {
		t.Fatalf("容器运行中 container.inspect 失败（对照不成立）：%s（%q）", perr.Code, perr.Message)
	}
	var running containerop.InspectResult
	if err := json.Unmarshal(raw, &running); err != nil {
		t.Fatalf("解析运行态 inspect 失败：%v（原文：%s）", err, raw)
	}
	if !running.State.Running || running.State.Status != "running" {
		t.Fatalf("对照 inspect 状态不符：running=%v status=%q", running.State.Running, running.State.Status)
	}

	// 真实停机：外部 docker stop 模拟容器意外退出，故障不经过插件代码。
	if out, err := exec.Command(docker, "stop", "-t", "5", name).CombinedOutput(); err != nil {
		t.Fatalf("docker stop %s 失败：%v（原文：%s）", name, err, containerLastLine(string(out)))
	}
	waitDockerRunning(t, docker, name, false, realStopReadyBudget)

	// 停机后健康面必须如实为 exited，不能伪成功 running。
	raw, perr = callContainer("container.health", fmt.Sprintf(`{"id":%q}`, name), opts)
	if perr != nil {
		t.Fatalf("容器已停但 container.health 返回错误（应可读 exited 状态）：%s（%q）", perr.Code, perr.Message)
	}
	var health containerop.HealthResult
	if err := json.Unmarshal(raw, &health); err != nil {
		t.Fatalf("解析停机后 health 失败：%v（原文：%s）", err, raw)
	}
	if health.Running || health.Status != "exited" {
		t.Fatalf("停机后 health 未反映真实状态：running=%v status=%q", health.Running, health.Status)
	}

	// 停机后真实 stats 采样必须显示无进程（PIDs=0），不能沿用停机前的数值。
	raw, perr = callContainer("container.stats", fmt.Sprintf(`{"id":%q}`, name), opts)
	if perr != nil {
		t.Fatalf("容器已停但 container.stats 返回错误：%s（%q）", perr.Code, perr.Message)
	}
	var stoppedStats containerop.StatsResult
	if err := json.Unmarshal(raw, &stoppedStats); err != nil {
		t.Fatalf("解析停机后 stats 失败：%v（原文：%s）", err, raw)
	}
	if stoppedStats.PIDs != 0 {
		t.Fatalf("停机后 stats.pids=%d，期望 0（容器内已无进程）", stoppedStats.PIDs)
	}

	// 真实恢复：插件 start 必须把同一容器拉回 running。
	raw, perr = callContainer("container.start", fmt.Sprintf(`{"id":%q}`, name), opts)
	if perr != nil {
		t.Fatalf("真实 start 失败：%s（%q）", perr.Code, perr.Message)
	}
	var started containerop.ActionResult
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatalf("解析 start 结果失败：%v（原文：%s）", err, raw)
	}
	if !started.OK || started.Action != "start" {
		t.Fatalf("start 结果不符：%+v", started)
	}
	waitDockerRunning(t, docker, name, true, realStopReadyBudget)

	// 插件 stop 动作：真实停机并返回 exited。
	raw, perr = callContainer("container.stop", fmt.Sprintf(`{"id":%q,"confirm":true,"timeout":5}`, name), opts)
	if perr != nil {
		t.Fatalf("真实 stop 失败：%s（%q）", perr.Code, perr.Message)
	}
	var stopped containerop.ActionResult
	if err := json.Unmarshal(raw, &stopped); err != nil {
		t.Fatalf("解析 stop 结果失败：%v（原文：%s）", err, raw)
	}
	if !stopped.OK || stopped.Action != "stop" || stopped.State != "exited" {
		t.Fatalf("stop 结果不符：%+v", stopped)
	}
	waitDockerRunning(t, docker, name, false, realStopReadyBudget)

	t.Logf("真实容器停机证据：%s 容器 %s 外部 stop 后 health=%s running=%v、stats.pids=%d；"+
		"插件 start 后真实 running；插件 stop 后真实 exited",
		realStopImage, name, health.Status, health.Running, stoppedStats.PIDs)
}
