//go:build linux

// 真实 daemon 不可达用例：先确认真实 daemon 可用（对照组），再把 DOCKER_HOST 指向
// 不可达地址，生产 Client（exec=nil）必须返回结构化错误、无结果体，并保留 docker CLI
// 的原始连接失败原文。
//
// 覆盖三种真实错误形态：
//   - 错误 TCP 地址：docker CLI 报 "Cannot connect to the Docker daemon ... Is the
//     docker daemon running?"，生产 classify 映射为 E_UNSUPPORTED + detail.reason=docker_missing；
//   - 陈旧 unix socket（socket 文件在、无守护进程监听）：同样命中旧文案，映射同上；
//   - 缺失的 unix socket：docker 29 CLI 报 "failed to connect to the docker API ..."，
//     与旧文案不同，生产 classify 落到 E_UPSTREAM——本用例要求它仍是「无结果体 + 可读
//     原文 + 保留路径」，具体码差异记入验收报告，不静默放宽成「有错就算过」。
package fault

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestRealDockerDaemonUnavailable 真实 daemon 不可达：错误 DOCKER_HOST 下
// container.list / container.images 必须失败且不返回结果体。
func TestRealDockerDaemonUnavailable(t *testing.T) {
	requireContainerRealFault(t)
	docker := requireContainerBin(t, "docker",
		"复现命令：安装 Docker CLI 并确认 `docker info` 可用")
	requireDockerDaemon(t, docker)
	opts := containerRealOptions(docker)

	// 对照组：注入前生产路径必须真的可用——否则无法证明失败来自错误 DOCKER_HOST。
	raw, perr := callContainer("container.list", `{"all":true}`, opts)
	if perr != nil {
		t.Fatalf("对照失败：真实 daemon 可用但 container.list 出错：%s（%q）", perr.Code, perr.Message)
	}
	var control containerop.ListResult
	if err := json.Unmarshal(raw, &control); err != nil {
		t.Fatalf("对照组结果不是合法 ListResult：%v（原文：%s）", err, raw)
	}
	t.Logf("对照证据：真实 daemon 可用，container.list 返回 %d 个容器", control.Count)

	t.Run("tcp_unreachable", func(t *testing.T) {
		port := freeTCPPort(t)
		endpoint := fmt.Sprintf("tcp://127.0.0.1:%d", port)
		t.Setenv("DOCKER_HOST", endpoint)

		raw, perr := callContainer("container.list", `{"all":true}`, opts)
		requireDaemonUnavailable(t, raw, perr, pluginapi.E_UNSUPPORTED, fmt.Sprintf("127.0.0.1:%d", port))
		if reason := containerErrorReason(t, perr); reason != "docker_missing" {
			t.Fatalf("detail.reason=%q，期望 docker_missing（message=%q）", reason, perr.Message)
		}
		t.Logf("真实 daemon 不可达证据（%s）：container.list 返回 %s（%q），结果体为空",
			endpoint, perr.Code, perr.Message)
	})

	t.Run("unix_socket_stale", func(t *testing.T) {
		socket := staleUnixSocket(t)
		t.Setenv("DOCKER_HOST", "unix://"+socket)

		raw, perr := callContainer("container.images", `{}`, opts)
		requireDaemonUnavailable(t, raw, perr, pluginapi.E_UNSUPPORTED, socket)
		if reason := containerErrorReason(t, perr); reason != "docker_missing" {
			t.Fatalf("detail.reason=%q，期望 docker_missing（message=%q）", reason, perr.Message)
		}
		t.Logf("真实 daemon 不可达证据（陈旧 socket %s）：container.images 返回 %s（%q），结果体为空",
			socket, perr.Code, perr.Message)
	})

	t.Run("unix_socket_missing", func(t *testing.T) {
		socket := filepath.Join(t.TempDir(), "docker.sock")
		t.Setenv("DOCKER_HOST", "unix://"+socket)

		raw, perr := callContainer("container.images", `{}`, opts)
		if perr == nil {
			t.Fatalf("缺失 unix socket 时 container.images 返回成功：%s", raw)
		}
		if raw != nil {
			t.Fatalf("daemon 不可达时不应带结果体：%s", raw)
		}
		switch perr.Code {
		case pluginapi.E_UNSUPPORTED:
			if reason := containerErrorReason(t, perr); reason != "docker_missing" {
				t.Fatalf("E_UNSUPPORTED 的 detail.reason=%q，期望 docker_missing（message=%q）",
					reason, perr.Message)
			}
		case pluginapi.E_UPSTREAM:
			// docker 29 CLI 的新文案不在生产 classify 的旧关键词里；真实映射差异由验收
			// 报告披露，不在测试里假装它已经是 E_UNSUPPORTED，也不放宽到任意错误码。
		default:
			t.Fatalf("错误码=%q，期望 E_UNSUPPORTED 或 E_UPSTREAM（message=%q）", perr.Code, perr.Message)
		}
		if !strings.Contains(perr.Message, socket) {
			t.Fatalf("错误信息未保留真实 socket 路径 %q：%q", socket, perr.Message)
		}
		lower := strings.ToLower(perr.Message)
		if !strings.Contains(lower, "daemon") && !strings.Contains(lower, "docker api") {
			t.Fatalf("错误信息未点名 daemon 连接失败，可读性不足：%q", perr.Message)
		}
		if strings.Contains(perr.Message, "超时") {
			t.Fatalf("daemon 不可达落到超时分支（连接失败应当立即返回）：%q", perr.Message)
		}
		t.Logf("真实 daemon 不可达证据（unix://%s）：container.images 返回 %s（%q），结果体为空",
			socket, perr.Code, perr.Message)
	})
}

// staleUnixSocket 创建并关闭一个 unix socket，保留 socket 文件但无进程监听，
// 复现「daemon 已停止、socket 文件残留」的真实不可达形态。
func staleUnixSocket(t *testing.T) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		skipContainerRealFault(t, fmt.Sprintf("不可用环境：无法创建 unix socket（%v；路径过长或目录不可写）", err))
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatalf("关闭 unix socket 监听失败：%v", err)
	}
	if _, err := os.Stat(socket); err != nil {
		t.Fatalf("陈旧 socket 文件未保留（%v），无法复现 daemon 不可达", err)
	}
	return socket
}

// requireDaemonUnavailable 断言 daemon 不可达时的错误形状：无结果体、指定码、
// 可读中文说明且保留 docker CLI 原文里的端点片段。
func requireDaemonUnavailable(t *testing.T, raw json.RawMessage, perr *pluginapi.Error, wantCode, endpoint string) {
	t.Helper()
	if perr == nil {
		t.Fatalf("Docker daemon 不可达时方法返回成功（结果=%s）", raw)
	}
	if raw != nil {
		t.Fatalf("daemon 不可达时不应带结果体：%s", raw)
	}
	if perr.Code != wantCode {
		t.Fatalf("错误码=%q，期望 %q（message=%q）", perr.Code, wantCode, perr.Message)
	}
	if !strings.Contains(perr.Message, "Docker daemon 不可达") {
		t.Fatalf("错误信息未给出可读的 daemon 不可达说明：%q", perr.Message)
	}
	if !strings.Contains(perr.Message, endpoint) {
		t.Fatalf("错误信息未保留 docker CLI 原文端点 %q：%q", endpoint, perr.Message)
	}
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("daemon 不可达落到超时分支（连接失败应当立即返回）：%q", perr.Message)
	}
}
