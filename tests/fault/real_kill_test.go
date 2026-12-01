//go:build linux

// 真实 kill 故障用例：用可执行替身扮演 docker CLI，它在被生产 Client 拉起后先落一个
// 「已执行」标记，再对自己发 SIGKILL。生产 Client 必须把真实子进程信号终止映射成
// E_UPSTREAM（不是超时、不是伪成功），且不返回结果体。
//
// 这是真实 OS 信号（WaitStatus.Signaled），不是 FaultError 构造注入；替身只用于确定性
// 触发，不模拟 docker 语义。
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

// TestRealDockerCLIKilled 真实 SIGKILL：docker CLI 子进程被信号 9 终止后，
// container.list 必须返回可读 E_UPSTREAM 且无结果体。
func TestRealDockerCLIKilled(t *testing.T) {
	requireContainerRealFault(t)

	marker := filepath.Join(t.TempDir(), "shim-ran")
	shim := writeDockerShim(t, fmt.Sprintf("#!/bin/sh\nprintf ran > %q\nkill -9 $$\n", marker))

	raw, perr := callContainer("container.list", `{"all":true}`,
		containerop.Options{DockerBin: shim, Timeout: 10 * time.Second})
	if perr == nil {
		t.Fatalf("docker CLI 被 SIGKILL 后 container.list 返回成功（结果=%s）", raw)
	}
	if raw != nil {
		t.Fatalf("子进程被信号终止时不应带结果体：%s", raw)
	}
	if perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("错误码=%q，期望 %q（message=%q）", perr.Code, pluginapi.E_UPSTREAM, perr.Message)
	}
	if !strings.Contains(strings.ToLower(perr.Message), "signal") ||
		!strings.Contains(strings.ToLower(perr.Message), "killed") {
		t.Fatalf("错误信息未保留真实信号终止原文（期望 signal: killed）：%q", perr.Message)
	}
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("SIGKILL 场景落到超时分支：%q", perr.Message)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("docker 替身未执行到自杀标记（%v），失败原因不是 SIGKILL", err)
	}

	t.Logf("真实 SIGKILL 证据：docker 替身执行后自毁，container.list 返回 %s（%q），结果体为空",
		perr.Code, perr.Message)
}
