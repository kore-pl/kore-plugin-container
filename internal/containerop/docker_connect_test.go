package containerop

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestExecErrorDockerConnectFailureFamilies 守护 5 类 docker 连接失败文案 → E_UNSUPPORTED：
// 经典 CLI、经典问句、Desktop/context、docker 29+ 新 CLI（socket 缺失 / DNS 失败）、
// 旧版 HTTP 客户端包装。每类都必须映射 E_UNSUPPORTED（协议层再补 docker_missing），
// 带可操作提示并保留 CLI 原文；不得落到通用 E_UPSTREAM，也不得误判成超时。
func TestExecErrorDockerConnectFailureFamilies(t *testing.T) {
	cases := []struct {
		name     string
		stderr   string
		contains string // 原文中必须保留的端点/特征片段
	}{
		{
			name:     "A_经典_CLI_陈旧unix_socket",
			stderr:   "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
			contains: "unix:///var/run/docker.sock",
		},
		{
			name:     "A_经典_CLI_TCP拒绝",
			stderr:   "Cannot connect to the Docker daemon at tcp://127.0.0.1:2375. Is the docker daemon running?",
			contains: "tcp://127.0.0.1:2375",
		},
		{
			name:     "B_经典问句_包装输出",
			stderr:   "Error: Is the docker daemon running?",
			contains: "Is the docker daemon running?",
		},
		{
			name:     "C_Desktop_context_未运行",
			stderr:   "docker daemon is not running",
			contains: "docker daemon is not running",
		},
		{
			name: "D_docker29_缺失socket",
			stderr: "failed to connect to the docker API at unix:///tmp/kore/docker.sock; " +
				"check if the path is correct and if the daemon is running: " +
				"dial unix /tmp/kore/docker.sock: connect: no such file or directory",
			contains: "/tmp/kore/docker.sock",
		},
		{
			name: "D_docker29_DNS解析失败",
			stderr: "failed to connect to the docker API at tcp://no-such-host.invalid:2375: " +
				"lookup no-such-host.invalid on 127.0.0.53:53: no such host",
			contains: "no-such-host.invalid",
		},
		{
			name: "E_旧版HTTP客户端_连接被拒",
			stderr: `error during connect: Get "http://%2Fvar%2Frun%2Fdocker.sock/v1.24/containers/json": ` +
				`dial unix /var/run/docker.sock: connect: connection refused`,
			contains: "/var/run/docker.sock",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{}
			err := client.execError(exitStatusStub{}, tc.stderr)
			var opErr *OpError
			if !errors.As(err, &opErr) {
				t.Fatalf("期望 *OpError，实际 %v", err)
			}
			if opErr.Code != pluginapi.E_UNSUPPORTED {
				t.Fatalf("连接失败错误码=%q，期望 %q（不得落到 E_UPSTREAM）", opErr.Code, pluginapi.E_UNSUPPORTED)
			}
			// 可操作提示：启动 dockerd + 检查 DOCKER_HOST/context；只给 code 不算可操作。
			for _, want := range []string{"Docker daemon 不可达", "systemctl start docker", "DOCKER_HOST", "docker context"} {
				if !strings.Contains(opErr.Message, want) {
					t.Errorf("可操作提示缺少 %q：%s", want, opErr.Message)
				}
			}
			if !strings.Contains(opErr.Message, tc.contains) {
				t.Errorf("错误信息未保留 CLI 原文片段 %q：%s", tc.contains, opErr.Message)
			}
			if strings.Contains(opErr.Message, "超时") {
				t.Errorf("连接失败被误判成超时：%s", opErr.Message)
			}
			// 协议层：E_UNSUPPORTED 必须补 detail.reason=docker_missing，前端不解析 message。
			papiErr := classify(err)
			if papiErr.Code != pluginapi.E_UNSUPPORTED {
				t.Fatalf("协议层错误码=%q，期望 %q", papiErr.Code, pluginapi.E_UNSUPPORTED)
			}
			if !strings.Contains(string(papiErr.Detail), ExecReasonDockerMissing) {
				t.Fatalf("协议层 detail.reason 期望 %q，实际 %s", ExecReasonDockerMissing, papiErr.Detail)
			}
		})
	}
}

// TestExecErrorNonConnectionFailuresStayUpstream 反向断言：不属于 daemon 连接失败的文案
// 不得被 5 类签名吞掉，仍走默认 E_UPSTREAM；超时仍走 E_UPSTREAM。
func TestExecErrorNonConnectionFailuresStayUpstream(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
	}{
		{
			// 镜像仓库 DNS 失败：是 registry 不可达，不是 daemon 不可达，不能提示「启动 docker」。
			name: "镜像仓库DNS失败",
			stderr: `Get "https://registry-1.docker.io/v2/": dial tcp: ` +
				`lookup registry-1.docker.io: no such host`,
		},
		{
			// container.exec 透传的容器内应用错误：不是执行面连接失败，不能误报 docker_missing。
			name:   "容器内应用连接被拒",
			stderr: `dial tcp 10.0.0.5:5432: connect: connection refused`,
		},
		{
			name: "daemon返回的业务错误",
			stderr: `docker: Error response from daemon: OCI runtime create failed: ` +
				`unable to start container process: exec: "nope": executable file not found in $PATH: unknown.`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{}
			err := client.execError(exitStatusStub{}, tc.stderr)
			var opErr *OpError
			if !errors.As(err, &opErr) {
				t.Fatalf("期望 *OpError，实际 %v", err)
			}
			if opErr.Code == pluginapi.E_UNSUPPORTED {
				t.Fatalf("非连接失败被误判为 E_UNSUPPORTED：%s", opErr.Message)
			}
			if opErr.Code != pluginapi.E_UPSTREAM {
				t.Fatalf("错误码=%q，期望 E_UPSTREAM（message=%q）", opErr.Code, opErr.Message)
			}
			if strings.Contains(opErr.Message, "Docker daemon 不可达") {
				t.Fatalf("非连接失败被套上 daemon 不可达文案：%s", opErr.Message)
			}
		})
	}

	t.Run("超时仍是E_UPSTREAM", func(t *testing.T) {
		papiErr := classify(timeoutError(20 * time.Second))
		if papiErr.Code != pluginapi.E_UPSTREAM {
			t.Fatalf("超时错误码=%q，期望 %q", papiErr.Code, pluginapi.E_UPSTREAM)
		}
		if strings.Contains(string(papiErr.Detail), ExecReasonDockerMissing) {
			t.Fatalf("超时不得带 docker_missing（会把慢 daemon 误判成没装 docker）：%s", papiErr.Detail)
		}
	})
}

// TestExecErrorSocketPermissionWinsOverConnectSignature 守护分支顺序：同时含
// permission denied + 经典问句的 socket 无权输出，必须仍按 ADR-0018 返回 E_NEED_ROOT，
// 不能被「连接失败」家族吞成 E_UNSUPPORTED + docker_missing。
func TestExecErrorSocketPermissionWinsOverConnectSignature(t *testing.T) {
	client := &Client{}
	stderr := `permission denied while trying to connect to the Docker daemon socket at ` +
		`unix:///var/run/docker.sock: Get "http://%2Fvar%2Frun%2Fdocker.sock/v1.24/containers/json": ` +
		`dial unix /var/run/docker.sock: connect: permission denied. Is the docker daemon running?`
	err := client.execError(exitStatusStub{}, stderr)
	var opErr *OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("期望 *OpError，实际 %v", err)
	}
	if opErr.Code != pluginapi.E_NEED_ROOT {
		t.Fatalf("sock 无权错误码=%q，期望 %q（不得为 E_UNSUPPORTED）", opErr.Code, pluginapi.E_NEED_ROOT)
	}
	papiErr := classify(err)
	if papiErr.Code != pluginapi.E_NEED_ROOT {
		t.Fatalf("协议层 sock 无权错误码=%q，期望 %q", papiErr.Code, pluginapi.E_NEED_ROOT)
	}
	if !strings.Contains(string(papiErr.Detail), ExecReasonNeedRoot) {
		t.Fatalf("协议层 detail.reason 期望 %q，实际 %s", ExecReasonNeedRoot, papiErr.Detail)
	}
}
