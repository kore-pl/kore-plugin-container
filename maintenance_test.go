package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestDispatchDiskUsage container.diskUsage 返回 docker system df 结构。
func TestDispatchDiskUsage(t *testing.T) {
	req := &pluginapi.Request{Type: pluginapi.TypeRequest, ID: "id", ReqID: "r", Method: "container.diskUsage"}
	resp, _ := dispatch(req, testConfig(), testRuntime(newFakeExecutor()), testLogger())
	if resp.Error != nil {
		t.Fatalf("diskUsage 意外错误: %v", resp.Error)
	}
	var result containerop.DiskUsageResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析结果失败: %v", err)
	}
	if len(result.Entries) != 1 || result.Entries[0].Type != "Images" || result.Entries[0].Total != 3 {
		t.Fatalf("diskUsage 结果不合格: %+v", result)
	}
}

// TestDispatchBackups container.backups 列出历史备份。
func TestDispatchBackups(t *testing.T) {
	req := &pluginapi.Request{Type: pluginapi.TypeRequest, ID: "id", ReqID: "r", Method: "container.backups"}
	resp, _ := dispatch(req, testConfig(), testRuntime(newFakeExecutor()), testLogger())
	if resp.Error != nil {
		t.Fatalf("backups 意外错误: %v", resp.Error)
	}
	var entries []containerop.BackupEntry
	if err := json.Unmarshal(resp.Result, &entries); err != nil {
		t.Fatalf("解析结果失败: %v", err)
	}
	if len(entries) != 1 || entries[0].Kind != "image" {
		t.Fatalf("backups 结果不合格: %+v", entries)
	}
}

// TestDispatchBackupImage container.backup 镜像备份：校验通过后交给执行面。
func TestDispatchBackupImage(t *testing.T) {
	maintenance := newFakeMaintenance()
	rt := containerop.NewRuntime(containerop.Options{
		GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
	}, newFakeExecutor())
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
		Method: "container.backup",
		Params: json.RawMessage(`{"kind":"image","ref":"nginx:1.27","confirm":true}`),
	}
	resp, _ := dispatch(req, testConfig(), rt, testLogger())
	if resp.Error != nil {
		t.Fatalf("backup 意外错误: %v", resp.Error)
	}
	if len(maintenance.calls) != 1 || maintenance.calls[0] != "backup" {
		t.Fatalf("执行面调用=%v", maintenance.calls)
	}
	if maintenance.last.Kind != "image" || maintenance.last.Ref != "nginx:1.27" {
		t.Fatalf("请求透传不合格: %+v", maintenance.last)
	}
}

// TestDispatchRestore container.restore：校验通过后交给执行面，并透传 overwrite。
func TestDispatchRestore(t *testing.T) {
	maintenance := newFakeMaintenance()
	rt := containerop.NewRuntime(containerop.Options{
		GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
	}, newFakeExecutor())
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r", Method: "container.restore",
		Params: json.RawMessage(`{"kind":"image","file":"/backups/nginx.tar","overwrite":true,"confirm":true}`),
	}
	resp, _ := dispatch(req, testConfig(), rt, testLogger())
	if resp.Error != nil {
		t.Fatalf("restore 意外错误: %v", resp.Error)
	}
	if len(maintenance.calls) != 1 || maintenance.calls[0] != "restore" {
		t.Fatalf("执行面调用=%v", maintenance.calls)
	}
	if maintenance.lastRest.Kind != "image" || !maintenance.lastRest.Overwrite {
		t.Fatalf("请求透传不合格: %+v", maintenance.lastRest)
	}
}

// TestDispatchRestoreReject 恢复的类型/卷名/文件/确认/helper 非法输入在触达执行面前拒绝。
func TestDispatchRestoreReject(t *testing.T) {
	cases := []struct {
		name   string
		params string
		want   string
	}{
		{"未知类型", `{"kind":"disk","file":"x.tar","confirm":true}`, "未知恢复类型"},
		{"卷名穿越", `{"kind":"volume","ref":"../../etc","file":"x.tar.gz","confirm":true}`, "卷名"},
		{"空文件", `{"kind":"image","ref":"nginx:1.27","confirm":true}`, "file 不能为空"},
		{"缺确认", `{"kind":"image","file":"x.tar"}`, "二次确认"},
		{"helper 非法", `{"kind":"volume","ref":"data","file":"x.tar.gz","helper_image":"-x","confirm":true}`, "helper_image"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maintenance := newFakeMaintenance()
			rt := containerop.NewRuntime(containerop.Options{
				GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
			}, newFakeExecutor())
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
				Method: "container.restore", Params: json.RawMessage(tc.params),
			}
			resp, _ := dispatch(req, testConfig(), rt, testLogger())
			if resp.Error == nil || resp.Error.Code != pluginapi.E_INVALID {
				t.Fatalf("错误=%v，期望 E_INVALID", resp.Error)
			}
			if len(maintenance.calls) != 0 {
				t.Fatalf("非法输入不应触达执行面: %v", maintenance.calls)
			}
			if !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("message=%q，未含 %q", resp.Error.Message, tc.want)
			}
		})
	}
}

// TestDispatchBackupRotate 轮转 kind 留空时两者都执行，并透传 keep。
func TestDispatchBackupRotate(t *testing.T) {
	maintenance := newFakeMaintenance()
	rt := containerop.NewRuntime(containerop.Options{
		GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
	}, newFakeExecutor())
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r", Method: "container.backup.rotate",
		Params: json.RawMessage(`{"keep":2,"confirm":true}`),
	}
	resp, _ := dispatch(req, testConfig(), rt, testLogger())
	if resp.Error != nil {
		t.Fatalf("rotate 意外错误: %v", resp.Error)
	}
	if len(maintenance.calls) != 2 || maintenance.calls[0] != "rotate:image" || maintenance.calls[1] != "rotate:volume" {
		t.Fatalf("执行面调用=%v", maintenance.calls)
	}
	var result containerop.RotateResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析结果失败: %v", err)
	}
	if len(result.Results) != 2 || result.Results[0].Keep != 2 {
		t.Fatalf("轮转结果不合格: %+v", result)
	}
}

// TestDispatchBackupRotateReject keep 越界 / 未知 kind / 缺确认。
func TestDispatchBackupRotateReject(t *testing.T) {
	cases := []struct {
		name   string
		params string
		want   string
	}{
		{"keep 为 0", `{"keep":0,"confirm":true}`, "keep 必须在"},
		{"keep 超限", `{"keep":201,"confirm":true}`, "keep 必须在"},
		{"未知 kind", `{"kind":"disk","keep":1,"confirm":true}`, "未知轮转类型"},
		{"缺确认", `{"keep":1}`, "二次确认"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maintenance := newFakeMaintenance()
			rt := containerop.NewRuntime(containerop.Options{
				GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
			}, newFakeExecutor())
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
				Method: "container.backup.rotate", Params: json.RawMessage(tc.params),
			}
			resp, _ := dispatch(req, testConfig(), rt, testLogger())
			if resp.Error == nil || resp.Error.Code != pluginapi.E_INVALID {
				t.Fatalf("错误=%v，期望 E_INVALID", resp.Error)
			}
			if len(maintenance.calls) != 0 {
				t.Fatalf("非法输入不应触达执行面: %v", maintenance.calls)
			}
			if !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("message=%q，未含 %q", resp.Error.Message, tc.want)
			}
		})
	}
}

// TestDispatchBackupRotateUndo 回滚轮转：校验 rotation_id 与 confirm 后交给执行面。
func TestDispatchBackupRotateUndo(t *testing.T) {
	maintenance := newFakeMaintenance()
	rt := containerop.NewRuntime(containerop.Options{
		GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
	}, newFakeExecutor())
	req := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id", ReqID: "r", Method: "container.backup.rotate.undo",
		Params: json.RawMessage(`{"rotation_id":"20261204T100000.000000000Z-deadbeef","confirm":true}`),
	}
	resp, _ := dispatch(req, testConfig(), rt, testLogger())
	if resp.Error != nil {
		t.Fatalf("undo 意外错误: %v", resp.Error)
	}
	if len(maintenance.calls) != 1 || maintenance.calls[0] != "undo" {
		t.Fatalf("执行面调用=%v", maintenance.calls)
	}
	if maintenance.lastUndo.RotationID == "" {
		t.Fatal("rotation_id 未透传")
	}

	for _, params := range []string{`{"confirm":true}`, `{"rotation_id":"20261204T100000.000000000Z-deadbeef"}`} {
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
			Method: "container.backup.rotate.undo", Params: json.RawMessage(params),
		}
		resp, _ := dispatch(req, testConfig(), rt, testLogger())
		if resp.Error == nil || resp.Error.Code != pluginapi.E_INVALID {
			t.Fatalf("params=%s 错误=%v，期望 E_INVALID", params, resp.Error)
		}
	}
}
func TestDispatchBackupReject(t *testing.T) {
	cases := []struct {
		name   string
		params string
		want   string
	}{
		{"未知类型", `{"kind":"disk","ref":"x","confirm":true}`, "未知备份类型"},
		{"镜像引用非法", `{"kind":"image","ref":"-bad","confirm":true}`, "镜像"},
		{"卷名穿越", `{"kind":"volume","ref":"../../etc","confirm":true}`, "卷名"},
		{"缺确认", `{"kind":"image","ref":"nginx:1.27"}`, "二次确认"},
		{"helper 非法", `{"kind":"volume","ref":"data","helper_image":"-x","confirm":true}`, "helper_image"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maintenance := newFakeMaintenance()
			rt := containerop.NewRuntime(containerop.Options{
				GOOS: "linux", Engine: newFakeEngine(), Maintenance: maintenance,
			}, newFakeExecutor())
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "id", ReqID: "r",
				Method: "container.backup", Params: json.RawMessage(tc.params),
			}
			resp, _ := dispatch(req, testConfig(), rt, testLogger())
			if resp.Error == nil || resp.Error.Code != pluginapi.E_INVALID {
				t.Fatalf("错误=%v，期望 E_INVALID", resp.Error)
			}
			if len(maintenance.calls) != 0 {
				t.Fatalf("非法输入不应触达执行面: %v", maintenance.calls)
			}
			if !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("message=%q，未含 %q", resp.Error.Message, tc.want)
			}
		})
	}
}
