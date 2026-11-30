package boundary

// 异常输入边界（invalid input / malformed params）——本文件覆盖 container 插件的
// 「畸形方法名、非对象 params、非法容器标识、越界 tail/since、缺 confirm、越界限额」。
//
// 判据要求：每条都给精确错误码；并用 fakeExecutor 的调用计数证明
// 「拒绝发生在触达 docker 之前」（拒绝不是靠执行面返回错误实现的）。
// 覆盖的异常输入类别：
//   - 方法名：无域前缀 / 错误域 / 未知动词 / 明确拒绝的 shell|attach
//   - params：数组、字符串、数字、截断 JSON（不是 JSON 对象）
//   - 标识符：空、flag 注入、路径分隔符、空白、注入元字符、NUL、129 字符超长
//   - 数值：tail 0/-1/2001、since 65 字符、timeout -1/301、memory 边界外、cpus 边界外
//   - 确认位：stop/restart/update/pull/rmi 缺 confirm
//   - exec：空 cmd、denylist 命令、root 身份缺 confirm

import (
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestInvalidInputMethodNames 覆盖方法名异常输入：域前缀与动词白名单是双重闸门。
func TestInvalidInputMethodNames(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	cases := []struct {
		name   string
		method string
		want   string
	}{
		{"缺少域前缀", "list", pluginapi.E_NOTFOUND},
		{"域前缀大小写不符", "Container.list", pluginapi.E_NOTFOUND},
		{"域前缀后缀多余", "container.list.extra", pluginapi.E_NOTFOUND},
		{"空方法名", "", pluginapi.E_NOTFOUND},
		{"未知动词", "container.inspect2", pluginapi.E_NOTFOUND},
		{"明确拒绝 shell", "container.shell", pluginapi.E_UNSUPPORTED},
		{"明确拒绝 attach", "container.attach", pluginapi.E_UNSUPPORTED},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, tc.method, `{"id":"web"}`, tc.want)
		})
	}
}

// TestInvalidInputParamsShape 覆盖 params 不是 JSON 对象的畸形输入。
func TestInvalidInputParamsShape(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	malformed := []string{
		`[]`,          // 数组
		`"text"`,      // 字符串
		`42`,          // 数字
		`true`,        // 布尔
		`{"id":"web"`, // 截断 JSON
	}
	for _, params := range malformed {
		params := params
		t.Run("params="+params, func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, "container.inspect", params, pluginapi.E_INVALID)
		})
	}

	// null / 空串按「未传参数」处理：不是语法错误，而是走到必填校验（仍必须失败）。
	callErr(t, rt, "container.inspect", `null`, pluginapi.E_INVALID)
	callErr(t, rt, "container.inspect", ``, pluginapi.E_INVALID)
}

// TestInvalidInputContainerID 覆盖容器标识的精确边界（1..128、首字符字母数字）。
func TestInvalidInputContainerID(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	invalidIDs := []string{
		"",                       // 空
		"-web",                   // flag 注入（以 - 开头）
		"_web",                   // 首字符不允许下划线
		"web/api",                // 路径分隔符
		"web api",                // 空白
		"web;rm -rf /",           // 命令分隔符
		"$(id)",                  // 子命令注入
		"web`id`",                // 反引号注入
		"web\"x",                 // 引号
		"web\n",                  // 换行
		"web\x00",                // NUL
		strings.Repeat("a", 129), // 129 字符（上限 128）
	}
	for _, id := range invalidIDs {
		id := id
		t.Run("idlen="+mustJSON(t, len(id)), func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, "container.inspect", `{"id":`+mustJSON(t, id)+`}`, pluginapi.E_INVALID)
		})
	}

	// 边界内侧：128 字符刚好放行，且副作用真实发生（Inspect 被调用）。
	okID := strings.Repeat("a", 128)
	if _, perr := call(rt, "container.inspect", `{"id":`+mustJSON(t, okID)+`}`); perr != nil {
		t.Fatalf("128 字符标识应放行，实际 %s（%s）", perr.Code, perr.Message)
	}
}

// TestInvalidInputLogsBounds 覆盖 logs 的 tail 1..2000 与 since 形状边界。
func TestInvalidInputLogsBounds(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	// tail 越界：0、负数、上限+1 都必须拒绝，且不得触达执行面。
	for _, tail := range []int{0, -1, 2001} {
		tail := tail
		t.Run("tail="+mustJSON(t, tail), func(t *testing.T) {
			// 顺序执行：组后要断言「未触达执行面」。
			callErr(t, rt, "container.logs", `{"id":"web","tail":`+mustJSON(t, tail)+`}`, pluginapi.E_INVALID)
		})
	}
	if len(exec.logsTails) != 0 {
		t.Fatalf("tail 越界时不应触达执行面，实际 Logs 被调用 %d 次", len(exec.logsTails))
	}

	// 边界内侧：1 与 2000 刚好放行，且 tail 原样传给执行面（不做静默夹取）。
	for _, tail := range []int{1, 2000} {
		callOK(t, rt, "container.logs", `{"id":"web","tail":`+mustJSON(t, tail)+`}`)
	}
	if len(exec.logsTails) != 2 || exec.logsTails[0] != 1 || exec.logsTails[1] != 2000 {
		t.Fatalf("期望执行面收到 tail=[1 2000]，实际 %v", exec.logsTails)
	}

	// since：空串放行（未指定）；64 字符放行；65 字符、含空白、以 - 开头拒绝。
	callOK(t, rt, "container.logs", `{"id":"web","since":""}`)
	callOK(t, rt, "container.logs", `{"id":"web","since":`+mustJSON(t, strings.Repeat("a", 64))+`}`)
	for _, since := range []string{strings.Repeat("a", 65), "bad since", "-1h", "1h;rm"} {
		since := since
		t.Run("since="+since, func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, "container.logs", `{"id":"web","since":`+mustJSON(t, since)+`}`, pluginapi.E_INVALID)
		})
	}
}

// TestInvalidInputConfirmAndTimeout 覆盖写动作的 confirm 与 timeout 0..300 边界。
func TestInvalidInputConfirmAndTimeout(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	// stop / restart 缺 confirm 必须拒绝，且不得产生任何副作用。
	callErr(t, rt, "container.stop", `{"id":"web"}`, pluginapi.E_INVALID)
	callErr(t, rt, "container.restart", `{"id":"web"}`, pluginapi.E_INVALID)
	if exec.stopCount() != 0 {
		t.Fatalf("缺 confirm 时不应触达执行面，实际 Stop 被调用 %d 次", exec.stopCount())
	}

	// start 不需要 confirm（不是破坏性动作）。
	callOK(t, rt, "container.start", `{"id":"web"}`)

	// timeout 越界：-1 与 301 拒绝；0 与 300 刚好放行。
	callErr(t, rt, "container.stop", `{"id":"web","confirm":true,"timeout":-1}`, pluginapi.E_INVALID)
	callErr(t, rt, "container.stop", `{"id":"web","confirm":true,"timeout":301}`, pluginapi.E_INVALID)
	callOK(t, rt, "container.stop", `{"id":"web","confirm":true,"timeout":0}`)
	callOK(t, rt, "container.stop", `{"id":"web","confirm":true,"timeout":300}`)
	if exec.stopCount() != 2 {
		t.Fatalf("期望两次合法 stop 触达执行面，实际 %d 次", exec.stopCount())
	}
}

// TestInvalidInputUpdateLimits 覆盖 update 的确认位与 memory/cpus 边界。
func TestInvalidInputUpdateLimits(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	// 缺 confirm 优先级最高：即使限额也非法，先报确认位。
	callErr(t, rt, "container.update", `{"id":"web"}`, pluginapi.E_INVALID)
	// 有 confirm 但两个限额都没给。
	callErr(t, rt, "container.update", `{"id":"web","confirm":true}`, pluginapi.E_INVALID)

	const minMem = int64(6 << 20)
	const maxMem = int64(1) << 40
	invalidUpdates := []string{
		`{"id":"web","confirm":true,"memory_bytes":` + mustJSON(t, minMem-1) + `}`,
		`{"id":"web","confirm":true,"memory_bytes":` + mustJSON(t, maxMem+1) + `}`,
		`{"id":"web","confirm":true,"cpus":0.009}`,
		`{"id":"web","confirm":true,"cpus":1024.01}`,
		`{"id":"web","confirm":true,"memory_bytes":-1}`,
	}
	for _, params := range invalidUpdates {
		params := params
		t.Run(params, func(t *testing.T) {
			// 顺序执行：组后要断言「未触达执行面」。
			callErr(t, rt, "container.update", params, pluginapi.E_INVALID)
		})
	}
	if len(exec.updated) != 0 {
		t.Fatalf("限额越界时不应触达执行面，实际 Update 被调用 %d 次", len(exec.updated))
	}

	// 边界内侧：6 MiB / 1 TiB / 0.01 / 1024 刚好放行。
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"memory_bytes":`+mustJSON(t, minMem)+`}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"memory_bytes":`+mustJSON(t, maxMem)+`}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"cpus":0.01}`)
	callOK(t, rt, "container.update", `{"id":"web","confirm":true,"cpus":1024}`)
	if len(exec.updated) != 4 {
		t.Fatalf("期望四次边界内 update 触达执行面，实际 %d 次", len(exec.updated))
	}
}

// TestInvalidInputImageRef 覆盖镜像引用与 pull/rmi 的确认位。
func TestInvalidInputImageRef(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	callErr(t, rt, "container.pull", `{"ref":"","confirm":true}`, pluginapi.E_INVALID)
	callErr(t, rt, "container.rmi", `{"ref":"","confirm":true}`, pluginapi.E_INVALID)
	for _, ref := range []string{"-x", "a b", "nginx;rm", strings.Repeat("a", 256)} {
		ref := ref
		t.Run("ref="+ref, func(t *testing.T) {
			t.Parallel()
			callErr(t, rt, "container.pull", `{"ref":`+mustJSON(t, ref)+`,"confirm":true}`, pluginapi.E_INVALID)
		})
	}

	// pull / rmi 缺 confirm：形状合法也必须拒绝（联网/删除必须显式确认）。
	callErr(t, rt, "container.pull", `{"ref":"nginx:1.27"}`, pluginapi.E_INVALID)
	callErr(t, rt, "container.rmi", `{"ref":"nginx:1.27"}`, pluginapi.E_INVALID)

	// 255 字符刚好放行（上限 MaxImageRefLen）。
	callOK(t, rt, "container.pull", `{"ref":`+mustJSON(t, strings.Repeat("a", 255))+`,"confirm":true}`)
}

// TestInvalidInputExec 覆盖 exec 的空 cmd、denylist 命令与 root 确认位。
func TestInvalidInputExec(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	callErr(t, rt, "container.exec", `{"id":"web"}`, pluginapi.E_INVALID)
	callErr(t, rt, "container.exec", `{"id":"web","cmd":[]}`, pluginapi.E_INVALID)

	// denylist 按 argv[0] 的 basename 匹配：绝对路径也必须拒绝。
	for _, cmd := range [][]string{
		{"docker", "ps"},
		{"/usr/bin/docker", "ps"},
		{"nsenter", "-t", "1"},
		{"sudo", "sh"},
	} {
		cmd := cmd
		t.Run("cmd="+cmd[0], func(t *testing.T) {
			// 顺序执行：组后要断言「未触达执行面」。
			callErr(t, rt, "container.exec",
				`{"id":"web","cmd":`+mustJSON(t, cmd)+`}`, pluginapi.E_UNSUPPORTED)
		})
	}

	// root 身份（root / 0 / root:root / 0:0）缺 confirm 必须拒绝。
	for _, user := range []string{"root", "0", "root:root", "0:0"} {
		user := user
		t.Run("user="+user, func(t *testing.T) {
			// 顺序执行：组后要断言「未触达执行面」。
			callErr(t, rt, "container.exec",
				`{"id":"web","cmd":["id"],"user":`+mustJSON(t, user)+`}`, pluginapi.E_INVALID)
		})
	}
	if exec.execCalls != 0 {
		t.Fatalf("exec 拒绝路径不应触达执行面，实际 Exec 被调用 %d 次", exec.execCalls)
	}

	// 非 root 默认身份放行：cmd 合法即执行。
	callOK(t, rt, "container.exec", `{"id":"web","cmd":["id"]}`)
	// root + confirm 放行。
	callOK(t, rt, "container.exec", `{"id":"web","cmd":["id"],"user":"root","confirm":true}`)
	if exec.execCalls != 2 {
		t.Fatalf("期望两次合法 exec 触达执行面，实际 %d 次", exec.execCalls)
	}
}
