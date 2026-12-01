//go:build linux

// 真实超时用例：可执行替身扮演 docker CLI，被生产 Client 拉起后先落「已执行」标记与
// 自身 PID，再 exec 成 sleep 30（同 PID 换映像，不留孤儿子进程）。生产 Client 以生产
// 超时预算（Options.Timeout，走生产 run() 的 context 预算，零生产改动）到点 SIGKILL
// 子进程：container.list 必须返回可读 E_UPSTREAM 超时文案且无结果体；调用必须远早于
// 替身的 sleep 30 返回（证明是到点终止而非等它自然退出）；替身 PID 必须在调用返回后
// 真正从 /proc 消失（进程回收，不是僵尸残留）。
//
// 这是真实 context 超时 + 真实内核信号终止，不是 FaultError 构造注入；替身只用于
// 确定性拉长执行时间，不模拟 docker 语义。
package fault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realTimeoutBudget 是本用例传给生产 Options.Timeout 的超时预算；比替身的
	// sleep 短得多，确保走生产 context 超时路径而不是替身自然退出。
	realTimeoutBudget = 1 * time.Second

	// realTimeoutHogSeconds 是替身 exec 的 sleep 时长：远大于预算。若生产没有
	// 到点回收子进程，本次调用将阻塞至少这么久，用例据此区分「到点终止」与
	// 「等替身自己退完」。
	realTimeoutHogSeconds = 30
)

// TestRealDockerCLITimeout 真实超时：docker CLI 替身 sleep 超过生产预算后，
// 生产 Client 必须到点终止并回收子进程，container.list 返回可读 E_UPSTREAM
// 超时文案且无结果体。
func TestRealDockerCLITimeout(t *testing.T) {
	requireContainerRealFault(t)

	dir := t.TempDir()
	marker := filepath.Join(dir, "shim-ran")
	pidFile := filepath.Join(dir, "shim-pid")
	shim := writeDockerShim(t, fmt.Sprintf(
		"#!/bin/sh\nprintf started > %q\necho $$ > %q\nexec sleep %d\n",
		marker, pidFile, realTimeoutHogSeconds))
	t.Cleanup(func() {
		// 兜底：失败路径下替身可能仍在 sleep，回收之；正常路径进程早已消失。
		if data, err := os.ReadFile(pidFile); err == nil {
			var pid int
			if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err == nil && pid > 0 {
				if proc, procErr := os.FindProcess(pid); procErr == nil {
					_ = proc.Kill()
				}
			}
		}
	})

	start := time.Now()
	raw, perr := callContainer("container.list", `{"all":true}`,
		containerop.Options{DockerBin: shim, Timeout: realTimeoutBudget})
	elapsed := time.Since(start)

	if perr == nil {
		t.Fatalf("docker CLI 超过生产预算 %s 后 container.list 返回成功（结果=%s）", realTimeoutBudget, raw)
	}
	if raw != nil {
		t.Fatalf("超时场景不应带结果体：%s", raw)
	}
	if perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("错误码=%q，期望 %q（message=%q）", perr.Code, pluginapi.E_UPSTREAM, perr.Message)
	}
	if !strings.Contains(perr.Message, "超时") {
		t.Fatalf("错误信息未给出可读超时说明：%q", perr.Message)
	}
	if !strings.Contains(perr.Message, realTimeoutBudget.String()) {
		t.Fatalf("错误信息未包含实际生效的生产预算 %s：%q", realTimeoutBudget, perr.Message)
	}
	if strings.Contains(perr.Message, "Docker daemon 不可达") {
		t.Fatalf("超时场景落到 daemon 不可达分支：%q", perr.Message)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("docker 替身未执行到启动标记（%v），失败原因不是替身超预算", err)
	}

	// 进程回收证据一：调用必须远早于替身的 sleep 30 返回——生产若未到点终止子进程，
	// run() 会阻塞到替身自然退出（≥30s）。
	if elapsed >= time.Duration(realTimeoutHogSeconds)*time.Second {
		t.Fatalf("调用耗时 %s（生产预算 %s，替身 sleep %ds）：生产超时未终止子进程，等到了替身自然退出",
			elapsed, realTimeoutBudget, realTimeoutHogSeconds)
	}
	// 反向证据：调用若快于预算本身，说明错误不是来自生产 context 超时路径。
	if elapsed < 900*time.Millisecond {
		t.Fatalf("调用耗时 %s 短于生产预算 %s：错误不是生产 context 超时产生", elapsed, realTimeoutBudget)
	}

	// 进程回收证据二：替身 PID（exec sleep 后同 PID）必须真正从 /proc 消失。
	pid := mustReadPid(t, pidFile)
	if !waitProcGone(pid, 5*time.Second) {
		t.Fatalf("调用返回后替身进程 %d 仍存活：生产超时未回收子进程（message=%q）", pid, perr.Message)
	}

	t.Logf("真实超时证据：生产预算 %s 到点后 container.list 返回 %s（%q），结果体为空；"+
		"调用耗时 %s（替身 sleep %ds 未耗尽）；替身进程 %d 已从 /proc 回收",
		realTimeoutBudget, perr.Code, perr.Message, elapsed, realTimeoutHogSeconds, pid)
}
