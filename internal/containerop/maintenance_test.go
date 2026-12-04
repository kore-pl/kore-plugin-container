package containerop

import (
	"context"
	"strings"
	"testing"
)

// TestParseSystemDFJSON 解析 docker system df --format 的逐行 JSON。
func TestParseSystemDFJSON(t *testing.T) {
	raw := `{"Type":"Images","TotalCount":3,"Active":1,"Size":"1.2GB","Reclaimable":"800MB (66%)"}
{"Type":"Local Volumes","TotalCount":2,"Active":1,"Size":"100MB","Reclaimable":"50MB (50%)"}`
	entries, err := parseSystemDFJSON(raw)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(entries) != 2 || entries[0].Total != 3 || entries[1].Type != "Local Volumes" {
		t.Fatalf("结果不合格: %+v", entries)
	}
}

// TestParseSystemDFJSONReject 缺少 Type 或非 JSON 时返回错误（调用方退回表格解析）。
func TestParseSystemDFJSONReject(t *testing.T) {
	for _, raw := range []string{"", "TYPE TOTAL ACTIVE SIZE", `{"TotalCount":1}`} {
		if _, err := parseSystemDFJSON(raw); err == nil {
			t.Fatalf("%q 应解析失败", raw)
		}
	}
}

// TestParseSystemDFTable 解析文本表格：类型含空格时反向取 4 列。
func TestParseSystemDFTable(t *testing.T) {
	raw := `TYPE            TOTAL     ACTIVE    SIZE      RECLAIMABLE
Images          3         1         1.2GB     800MB (66%)
Local Volumes   2         1         100MB     50MB (50%)
Build Cache     0         0         0B        0B`
	entries := parseSystemDFTable(raw)
	if len(entries) != 3 {
		t.Fatalf("行数=%d，期望 3：%+v", len(entries), entries)
	}
	volume := entries[1]
	if volume.Type != "Local Volumes" || volume.Total != 2 || volume.Active != 1 || volume.Size != "100MB" {
		t.Fatalf("Local Volumes 行不合格: %+v", volume)
	}
}

// TestSanitizeBackupName 文件名收敛：路径分隔符/冒号/控制字符都替换，且不为空。
func TestSanitizeBackupName(t *testing.T) {
	cases := map[string]string{
		"nginx:1.27":        "nginx_1.27",
		"registry:5000/a/b": "registry_5000_a_b",
		"../etc/passwd":     "etc_passwd",
		"":                  "backup",
	}
	for raw, want := range cases {
		if got := sanitizeBackupName(raw); got != want {
			t.Fatalf("sanitizeBackupName(%q)=%q，期望 %q", raw, got, want)
		}
	}
	long := sanitizeBackupName(strings.Repeat("a", 200))
	if len(long) != 80 {
		t.Fatalf("超长名称截断=%d，期望 80", len(long))
	}
}

// TestValidateVolumeName 卷名白名单拒绝路径穿越与危险字符。
func TestValidateVolumeName(t *testing.T) {
	for _, valid := range []string{"data", "app_data", "vol-1", "a.b"} {
		if perr := ValidateVolumeName(valid); perr != nil {
			t.Fatalf("%q 应合法: %v", valid, perr)
		}
	}
	for _, invalid := range []string{"", "-bad", "../etc", "a/b", "a b", "a;rm"} {
		if perr := ValidateVolumeName(invalid); perr == nil {
			t.Fatalf("%q 应拒绝", invalid)
		}
	}
}

// TestMaintenanceBackupWithoutDir 未注入状态目录时备份 fail-closed，不写任意路径。
func TestMaintenanceBackupWithoutDir(t *testing.T) {
	maintenance := NewMaintenance("docker", 0, "")
	if _, err := maintenance.Backup(context.Background(), BackupRequest{Kind: BackupKindImage, Ref: "nginx:1.27"}); err == nil {
		t.Fatal("未注入备份目录时应拒绝")
	}
}

// TestMaintenanceBackupsEmptyDir 未注入目录时列表返回空数组而非错误。
func TestMaintenanceBackupsEmptyDir(t *testing.T) {
	entries, err := NewMaintenance("docker", 0, "").Backups(context.Background())
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	if entries == nil || len(entries) != 0 {
		t.Fatalf("entries=%v，期望空数组", entries)
	}
}
