package boundary

// 本包是 kore-plugin-container 的边界用例集：只经由 containerop 的导出面
// （Runtime.Call / ValidateID / ValidateSince / ValidateImageRef / CheckProtected）
// 断言输入边界处的**精确**行为：错误码、副作用的「没有发生」、上限的「刚好放行 / 刚好拒绝」。
//
// 三条硬约束（与 kore G-20 判据①同口径）：
//  1. 不触达真实 docker/podman：执行面全部用 fakeExecutor 替身，不联网、不读写宿主；
//  2. 真断言：每个用例都给精确的通过 / 拒绝期望，不用「不崩」当结论；
//  3. 不依赖 root、宿主路径或运行中的服务，可在任意干净容器里直接跑。

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// fakeFullID 是 64 位小写 hex：短 ID 前缀用例（≥6 位才参与保护名单匹配）依赖这个形状。
	fakeFullID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	// fakeName 是替身容器的名称，保护名单按「名称精确相等」匹配。
	fakeName = "web"
)

// fakeExecutor 是替身执行面：只记录调用次数与入参，返回固定数据。
//
// 全部方法共用一把锁：并发用例会用多个 goroutine 同时打同一个 Runtime，
// 在 -race 下必须无竞争（这也是 boundary 的并发证据面）。
type fakeExecutor struct {
	mu           sync.Mutex
	listCalls    int
	stopCalls    int
	execCalls    int
	logsTails    []int
	logsSince    []string
	stopTimeouts []int
	updated      []containerop.ContainerUpdate
	pulled       []string
	removed      []string
}

// List 返回一行带保护标记的固定容器。
func (f *fakeExecutor) List(all bool) ([]containerop.ContainerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return []containerop.ContainerEntry{{
		ID: fakeFullID, Name: fakeName, Image: "nginx:1.27", State: "running",
	}}, nil
}

// Inspect 返回固定详情（有 State.Status，供 action 后的尽力补状态使用）。
func (f *fakeExecutor) Inspect(id string) (*containerop.InspectResult, error) {
	return &containerop.InspectResult{
		ID:    fakeFullID,
		Name:  fakeName,
		Image: "nginx:1.27",
		State: containerop.InspectState{Status: "running", Running: true},
	}, nil
}

// Logs 记录 tail / since，返回固定一行日志。
func (f *fakeExecutor) Logs(id string, tail int, since string) (containerop.LogsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logsTails = append(f.logsTails, tail)
	f.logsSince = append(f.logsSince, since)
	return containerop.LogsResult{ID: id, Lines: []string{"boot ok"}}, nil
}

// Start 是空操作。
func (f *fakeExecutor) Start(id string) error { return nil }

// Stop 记录调用次数与 timeout：权限用例据此断言「拒绝发生在副作用之前」，
// 资源用例据此断言上限值被原样执行（不静默夹取）。
func (f *fakeExecutor) Stop(id string, timeout int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	f.stopTimeouts = append(f.stopTimeouts, timeout)
	return nil
}

// Restart 是空操作。
func (f *fakeExecutor) Restart(id string, timeout int) error { return nil }

// Stats 返回固定统计。
func (f *fakeExecutor) Stats(id string) (containerop.StatsResult, error) {
	return containerop.StatsResult{ID: id}, nil
}

// Images 返回空列表（不触达本机镜像）。
func (f *fakeExecutor) Images() ([]containerop.ImageEntry, error) { return nil, nil }

// Pull 记录 ref。
func (f *fakeExecutor) Pull(ref string) (containerop.PullResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, ref)
	return containerop.PullResult{Ref: ref, OK: true}, nil
}

// RemoveImage 记录 ref。
func (f *fakeExecutor) RemoveImage(ref string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, ref)
	return nil
}

// Update 记录限额。
func (f *fakeExecutor) Update(id string, update containerop.ContainerUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, update)
	return nil
}

// Exec 记录调用次数。
func (f *fakeExecutor) Exec(req containerop.ExecRequest) (containerop.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execCalls++
	return containerop.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
}

// Resolve 把任意合法 id 解析为固定的完整身份（保护名单比对依赖它）。
func (f *fakeExecutor) Resolve(id string) (containerop.ContainerRef, error) {
	return containerop.ContainerRef{ID: fakeFullID, Name: fakeName}, nil
}

// stopCalls 是加锁读取的辅助方法（避免用例里手写 Lock/Unlock 遗漏）。
func (f *fakeExecutor) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCalls
}

// newRuntime 构造一个 linux + fakeExecutor 的 Runtime。
func newRuntime(protected ...string) (*containerop.Runtime, *fakeExecutor) {
	return newRuntimeOn("linux", protected...)
}

// newRuntimeOn 指定 GOOS 构造 Runtime：权限用例要验证非 linux 平台的 fail-closed。
func newRuntimeOn(goos string, protected ...string) (*containerop.Runtime, *fakeExecutor) {
	exec := &fakeExecutor{}
	rt := containerop.NewRuntime(containerop.Options{GOOS: goos, Protected: protected}, exec)
	return rt, exec
}

// call 直接以字符串参数调用 Runtime.Call（手写 JSON 才能覆盖「不是对象」的畸形输入）。
func call(rt *containerop.Runtime, method, params string) (json.RawMessage, *pluginapi.Error) {
	return rt.Call(method, json.RawMessage(params))
}

// callErr 断言调用失败且错误码精确等于 wantCode。
func callErr(t *testing.T, rt *containerop.Runtime, method, params, wantCode string) *pluginapi.Error {
	t.Helper()
	_, perr := call(rt, method, params)
	if perr == nil {
		t.Fatalf("%s(%s) 期望失败并返回 %s，实际成功", method, params, wantCode)
	}
	if perr.Code != wantCode {
		t.Fatalf("%s(%s) 期望错误码 %s，实际 %s（%s）", method, params, wantCode, perr.Code, perr.Message)
	}
	return perr
}

// callOK 断言调用成功并返回原始 JSON。
func callOK(t *testing.T, rt *containerop.Runtime, method, params string) json.RawMessage {
	t.Helper()
	data, perr := call(rt, method, params)
	if perr != nil {
		t.Fatalf("%s(%s) 期望成功，实际失败 %s（%s）", method, params, perr.Code, perr.Message)
	}
	return data
}

// mustJSON 让用例里拼参数更短；失败直接终止用例（参数是常量，不该失败）。
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return string(data)
}

// stopTimeoutList 是加锁读取的 timeout 记录（资源用例断言上限值被原样执行）。
func (f *fakeExecutor) stopTimeoutList() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.stopTimeouts...)
}
