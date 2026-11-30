package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// recordingStartExecutor 复用 fakes_test.go 已有的 fakeExecutor 替身，只覆盖 Start
// 记录执行面真正收到的容器 ID；其余 Executor 方法由 fakeExecutor 提供。
// 本用例全程 in-process，不连 docker daemon、不执行命令、不读写宿主文件、不需要 root（G-29）。
type recordingStartExecutor struct {
	fakeExecutor
	startIDs []string
}

var _ containerop.Executor = (*recordingStartExecutor)(nil)

func (r *recordingStartExecutor) Start(id string) error {
	r.startIDs = append(r.startIDs, id)
	return r.fakeExecutor.Start(id) // 仍由原 fake 记录 calls，并走其 err 注入语义
}

// TestStartZeroParamUsesFakeExecutor 是 G-33 判据 A1（写操作零参数不得返回 E_INVALID）
// 的 in-process 回归证明。
//
// 为什么选 container.start：
//   - 它是 info.json 声明的 system:admin 写方法（真正的写操作，不是 ping / list 之类读路径）；
//   - 本插件没有任何「无需目标就能写」的方法——start / stop / restart / pull / rmi / update /
//     exec 都必须先知道操作哪个容器或镜像。凭空猜一个目标去启停容器，等于替用户做没要求的
//     破坏性动作（与站点插件不能猜域名同理），因此空对象返回 E_INVALID 是正确的护栏，
//     不能拿它来做 A1 证明；
//   - start 的可约参数最少：id 是不可约的写入目标，confirm / timeout 都是可选字段，且 start
//     本身并不要求 confirm（只有 stop / restart 要）。于是只带 id 的入参就是用户点击某一行
//     「启动」时前端真正发送的最小输入——除目标外所有可选参数均为零值（缺省），不是人为
//     拼出来的退化用例。
//
// 为什么走 dispatch() + fakeExecutor：dispatch 是 serve 会话循环使用的同一入口（与真实请求
// 同路径）；testConfig() 不带 config 状态，activeRuntime 因此保留注入的 fake Runtime，
// 不会落到真实 docker CLI。fakeExecutor 记录每次执行面调用，可证明请求不是被参数校验挡回
// 后的假成功，而是真的到达执行平面。
//
// 断言三层：①执行面收到一次 Start 且目标是 Resolve 解析出的真实 ID；②结果不是 E_INVALID
// （A1 本体）；③替身路径稳定返回成功态，结果如实结构化（ActionResult）。
func TestStartZeroParamUsesFakeExecutor(t *testing.T) {
	base := newFakeExecutor()
	exec := &recordingStartExecutor{fakeExecutor: *base}
	cfg := testConfig() // state == nil：activeRuntime 保留注入的 fake，不碰真实 docker / 文件

	// 零可选参数：只有不可约的目标 id；confirm 与 timeout 一律缺省（零值）。
	req := &pluginapi.Request{
		Type:   pluginapi.TypeRequest,
		ID:     "zp-start",
		ReqID:  "zp-start",
		Method: "container.start",
		Params: json.RawMessage(`{"id":"web"}`),
	}
	response, shutdown := dispatch(req, cfg, testRuntime(exec), testLogger())
	if shutdown {
		t.Fatal("零可选参数写操作不应触发 kore.shutdown")
	}
	if response == nil {
		t.Fatal("dispatch 返回 nil 响应")
	}

	// ① 执行平面真的跑到了写动作：Resolve 解析目标 → Start 收到该目标。
	// 若参数校验提前挡回，startIDs 为空，这里就会失败（防止「假成功」蒙混过关）。
	wantID := base.ref.ID
	if len(exec.startIDs) != 1 || exec.startIDs[0] != wantID {
		t.Fatalf("fake 执行面收到 Start=%v，期望 1 次且目标为 %q", exec.startIDs, wantID)
	}
	if calls := strings.Join(exec.calls, ","); !strings.Contains(calls, "resolve") || !strings.Contains(calls, "start") {
		t.Fatalf("fake 调用序列=%q，未证明到达 Resolve/Start 执行面", calls)
	}

	// ② A1 本体：零可选参数写操作不得返回 E_INVALID。
	if response.Error != nil && response.Error.Code == pluginapi.E_INVALID {
		t.Fatalf("写操作零可选参数返回 E_INVALID（违反 G-33 A1）: %s", response.Error.Message)
	}
	// 替身路径是确定性的成功路径：非零降级结局也在这里暴露，不掩盖成「允许通过」。
	if response.Error != nil {
		t.Fatalf("零可选参数写操作返回不允许的错误: code=%s message=%s",
			response.Error.Code, response.Error.Message)
	}

	// ③ 结果如实反映成功态：执行面成功的 Start 被结构化为 ActionResult。
	var result struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		OK     bool   `json:"ok"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		t.Fatalf("解析零可选参数写结果失败: %v (%s)", err, response.Result)
	}
	if result.ID != wantID || result.Action != "start" || !result.OK {
		t.Fatalf("写结果异常: %+v，期望 id=%q action=start ok=true", result, wantID)
	}
}
