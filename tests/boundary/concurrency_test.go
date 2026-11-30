package boundary

// 并发边界（concurrency）——本文件覆盖 container 插件在**同一 Runtime 上被多 goroutine
// 并发调用**时的行为：只读/写动作混合并发不得产生部分状态、不得误判保护名单，
// 且每个请求都必须拿到完整结果（没有数据竞争，-race 下零报告）。
//
// 并发证据面：本文件同时使用 t.Parallel、go func 与 sync.WaitGroup / sync.Mutex。
// 这里断言的是「并发下的结果正确性」而不是性能。

import (
	"fmt"
	"sync"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestConcurrencyMixedCallsOnSharedRuntime 用多 goroutine 同时打同一个 Runtime 的
// 读动作与写动作，断言全部成功且执行面计数与调用次数一致（没有丢调用、没有串写）。
func TestConcurrencyMixedCallsOnSharedRuntime(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan string, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			// 每个 goroutine 跑一遍混合序列：读 + 写 + 限额变更 + 镜像拉取。
			if _, perr := call(rt, "container.list", `{}`); perr != nil {
				errs <- fmt.Sprintf("worker %d list: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.inspect", `{"id":"web"}`); perr != nil {
				errs <- fmt.Sprintf("worker %d inspect: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.logs", `{"id":"web","tail":50}`); perr != nil {
				errs <- fmt.Sprintf("worker %d logs: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.stop", `{"id":"web","confirm":true,"timeout":10}`); perr != nil {
				errs <- fmt.Sprintf("worker %d stop: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.exec", `{"id":"web","cmd":["id"]}`); perr != nil {
				errs <- fmt.Sprintf("worker %d exec: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.update", `{"id":"web","confirm":true,"cpus":2}`); perr != nil {
				errs <- fmt.Sprintf("worker %d update: %s", n, perr.Code)
				return
			}
			if _, perr := call(rt, "container.pull", `{"ref":"nginx:1.27","confirm":true}`); perr != nil {
				errs <- fmt.Sprintf("worker %d pull: %s", n, perr.Code)
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Errorf("并发调用失败：%s", msg)
	}

	if got := exec.stopCount(); got != workers {
		t.Fatalf("期望 %d 次 Stop，实际 %d 次（并发下丢调用）", workers, got)
	}
	if got := exec.execCalls; got != workers {
		t.Fatalf("期望 %d 次 Exec，实际 %d 次", workers, got)
	}
	if got := len(exec.updated); got != workers {
		t.Fatalf("期望 %d 次 Update，实际 %d 次", workers, got)
	}
	if got := len(exec.pulled); got != workers {
		t.Fatalf("期望 %d 次 Pull，实际 %d 次", workers, got)
	}
}

// TestConcurrencyProtectedDecisionConsistent 用多 goroutine 同时请求被保护容器的写动作，
// 断言每一条都拿到 E_UNAUTHORIZED 且没有任何一条产生副作用（权限判定的原子性）。
func TestConcurrencyProtectedDecisionConsistent(t *testing.T) {
	t.Parallel()
	rt, exec := newRuntime("web")

	const workers = 24
	var wg sync.WaitGroup
	var mu sync.Mutex
	denied := 0
	unexpected := make([]string, 0, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, perr := call(rt, "container.restart", `{"id":"web","confirm":true}`)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case perr == nil:
				unexpected = append(unexpected, fmt.Sprintf("worker %d 未被拒绝", n))
			case perr.Code == pluginapi.E_UNAUTHORIZED:
				denied++
			default:
				unexpected = append(unexpected, fmt.Sprintf("worker %d 错误码 %s", n, perr.Code))
			}
		}(i)
	}
	wg.Wait()

	if denied != workers {
		t.Fatalf("期望 %d 条都被 E_UNAUTHORIZED 拒绝，实际 %d 条", workers, denied)
	}
	for _, msg := range unexpected {
		t.Errorf("并发权限判定异常：%s", msg)
	}
	if exec.stopCount() != 0 {
		t.Fatalf("保护容器在并发下产生了 %d 次副作用", exec.stopCount())
	}
}

// TestConcurrencyParallelSubtests 以 t.Parallel 子用例并发压只读方法面，
// 断言并发下每个子用例都返回结构完整的 JSON（没有半写结果）。
func TestConcurrencyParallelSubtests(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime()

	methods := []struct{ method, params string }{
		{"container.list", `{}`},
		{"container.inspect", `{"id":"web"}`},
		{"container.logs", `{"id":"web","tail":1}`},
		{"container.stats", `{"id":"web"}`},
		{"container.images", `{}`},
		{"container.health", `{"id":"web"}`},
	}
	for _, m := range methods {
		m := m
		t.Run(m.method, func(t *testing.T) {
			t.Parallel()
			data := callOK(t, rt, m.method, m.params)
			if len(data) == 0 {
				t.Fatalf("%s 返回空结果", m.method)
			}
		})
	}
}
