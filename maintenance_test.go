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

// TestDispatchBackupReject 类型/引用/确认/卷名/helper 镜像的非法输入在触达执行面之前拒绝。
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
