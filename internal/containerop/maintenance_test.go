package containerop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// TestSecureBackupFile 备份文件必须直接位于对应 kind 目录内、是普通文件且扩展名正确。
func TestSecureBackupFile(t *testing.T) {
	dir := t.TempDir()
	imageDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(imageDir, "nginx.tar")
	if err := os.WriteFile(good, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := secureBackupFile(dir, BackupKindImage, "nginx.tar"); err != nil || got != good {
		t.Fatalf("basename 应通过：got=%q err=%v", got, err)
	}
	if got, err := secureBackupFile(dir, BackupKindImage, good); err != nil || got != good {
		t.Fatalf("绝对路径应通过：got=%q err=%v", got, err)
	}

	outside := filepath.Join(t.TempDir(), "evil.tar")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(imageDir, "link.tar")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	wrongExt := filepath.Join(imageDir, "nginx.tar.gz")
	if err := os.WriteFile(wrongExt, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		file string
	}{
		{"路径穿越", "../../etc/passwd"},
		{"目录外绝对路径", outside},
		{"符号链接", "link.tar"},
		{"错误扩展名", "nginx.tar.gz"},
		{"空文件名", "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := secureBackupFile(dir, BackupKindImage, tc.file); err == nil {
				t.Fatalf("%q 应被拒绝", tc.file)
			}
		})
	}
}

// TestRotateAndUndo 轮转把最旧文件移入隔离区，undo 再移回；目标存在时跳过不覆盖。
func TestRotateAndUndo(t *testing.T) {
	dir := t.TempDir()
	imageDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	names := []string{"old.tar", "mid.tar", "new.tar"}
	for index, name := range names {
		path := filepath.Join(imageDir, name)
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		// old < mid < new
		mod := time.Now().Add(time.Duration(index-3) * time.Hour)
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	maintenance := NewMaintenance("docker", 0, dir)
	result, err := maintenance.Rotate(context.Background(), RotateRequest{Kind: BackupKindImage, Keep: 2})
	if err != nil {
		t.Fatalf("轮转失败: %v", err)
	}
	if result.Kept != 2 || len(result.Moved) != 1 || filepath.Base(result.Moved[0].From) != "old.tar" {
		t.Fatalf("轮转结果不合格: %+v", result)
	}
	if _, statErr := os.Stat(filepath.Join(imageDir, "old.tar")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("old.tar 应已移出备份目录")
	}
	if _, statErr := os.Stat(result.Moved[0].To); statErr != nil {
		t.Fatalf("隔离文件应存在: %v", statErr)
	}
	manifestPath := filepath.Join(dir, trashDirName, result.RotationID, "manifest.json")
	if _, statErr := os.Stat(manifestPath); statErr != nil {
		t.Fatalf("回滚清单应存在: %v", statErr)
	}

	undo, err := maintenance.UndoRotate(context.Background(), UndoRequest{RotationID: result.RotationID})
	if err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	if len(undo.Restored) != 1 || len(undo.Skipped) != 0 {
		t.Fatalf("回滚结果不合格: %+v", undo)
	}
	if _, statErr := os.Stat(filepath.Join(imageDir, "old.tar")); statErr != nil {
		t.Fatalf("old.tar 应已移回: %v", statErr)
	}

	// 再回滚一次：目标已存在 → 跳过，不覆盖。
	again, err := maintenance.UndoRotate(context.Background(), UndoRequest{RotationID: result.RotationID})
	if err != nil {
		t.Fatalf("二次回滚失败: %v", err)
	}
	if len(again.Restored) != 0 || len(again.Skipped) != 1 {
		t.Fatalf("二次回滚应跳过: %+v", again)
	}
}

// TestRotateRejectsBadInput 轮转拒绝非法 kind / keep / 越界 rotation_id。
func TestRotateRejectsBadInput(t *testing.T) {
	maintenance := NewMaintenance("docker", 0, t.TempDir())
	if _, err := maintenance.Rotate(context.Background(), RotateRequest{Kind: "disk", Keep: 2}); err == nil {
		t.Fatal("非法 kind 应拒绝")
	}
	if _, err := maintenance.Rotate(context.Background(), RotateRequest{Kind: BackupKindImage, Keep: 0}); err == nil {
		t.Fatal("keep=0 应拒绝")
	}
	if _, err := maintenance.UndoRotate(context.Background(), UndoRequest{RotationID: "../etc"}); err == nil {
		t.Fatal("非法 rotation_id 应拒绝")
	}
}

// TestRestoreWithoutDir 未注入状态目录时恢复 fail-closed。
func TestRestoreWithoutDir(t *testing.T) {
	if _, err := NewMaintenance("docker", 0, "").Restore(context.Background(),
		RestoreRequest{Kind: BackupKindImage, File: "x.tar"}); err == nil {
		t.Fatal("未注入备份目录时应拒绝恢复")
	}
}
