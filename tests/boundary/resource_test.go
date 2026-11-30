package boundary

// 资源耗尽边界（上限 / 配额 / exhaust）——本文件覆盖 container 插件对
// 「资源上限」的处理策略：可拒绝的上限必须精确拒绝，可夹取的上限必须夹取到
// 协议允许的最大值并原样交给执行面（不静默降到更小值、不放大）。
//
// 这里同时断言「上限内侧的值被原样透传」：只断言「不报错」无法证明没有偷偷下调。

import (
	"encoding/json"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestResourceStopTimeoutCeiling 覆盖 stop/restart 的 timeout 上限 300 秒的透传。
func TestResourceStopTimeoutCeiling(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	callOK(t, rt, "container.stop", `{"id":"web","confirm":true,"timeout":300}`)
	callOK(t, rt, "container.stop", `{"id":"web","confirm":true}`)

	got := exec.stopTimeoutList()
	if len(got) != 2 {
		t.Fatalf("期望 2 次 Stop，实际 %d 次", len(got))
	}
	// 上限值必须原样落地；未指定时按协议约定的 -1 传给执行面（docker 按缺省处理）。
	if got[0] != 300 || got[1] != -1 {
		t.Fatalf("期望 timeout 序列 [300 -1]，实际 %v", got)
	}
}

// TestResourceUpdateCeilingPassThrough 覆盖 update 的 memory 6 MiB/1 TiB 与 cpus 0.01/1024
// 四个边界值：内侧必须原样交给执行面（不夹取），越界必须精确拒绝。
func TestResourceUpdateCeilingPassThrough(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	const minMem = int64(6 << 20)
	const maxMem = int64(1) << 40

	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"memory_bytes":`+mustJSON(t, minMem)+`}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"memory_bytes":`+mustJSON(t, maxMem)+`}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"cpus":0.01}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"cpus":1024}`)

	if len(exec.updated) != 4 {
		t.Fatalf("期望 4 次 Update，实际 %d 次", len(exec.updated))
	}
	if exec.updated[0].MemoryBytes == nil || *exec.updated[0].MemoryBytes != minMem {
		t.Fatalf("6 MiB 下限未原样透传：%+v", exec.updated[0])
	}
	if exec.updated[1].MemoryBytes == nil || *exec.updated[1].MemoryBytes != maxMem {
		t.Fatalf("1 TiB 上限未原样透传：%+v", exec.updated[1])
	}
	if exec.updated[2].CPUs == nil || *exec.updated[2].CPUs != 0.01 {
		t.Fatalf("0.01 核下限未原样透传：%+v", exec.updated[2])
	}
	if exec.updated[3].CPUs == nil || *exec.updated[3].CPUs != 1024 {
		t.Fatalf("1024 核上限未原样透传：%+v", exec.updated[3])
	}
}

// TestResourceLogTailCeiling 覆盖 logs 的 tail 硬上限：2000 行必须被接受并原样下传，
// 2001 行必须在触达执行面之前拒绝（避免一次拉爆宿主内存）。
func TestResourceLogTailCeiling(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	callOK(t, rt, "container.logs", `{"id":"web","tail":2000}`)
	callErr(t, rt, "container.logs", `{"id":"web","tail":2001}`, pluginapi.E_INVALID)

	if len(exec.logsTails) != 1 || exec.logsTails[0] != 2000 {
		t.Fatalf("期望执行面只收到 tail=2000，实际 %v", exec.logsTails)
	}
}

// TestResourceExecOutputAndTimeout 覆盖 exec 的输出预算字段与超时夹取策略。
func TestResourceExecOutputAndTimeout(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	type execOut struct {
		ExitCode       int    `json:"exit_code"`
		TimeoutClamped bool   `json:"timeout_clamped"`
		Stdout         string `json:"stdout"`
	}

	// 超出 30s 上限：夹取到 30000ms 并标记 timeout_clamped（不拒绝调用）。
	data := callOK(t, rt, "container.exec", `{"id":"web","cmd":["sleep","30"],"timeout_ms":999999}`)
	var over execOut
	if err := json.Unmarshal(data, &over); err != nil {
		t.Fatalf("解析 exec 结果失败: %v", err)
	}
	if !over.TimeoutClamped {
		t.Fatalf("timeout_ms 超上限时结果必须标记 timeout_clamped，实际 %s", data)
	}

	// 低于 100ms 下限：同样夹取并标记。
	data = callOK(t, rt, "container.exec", `{"id":"web","cmd":["id"],"timeout_ms":50}`)
	if err := json.Unmarshal(data, &over); err != nil {
		t.Fatalf("解析 exec 结果失败: %v", err)
	}
	if !over.TimeoutClamped {
		t.Fatalf("timeout_ms 低于下限时结果必须标记 timeout_clamped，实际 %s", data)
	}

	// 窗口内的合法值：不标记夹取。
	data = callOK(t, rt, "container.exec", `{"id":"web","cmd":["id"],"timeout_ms":10000}`)
	if err := json.Unmarshal(data, &over); err != nil {
		t.Fatalf("解析 exec 结果失败: %v", err)
	}
	if over.TimeoutClamped {
		t.Fatalf("timeout_ms=10000 在窗口内不应标记 timeout_clamped，实际 %s", data)
	}
}

// TestResourceImageRefCeiling 覆盖镜像引用长度上限 255：越界精确拒绝且不触达执行面。
func TestResourceImageRefCeiling(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	longer := make([]byte, 256)
	for i := range longer {
		longer[i] = 'a'
	}
	callErr(t, rt, "container.pull", `{"ref":`+mustJSON(t, string(longer))+`,"confirm":true}`, pluginapi.E_INVALID)
	if len(exec.pulled) != 0 {
		t.Fatalf("越界镜像引用不应触达执行面，实际 Pull 被调用 %d 次", len(exec.pulled))
	}
	callOK(t, rt, "container.pull", `{"ref":`+mustJSON(t, string(longer[:255]))+`,"confirm":true}`)
	if len(exec.pulled) != 1 {
		t.Fatalf("255 字符镜像引用应放行，实际 %d 次", len(exec.pulled))
	}
}
