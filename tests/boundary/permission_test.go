package boundary

// 权限边界（permission / unauthorized / 只读 read-only）——本文件覆盖 container 插件的
// 「保护名单拒绝面」：写动作必须被 E_UNAUTHORIZED 拦下且零副作用；只读动作不受限；
// 非 linux 平台整体 E_UNSUPPORTED（权限模型不可用时不允许降级放行）。
//
// 判据要求：拒绝必须是精确错误码，且用 fakeExecutor 计数证明副作用没有发生。

import (
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestPermissionProtectedContainer 覆盖 KORE_PROTECTED_CONTAINERS 的三种命中形式。
func TestPermissionProtectedContainer(t *testing.T) {
	t.Parallel()

	const shortHex12 = "0123456789ab"

	cases := []struct {
		name      string
		protected []string
		id        string
		want      string
	}{
		{"按名称精确命中", []string{"web"}, "web", pluginapi.E_UNAUTHORIZED},
		{"按完整 ID 命中", []string{fakeFullID}, "web", pluginapi.E_UNAUTHORIZED},
		{"按 12 位短 ID 前缀命中", []string{shortHex12}, "web", pluginapi.E_UNAUTHORIZED},
		{"5 位短 ID 不足 6 位不视为命中", []string{"01234"}, "web", ""},
		{"名称大小写不匹配不视为命中", []string{"WEB"}, "web", ""},
		{"不相关前缀不命中", []string{"fedcba"}, "web", ""},
		{"带前导斜杠的保护名归一后命中", []string{"/web"}, "web", pluginapi.E_UNAUTHORIZED},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, _ := newRuntime(tc.protected...)
			// 用 stop（写动作）验证：命中保护名单必须是 E_UNAUTHORIZED。
			if tc.want != "" {
				callErr(t, rt, "container.stop", `{"id":"web","confirm":true}`, tc.want)
				return
			}
			callOK(t, rt, "container.stop", `{"id":"web","confirm":true}`)
		})
	}
}

// TestPermissionProtectedBlocksWrites 覆盖所有写动作在保护容器上的拒绝与零副作用。
func TestPermissionProtectedBlocksWrites(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime("web")

	writes := []struct{ method, params string }{
		{"container.stop", `{"id":"web","confirm":true}`},
		{"container.restart", `{"id":"web","confirm":true}`},
		{"container.update", `{"id":"web","confirm":true,"memory_bytes":67108864}`},
		{"container.exec", `{"id":"web","cmd":["sh","-c","id"]}`},
	}
	for _, w := range writes {
		w := w
		t.Run(w.method, func(t *testing.T) {
			// 顺序执行：组后要断言「零副作用」。
			callErr(t, rt, w.method, w.params, pluginapi.E_UNAUTHORIZED)
		})
	}
	// 并行子用例尚未执行，此处读到的是 0 次真实副作用。
	if exec.stopCount() != 0 || exec.execCalls != 0 || len(exec.updated) != 0 {
		t.Fatalf("保护容器不应产生副作用：stop=%d exec=%d update=%d",
			exec.stopCount(), exec.execCalls, len(exec.updated))
	}
}

// TestPermissionReadOnlyAllowed 覆盖「保护名单只拦写动作」：只读动作在保护容器上放行。
func TestPermissionReadOnlyAllowed(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime("web")

	readOnly := []struct{ method, params string }{
		{"container.inspect", `{"id":"web"}`},
		{"container.list", `{}`},
		{"container.logs", `{"id":"web","tail":10}`},
		{"container.stats", `{"id":"web"}`},
	}
	for _, ro := range readOnly {
		ro := ro
		t.Run(ro.method, func(t *testing.T) {
			t.Parallel()
			callOK(t, rt, ro.method, ro.params)
		})
	}
}

// TestPermissionNonLinuxRejected 覆盖平台权限模型缺失时的失败关闭（fail-closed）行为。
func TestPermissionNonLinuxRejected(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntimeOn("darwin")

	// 只读与写动作都必须 E_UNSUPPORTED：不允许在无 docker 权限模型的平台降级放行。
	for _, method := range []string{"container.list", "container.inspect", "container.stop", "container.exec"} {
		method := method
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, method, `{"id":"web","confirm":true}`, pluginapi.E_UNSUPPORTED)
		})
	}
}
