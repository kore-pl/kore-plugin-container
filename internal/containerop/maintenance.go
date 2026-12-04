package containerop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件实现容器侧 D6 备份（镜像 / 卷）与 D7 引擎级磁盘占用（docker system df）。
//
// 边界：
//   - 备份产物只写插件状态目录（<KORE_STATE_DIR>/container-backups），不写宿主配置；
//   - 镜像备份用 `docker image save`；卷备份用一次性 helper 容器（docker run --rm，
//     只读挂载卷），helper 镜像必须已存在于本机，插件不静默联网拉取；
//   - 所有 argv 固定、不经 shell，用户输入（镜像引用 / 卷名）先过白名单再进 argv。

const (
	// BackupKindImage / BackupKindVolume 是 D6 支持的两类备份对象。
	BackupKindImage  = "image"
	BackupKindVolume = "volume"
	// DefaultBackupHelperImage 是卷备份使用的 helper 镜像（需本机已有）。
	DefaultBackupHelperImage = "alpine:3"
	// MaxBackupEntries 是 container.backups 单次返回上限。
	MaxBackupEntries = 200
)

// volumeNameRE 是 Docker 卷名形状（首字符字母数字，后续允许 _ . -）。
var volumeNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// ValidateVolumeName 校验卷名并拒绝路径穿越/注入形状（容器备份入口使用）。
func ValidateVolumeName(raw string) *pluginapi.Error {
	name := strings.TrimSpace(raw)
	if name == "" {
		return invalid("卷名不能为空")
	}
	if !volumeNameRE.MatchString(name) {
		return invalid("卷名 " + raw + " 不合法：只允许字母数字开头、含 _ . - 的 1–255 位名称")
	}
	return nil
}

// DiskUsageEntry 是 docker system df 的一行。
type DiskUsageEntry struct {
	// Type 是资源类型：Images / Containers / Local Volumes / Build Cache。
	Type string `json:"type"`
	// Total / Active 是数量。
	Total  int `json:"total"`
	Active int `json:"active"`
	// Size / Reclaimable 是 docker 给出的人类可读值（原样透传，不换算）。
	Size        string `json:"size"`
	Reclaimable string `json:"reclaimable"`
}

// DiskUsageResult 是 container.diskUsage 的结果。
type DiskUsageResult struct {
	Entries []DiskUsageEntry `json:"entries"`
	// CheckedAt 是探测时间（RFC3339）。
	CheckedAt string `json:"checked_at"`
	// Hint 是降级说明（例如 --format 不可用时退回文本解析）。
	Hint string `json:"hint,omitempty"`
}

// BackupRequest 是一次备份请求（已由方法面完成白名单校验）。
type BackupRequest struct {
	// Kind 是 image / volume。
	Kind string
	// Ref 是镜像引用或卷名。
	Ref string
	// HelperImage 是卷备份使用的 helper 镜像；空取 DefaultBackupHelperImage。
	HelperImage string
}

// BackupResult 是一次备份的真实结果。
type BackupResult struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
	// Path 是产物绝对路径（位于插件状态目录内）。
	Path string `json:"path"`
	// Bytes 是产物大小（字节）。
	Bytes int64 `json:"bytes"`
	// Command 是实际执行的命令（审计展示；不含 shell 拼接）。
	Command string `json:"command"`
	// CreatedAt 是备份时间（RFC3339）。
	CreatedAt string `json:"created_at"`
	// Note / Hint 是限制与下一步说明。
	Note string `json:"note,omitempty"`
	Hint string `json:"hint,omitempty"`
}

// BackupEntry 是 container.backups 列出的一条历史备份。
type BackupEntry struct {
	Kind      string `json:"kind"`
	File      string `json:"file"`
	Bytes     int64  `json:"bytes"`
	CreatedAt string `json:"created_at"`
}

// MaintenanceDriver 是 D6/D7 的执行面：生产为本机 docker + 状态目录，测试可注入假实现。
type MaintenanceDriver interface {
	// DiskUsage 读取 docker system df。
	DiskUsage(ctx context.Context) (DiskUsageResult, error)
	// Backup 生成一次备份并返回产物信息。
	Backup(ctx context.Context, request BackupRequest) (BackupResult, error)
	// Backups 列出插件状态目录内的历史备份。
	Backups(ctx context.Context) ([]BackupEntry, error)
}

// Maintenance 是本机 docker 实现。
type Maintenance struct {
	client *Client
	dir    string
}

// NewMaintenance 构造维护执行面；dir 为空表示未注入状态目录（备份方法 fail-closed）。
func NewMaintenance(bin string, timeout time.Duration, dir string) *Maintenance {
	return &Maintenance{client: NewClient(bin, timeout), dir: strings.TrimSpace(dir)}
}

// DiskUsage 读取 docker system df：优先 JSON 行，失败退回文本表格解析。
func (m *Maintenance) DiskUsage(ctx context.Context) (DiskUsageResult, error) {
	checkedAt := time.Now().Format(time.RFC3339)
	if out, err := m.client.run("system", "df", "--format", "{{json .}}"); err == nil {
		if entries, parseErr := parseSystemDFJSON(string(out)); parseErr == nil {
			return DiskUsageResult{Entries: entries, CheckedAt: checkedAt}, nil
		}
	}
	out, err := m.client.run("system", "df")
	if err != nil {
		return DiskUsageResult{}, err
	}
	entries := parseSystemDFTable(string(out))
	return DiskUsageResult{
		Entries:   entries,
		CheckedAt: checkedAt,
		Hint:      "docker system df --format 不可用，已退回文本表格解析；数值为 docker 原样输出。",
	}, nil
}

// parseSystemDFJSON 解析 `docker system df --format '{{json .}}'` 的逐行 JSON。
func parseSystemDFJSON(raw string) ([]DiskUsageEntry, error) {
	entries := make([]DiskUsageEntry, 0, 4)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var payload struct {
			Type        string      `json:"Type"`
			TotalCount  json.Number `json:"TotalCount"`
			Active      json.Number `json:"Active"`
			Size        string      `json:"Size"`
			Reclaimable string      `json:"Reclaimable"`
		}
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			return nil, err
		}
		entry := DiskUsageEntry{Type: payload.Type, Size: payload.Size, Reclaimable: payload.Reclaimable}
		if value, err := strconv.Atoi(payload.TotalCount.String()); err == nil {
			entry.Total = value
		}
		if value, err := strconv.Atoi(payload.Active.String()); err == nil {
			entry.Active = value
		}
		if entry.Type == "" {
			return nil, errors.New("docker system df 输出缺少 Type")
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, errors.New("docker system df 输出为空")
	}
	return entries, nil
}

// systemDFRowRE 匹配 `docker system df` 文本行：类型（可含空格）+ 数字 + 数字 + 尺寸 + 可回收。
var systemDFRowRE = regexp.MustCompile(`^\s*(.+?)\s+(\d+)\s+(\d+)\s+([0-9.]+\s*[A-Za-z]+)\s+(.+?)\s*$`)

// parseSystemDFTable 解析 `docker system df` 的文本表格（列宽与可回收列的百分比不定）。
func parseSystemDFTable(raw string) []DiskUsageEntry {
	entries := make([]DiskUsageEntry, 0, 4)
	for _, line := range strings.Split(raw, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), "") || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "TYPE") {
			continue
		}
		match := systemDFRowRE.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		total, _ := strconv.Atoi(match[2])
		active, _ := strconv.Atoi(match[3])
		entries = append(entries, DiskUsageEntry{
			Type: strings.TrimSpace(match[1]), Total: total, Active: active,
			Size: strings.TrimSpace(match[4]), Reclaimable: strings.TrimSpace(match[5]),
		})
	}
	return entries
}

// Backup 生成镜像或卷备份，产物落插件状态目录。
func (m *Maintenance) Backup(ctx context.Context, request BackupRequest) (BackupResult, error) {
	if m.dir == "" {
		return BackupResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"KORE_STATE_DIR 未设置，无法定位备份目录；请由内核启动插件（会注入状态目录）或设置该环境变量")
	}
	createdAt := time.Now().Format(time.RFC3339)
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	switch request.Kind {
	case BackupKindImage:
		return m.backupImage(request.Ref, stamp, createdAt)
	case BackupKindVolume:
		return m.backupVolume(ctx, request, stamp, createdAt)
	default:
		return BackupResult{}, opErrorf(pluginapi.E_INVALID, "未知备份类型 %q：只允许 image / volume", request.Kind)
	}
}

// backupImage 执行 docker image save -o <file> <ref>。
func (m *Maintenance) backupImage(ref, stamp, createdAt string) (BackupResult, error) {
	dir := filepath.Join(m.dir, "images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return BackupResult{}, opErrorf(pluginapi.E_INTERNAL, "创建备份目录失败：%v", err)
	}
	path := filepath.Join(dir, sanitizeBackupName(ref)+"_"+stamp+".tar")
	if _, err := m.client.run("image", "save", "-o", path, ref); err != nil {
		return BackupResult{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return BackupResult{}, opErrorf(pluginapi.E_INTERNAL, "备份文件已生成但无法读取大小：%v", err)
	}
	return BackupResult{
		Kind: BackupKindImage, Ref: ref, Path: path, Bytes: info.Size(),
		Command: "docker image save -o " + path + " " + ref, CreatedAt: createdAt,
		Hint: "镜像备份可用 docker load -i <文件> 恢复。",
	}, nil
}

// backupVolume 用一次性 helper 容器把卷只读打包到插件状态目录。
func (m *Maintenance) backupVolume(ctx context.Context, request BackupRequest, stamp, createdAt string) (BackupResult, error) {
	helper := strings.TrimSpace(request.HelperImage)
	if helper == "" {
		helper = DefaultBackupHelperImage
	}
	if _, err := m.client.run("image", "inspect", "--format", "{{.Id}}", helper); err != nil {
		return BackupResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"helper 镜像 %s 不在本机：请先执行 docker pull %s（或用 helper_image 指定已有镜像），插件不静默联网拉取", helper, helper)
	}
	dir := filepath.Join(m.dir, "volumes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return BackupResult{}, opErrorf(pluginapi.E_INTERNAL, "创建备份目录失败：%v", err)
	}
	file := sanitizeBackupName(request.Ref) + "_" + stamp + ".tar.gz"
	path := filepath.Join(dir, file)
	args := []string{
		"run", "--rm", "--network", "none",
		"-v", request.Ref + ":/src:ro",
		"-v", dir + ":/backup",
		helper, "tar", "czf", "/backup/" + file, "-C", "/src", ".",
	}
	if _, err := m.client.run(args...); err != nil {
		return BackupResult{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return BackupResult{}, opErrorf(pluginapi.E_INTERNAL, "卷备份已执行但产物不可见（%s）：检查 docker daemon 与插件状态目录是否在同一宿主机路径", path)
	}
	return BackupResult{
		Kind: BackupKindVolume, Ref: request.Ref, Path: path, Bytes: info.Size(),
		Command: "docker " + strings.Join(args, " "), CreatedAt: createdAt,
		Note: "卷备份经一次性容器只读打包；SELinux 强制模式下如失败，请先给备份目录设置容器可写标签。",
		Hint: "恢复：用同镜像把备份目录挂到 /backup，执行 tar xzf /backup/" + file + " -C <目标卷挂载点>。",
	}, nil
}

// Backups 列出插件状态目录内的历史备份（按时间倒序）。
func (m *Maintenance) Backups(_ context.Context) ([]BackupEntry, error) {
	if m.dir == "" {
		return []BackupEntry{}, nil
	}
	entries := make([]BackupEntry, 0, 8)
	for _, kind := range []string{BackupKindImage, BackupKindVolume} {
		dir := filepath.Join(m.dir, kind+"s")
		items, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, opErrorf(pluginapi.E_INTERNAL, "读取备份目录失败：%v", err)
		}
		for _, item := range items {
			if item.IsDir() {
				continue
			}
			info, err := item.Info()
			if err != nil {
				continue
			}
			entries = append(entries, BackupEntry{
				Kind: kind, File: filepath.Join(dir, item.Name()),
				Bytes: info.Size(), CreatedAt: info.ModTime().Format(time.RFC3339),
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].CreatedAt > entries[j].CreatedAt })
	if len(entries) > MaxBackupEntries {
		entries = entries[:MaxBackupEntries]
	}
	return entries, nil
}

// sanitizeBackupName 把镜像引用/卷名收敛为安全文件名（去路径分隔符与控制字符）。
func sanitizeBackupName(raw string) string {
	var builder strings.Builder
	for _, char := range raw {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9', char == '.', char == '-', char == '_':
			builder.WriteRune(char)
		default:
			builder.WriteByte('_')
		}
		if builder.Len() >= 80 {
			break
		}
	}
	name := strings.Trim(builder.String(), "._-")
	if name == "" {
		return "backup"
	}
	return name
}

// 编译期断言：Maintenance 实现 MaintenanceDriver。
var _ MaintenanceDriver = (*Maintenance)(nil)
