package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestDispatchEngine container.engine 返回引擎版本与运行态。
func TestDispatchEngine(t *testing.T) {
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
		Method: "container.engine",
	}
	resp, _ := dispatch(req, testConfig(), testRuntime(newFakeExecutor()), testLogger())
	if resp.Error != nil {
		t.Fatalf("engine 意外错误: %v", resp.Error)
	}
	var info containerop.EngineInfo
	if err := json.Unmarshal(resp.Result, &info); err != nil {
		t.Fatalf("解析 engine 结果失败: %v", err)
	}
	if !info.Available || info.EngineVersion != "27.1.1" || !info.Active || !info.Enabled {
		t.Fatalf("engine 结果不合格: %+v", info)
	}
}

// TestDispatchEngineUpgrade container.engine.upgrade 只给计划，executed 恒为 false。
func TestDispatchEngineUpgrade(t *testing.T) {
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
		Method: "container.engine.upgrade",
	}
	resp, _ := dispatch(req, testConfig(), testRuntime(newFakeExecutor()), testLogger())
	if resp.Error != nil {
		t.Fatalf("engine.upgrade 意外错误: %v", resp.Error)
	}
	var plan containerop.EngineUpgrade
	if err := json.Unmarshal(resp.Result, &plan); err != nil {
		t.Fatalf("解析升级计划失败: %v", err)
	}
	if plan.Executed {
		t.Fatal("升级计划不应代执行")
	}
	if !plan.Upgradable || plan.Candidate != "27.2.0" {
		t.Fatalf("升级计划不合格: %+v", plan)
	}
}

// TestDispatchEngineAction 启停动作校验确认与单元白名单，并调用执行面。
func TestDispatchEngineAction(t *testing.T) {
	cases := []struct {
		name   string
		method string
		params string
		want   string
	}{
		{"start 无需确认", "container.engine.start", `{}`, "start:docker"},
		{"stop 需确认", "container.engine.stop", `{"confirm":true}`, "stop:docker"},
		{"restart 指定合法单元", "container.engine.restart", `{"confirm":true,"unit":"docker.service"}`, "restart:docker.service"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := newFakeEngine()
			rt := containerop.NewRuntime(containerop.Options{GOOS: "linux", Engine: engine}, newFakeExecutor())
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
				Method: tc.method, Params: json.RawMessage(tc.params),
			}
			resp, _ := dispatch(req, testConfig(), rt, testLogger())
			if resp.Error != nil {
				t.Fatalf("%s 意外错误: %v", tc.method, resp.Error)
			}
			if len(engine.calls) == 0 || engine.calls[0] != tc.want {
				t.Fatalf("执行面调用=%v，期望首项 %q", engine.calls, tc.want)
			}
		})
	}
}

// TestDispatchEngineActionReject stop/restart 缺确认、单元越界、动作越界都拒绝。
func TestDispatchEngineActionReject(t *testing.T) {
	cases := []struct {
		method string
		params string
		code   string
		want   string
	}{
		{"container.engine.stop", `{}`, pluginapi.E_INVALID, "二次确认"},
		{"container.engine.restart", `{}`, pluginapi.E_INVALID, "二次确认"},
		{"container.engine.start", `{"unit":"ssh"}`, pluginapi.E_INVALID, "不支持的引擎单元"},
		{"container.nope", `{}`, pluginapi.E_NOTFOUND, "未知方法"},
	}
	for _, tc := range cases {
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
			Method: tc.method, Params: json.RawMessage(tc.params),
		}
		resp, _ := dispatch(req, testConfig(), testRuntime(newFakeExecutor()), testLogger())
		if resp.Error == nil || resp.Error.Code != tc.code {
			t.Fatalf("%s 错误=%v，期望 %q", tc.method, resp.Error, tc.code)
		}
		if !strings.Contains(resp.Error.Message, tc.want) {
			t.Fatalf("%s message=%q，未含 %q", tc.method, resp.Error.Message, tc.want)
		}
	}
}

// TestEngineControlWithoutRoot 提权通道缺失时 E_NEED_ROOT，不退化为进程内 sudo。
func TestEngineControlWithoutRoot(t *testing.T) {
	engine := containerop.NewEngine("docker", 0, nil)
	err := engine.Control(context.Background(), "stop", "docker")
	if err == nil || !strings.Contains(err.Error(), pluginapi.E_NEED_ROOT) {
		t.Fatalf("错误=%v，期望 E_NEED_ROOT", err)
	}
}
