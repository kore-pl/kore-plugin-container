package containerop

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	// MinRotateKeep / MaxRotateKeep 是轮转保留份数区间。
	MinRotateKeep = 1
	MaxRotateKeep = 200
	// trashDirName 是轮转隔离目录：被轮转的备份移动到这里而不是删除，供 undo 回滚。
	trashDirName = ".trash"
	// rotationIDRE 是轮转批次 id 形状（UTC 时间戳 + 随机后缀）。
	rotationIDRE = `^[0-9]{8}T[0-9]{6}\.[0-9]{9}Z-[0-9a-f]{8}$`
)

// volumeNameRE 是 Docker 卷名形状（首字符字母数字，后续允许 _ . -）。
var volumeNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// ValidateVolumeName 校验卷名并拒绝路径穿越/注入形状（容器备份入口使用）。
func ValidateVolumeName(raw string) *pluginapi.Error {
	name := strings.TrimSpace(raw)
	if name == "" {
		return invalid("卷名不能为空，请填写以字母数字开头的卷名")
	}
	if !volumeNameRE.MatchString(name) {
		return invalid("卷名不合法，请改为以字母数字开头、含 _ . - 的 1–255 位名称: " + raw)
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

// RestoreRequest 是一次恢复请求（文件必须位于插件备份目录白名单内）。
type RestoreRequest struct {
	// Kind 是 image / volume。
	Kind string
	// Ref 是卷名（image 恢复从备份清单读取引用，不使用该字段）。
	Ref string
	// File 是备份文件路径或文件名。
	File string
	// HelperImage 是卷恢复使用的 helper 镜像；空取 DefaultBackupHelperImage。
	HelperImage string
	// Overwrite 为 false 时，目标镜像标签/卷内容已存在即拒绝覆盖。
	Overwrite bool
}

// RestoreResult 是一次恢复的真实结果。
type RestoreResult struct {
	Kind      string `json:"kind"`
	Ref       string `json:"ref,omitempty"`
	File      string `json:"file"`
	Command   string `json:"command"`
	OK        bool   `json:"ok"`
	Overwrite bool   `json:"overwrite"`
	// LoadedRefs 是 docker image load 报告的已加载引用。
	LoadedRefs []string `json:"loaded_refs,omitempty"`
	Note       string   `json:"note,omitempty"`
	Hint       string   `json:"hint,omitempty"`
}

// RotateRequest 是一次轮转请求；Kind 为空表示 image + volume（由调用层展开）。
type RotateRequest struct {
	Kind string
	// Keep 是每个 kind 保留的最新份数。
	Keep int
}

// BackupMove 记录一次可回滚的文件移动（From 是原路径，To 是隔离区路径）。
type BackupMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// RotateKindResult 是单个 kind 的轮转结果。
type RotateKindResult struct {
	Kind          string       `json:"kind"`
	Keep          int          `json:"keep"`
	Kept          int          `json:"kept"`
	RotationID    string       `json:"rotation_id,omitempty"`
	QuarantineDir string       `json:"quarantine_dir,omitempty"`
	Moved         []BackupMove `json:"moved"`
}

// RotateResult 是 container.backup.rotate 的聚合结果。
type RotateResult struct {
	CheckedAt string             `json:"checked_at"`
	Results   []RotateKindResult `json:"results"`
}

// UndoRequest 是一次轮转回滚请求。
type UndoRequest struct {
	RotationID string
}

// UndoResult 是轮转回滚结果：Restored 为已移回的原路径，Skipped 为目标已存在而跳过的路径。
type UndoResult struct {
	RotationID string       `json:"rotation_id"`
	Restored   []BackupMove `json:"restored"`
	Skipped    []string     `json:"skipped"`
}

// rotationManifest 是轮转隔离区的回滚清单。
type rotationManifest struct {
	RotationID string       `json:"rotation_id"`
	CreatedAt  string       `json:"created_at"`
	Moves      []BackupMove `json:"moves"`
}

// MaintenanceDriver 是 D6/D7 的执行面：生产为本机 docker + 状态目录，测试可注入假实现。
type MaintenanceDriver interface {
	// DiskUsage 读取 docker system df。
	DiskUsage(ctx context.Context) (DiskUsageResult, error)
	// Backup 生成一次备份并返回产物信息。
	Backup(ctx context.Context, request BackupRequest) (BackupResult, error)
	// Backups 列出插件状态目录内的历史备份。
	Backups(ctx context.Context) ([]BackupEntry, error)
	// Restore 从插件状态目录内的备份恢复镜像或卷。
	Restore(ctx context.Context, request RestoreRequest) (RestoreResult, error)
	// Rotate 把超出保留份数的备份移入隔离区，返回可回滚的移动清单。
	Rotate(ctx context.Context, request RotateRequest) (RotateKindResult, error)
	// UndoRotate 把一次轮转移入隔离区的文件移回原位（不覆盖已存在目标）。
	UndoRotate(ctx context.Context, request UndoRequest) (UndoResult, error)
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
	if _, statErr := os.Lstat(path); statErr == nil {
		return BackupResult{}, opErrorf(pluginapi.E_CONFLICT,
			"备份文件已存在，拒绝覆盖：%s；请稍后重试，或先轮转旧备份", path)
	}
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
	if _, statErr := os.Lstat(path); statErr == nil {
		return BackupResult{}, opErrorf(pluginapi.E_CONFLICT,
			"备份文件已存在，拒绝覆盖：%s；请稍后重试，或先轮转旧备份", path)
	}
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

// backupExtension 返回 kind 对应的备份文件扩展名。
func backupExtension(kind string) string {
	if kind == BackupKindVolume {
		return ".tar.gz"
	}
	return ".tar"
}

// secureBackupFile 把用户给的备份文件收敛到 <dir>/<kind>s/ 内的普通文件：
// 拒绝路径穿越、符号链接、非普通文件与扩展名不符。
func secureBackupFile(dir, kind, file string) (string, error) {
	kindDir := filepath.Clean(filepath.Join(dir, kind+"s"))
	name := strings.TrimSpace(file)
	if name == "" {
		return "", opErrorf(pluginapi.E_INVALID, "file 不能为空：请用 container.backups 返回的 file 路径")
	}
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(kindDir, path)
	}
	path = filepath.Clean(path)
	if filepath.Dir(path) != kindDir {
		return "", opErrorf(pluginapi.E_INVALID, "备份文件必须直接位于 %s 内：%s", kindDir, file)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", opErrorf(pluginapi.E_NOTFOUND, "备份文件不存在：%s", path)
		}
		return "", opErrorf(pluginapi.E_INTERNAL, "读取备份文件信息失败：%v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", opErrorf(pluginapi.E_INVALID, "备份文件不能是符号链接：%s", path)
	}
	if !info.Mode().IsRegular() {
		return "", opErrorf(pluginapi.E_INVALID, "备份文件必须是普通文件：%s", path)
	}
	if !strings.HasSuffix(path, backupExtension(kind)) {
		return "", opErrorf(pluginapi.E_INVALID, "%s 备份文件扩展名必须是 %s：%s", kind, backupExtension(kind), path)
	}
	return path, nil
}

// Restore 从备份恢复镜像或卷；默认不覆盖已存在的目标。
func (m *Maintenance) Restore(ctx context.Context, request RestoreRequest) (RestoreResult, error) {
	if m.dir == "" {
		return RestoreResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"KORE_STATE_DIR 未设置，无法定位备份目录；请由内核启动插件（会注入状态目录）或设置该环境变量")
	}
	switch request.Kind {
	case BackupKindImage:
		return m.restoreImage(request)
	case BackupKindVolume:
		return m.restoreVolume(ctx, request)
	default:
		return RestoreResult{}, opErrorf(pluginapi.E_INVALID, "未知恢复类型 %q：只允许 image / volume", request.Kind)
	}
}

// restoreImage 从 docker image save 产物恢复镜像；overwrite=false 时遇到已存在标签即拒绝。
func (m *Maintenance) restoreImage(request RestoreRequest) (RestoreResult, error) {
	path, err := secureBackupFile(m.dir, BackupKindImage, request.File)
	if err != nil {
		return RestoreResult{}, err
	}
	tags, err := imageBackupRepoTags(path)
	if err != nil {
		return RestoreResult{}, opferr(pluginapi.E_INVALID, "无法读取镜像备份清单：%v", err)
	}
	note := ""
	if len(tags) == 0 {
		note = "备份清单未包含 RepoTags，无法预检标签覆盖；已按 overwrite 参数直接加载。"
	}
	if !request.Overwrite && len(tags) > 0 {
		conflicts := existingImageTags(m.client, tags)
		if len(conflicts) > 0 {
			return RestoreResult{}, opErrorf(pluginapi.E_CONFLICT,
				"镜像标签已存在，拒绝覆盖：%s；确认要覆盖请传 overwrite=true", strings.Join(conflicts, ", "))
		}
	}
	out, runErr := m.client.run("image", "load", "-i", path)
	if runErr != nil {
		return RestoreResult{}, runErr
	}
	return RestoreResult{
		Kind: BackupKindImage, File: path,
		Command: "docker image load -i " + path, OK: true,
		Overwrite: request.Overwrite, LoadedRefs: parseLoadedImageRefs(string(out)),
		Note: note,
		Hint: "恢复完成；用 container.images 核对已加载的仓库标签。",
	}, nil
}

// restoreVolume 用一次性 helper 容器把备份解包到目标卷；overwrite=false 时非空卷拒绝。
func (m *Maintenance) restoreVolume(ctx context.Context, request RestoreRequest) (RestoreResult, error) {
	helper := strings.TrimSpace(request.HelperImage)
	if helper == "" {
		helper = DefaultBackupHelperImage
	}
	if _, err := m.client.run("image", "inspect", "--format", "{{.Id}}", helper); err != nil {
		return RestoreResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"helper 镜像 %s 不在本机：请先执行 docker pull %s（或用 helper_image 指定已有镜像），插件不静默联网拉取", helper, helper)
	}
	path, err := secureBackupFile(m.dir, BackupKindVolume, request.File)
	if err != nil {
		return RestoreResult{}, err
	}
	if !request.Overwrite {
		out, checkErr := m.client.run("run", "--rm", "--network", "none",
			"-v", request.Ref+":/dst", helper,
			"find", "/dst", "-mindepth", "1", "-maxdepth", "1", "-print", "-quit")
		if checkErr != nil {
			return RestoreResult{}, checkErr
		}
		if strings.TrimSpace(string(out)) != "" {
			return RestoreResult{}, opErrorf(pluginapi.E_CONFLICT,
				"目标卷 %s 非空，拒绝覆盖；确认要覆盖请传 overwrite=true（备份中不存在的文件不会被删除）", request.Ref)
		}
	}
	kindDir := filepath.Join(m.dir, "volumes")
	base := filepath.Base(path)
	args := []string{
		"run", "--rm", "--network", "none",
		"-v", request.Ref + ":/dst",
		"-v", kindDir + ":/backup",
		helper, "tar", "xzf", "/backup/" + base, "-C", "/dst",
	}
	if _, runErr := m.client.run(args...); runErr != nil {
		return RestoreResult{}, runErr
	}
	return RestoreResult{
		Kind: BackupKindVolume, Ref: request.Ref, File: path,
		Command: "docker " + strings.Join(args, " "), OK: true, Overwrite: request.Overwrite,
		Note: "恢复会覆盖同名文件，但不会删除备份中不存在的文件；SELinux 强制模式下如失败，请先给目标卷设置容器可写标签。",
		Hint: "恢复后重新启动使用该卷的容器以生效。",
	}, nil
}

// opferr 是 opErrorf 的 error 返回形式，便于在 error 返回处直接使用。
func opferr(code, format string, args ...any) error { return opErrorf(code, format, args...) }

// imageBackupRepoTags 读取 docker save 产物的 manifest.json，汇总 RepoTags。
// 找不到 manifest.json 时返回空切片（OCI 归档等非 docker save 格式）。
func imageBackupRepoTags(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	reader := tar.NewReader(file)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return []string{}, nil
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg || filepath.Base(header.Name) != "manifest.json" {
			continue
		}
		var entries []struct {
			RepoTags []string `json:"RepoTags"`
		}
		if err := json.NewDecoder(io.LimitReader(reader, 1<<20)).Decode(&entries); err != nil {
			return nil, err
		}
		tags := make([]string, 0, len(entries))
		for _, entry := range entries {
			tags = append(tags, entry.RepoTags...)
		}
		return tags, nil
	}
}

// existingImageTags 返回本机已存在的镜像标签（用于默认不覆盖预检）。
func existingImageTags(client *Client, tags []string) []string {
	conflicts := make([]string, 0, len(tags))
	for _, tag := range tags {
		if strings.TrimSpace(tag) == "" {
			continue
		}
		if _, err := client.run("image", "inspect", "--format", "{{.Id}}", tag); err == nil {
			conflicts = append(conflicts, tag)
		}
	}
	return conflicts
}

// parseLoadedImageRefs 从 docker image load 输出解析已加载引用。
func parseLoadedImageRefs(output string) []string {
	refs := make([]string, 0, 4)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"Loaded image: ", "Loaded image ID: "} {
			if strings.HasPrefix(line, prefix) {
				if ref := strings.TrimSpace(strings.TrimPrefix(line, prefix)); ref != "" {
					refs = append(refs, ref)
				}
			}
		}
	}
	return refs
}

// backupFileMod 是轮转排序用的文件名与修改时间。
type backupFileMod struct {
	name string
	mod  time.Time
}

// listBackupFiles 列出 kind 目录下的普通文件（跳过目录/符号链接），按 mtime 倒序。
func listBackupFiles(kindDir string) ([]backupFileMod, error) {
	items, err := os.ReadDir(kindDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []backupFileMod{}, nil
		}
		return nil, err
	}
	files := make([]backupFileMod, 0, len(items))
	for _, item := range items {
		if item.IsDir() || item.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := item.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, backupFileMod{name: item.Name(), mod: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].name > files[j].name
		}
		return files[i].mod.After(files[j].mod)
	})
	return files, nil
}

// Rotate 把超出 Keep 的备份移入隔离区（不删除），并写回滚清单。
func (m *Maintenance) Rotate(_ context.Context, request RotateRequest) (RotateKindResult, error) {
	if m.dir == "" {
		return RotateKindResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"KORE_STATE_DIR 未设置，无法定位备份目录；请由内核启动插件（会注入状态目录）或设置该环境变量")
	}
	if request.Kind != BackupKindImage && request.Kind != BackupKindVolume {
		return RotateKindResult{}, opErrorf(pluginapi.E_INVALID, "未知轮转类型 %q：只允许 image / volume", request.Kind)
	}
	if request.Keep < MinRotateKeep || request.Keep > MaxRotateKeep {
		return RotateKindResult{}, opErrorf(pluginapi.E_INVALID, "keep 必须在 %d..%d 之间", MinRotateKeep, MaxRotateKeep)
	}
	result := RotateKindResult{Kind: request.Kind, Keep: request.Keep, Moved: []BackupMove{}}
	kindDir := filepath.Join(m.dir, request.Kind+"s")
	files, err := listBackupFiles(kindDir)
	if err != nil {
		return result, opErrorf(pluginapi.E_INTERNAL, "读取备份目录失败：%v", err)
	}
	if len(files) <= request.Keep {
		result.Kept = len(files)
		return result, nil
	}
	rotationID, err := newRotationID()
	if err != nil {
		return result, opErrorf(pluginapi.E_INTERNAL, "生成轮转批次 id 失败：%v", err)
	}
	result.RotationID = rotationID
	result.QuarantineDir = filepath.Join(m.dir, trashDirName, rotationID, request.Kind)
	if err := os.MkdirAll(result.QuarantineDir, 0o700); err != nil {
		return result, opErrorf(pluginapi.E_INTERNAL, "创建轮转隔离目录失败：%v", err)
	}
	for _, file := range files[request.Keep:] {
		from := filepath.Join(kindDir, file.name)
		to := filepath.Join(result.QuarantineDir, file.name)
		if err := os.Rename(from, to); err != nil {
			writeErr := m.writeRotationManifest(rotationID, result.Moved)
			if writeErr != nil {
				return result, opErrorf(pluginapi.E_INTERNAL,
					"轮转移动 %s 失败：%v；且写回滚清单失败：%v（批次 %s）", from, err, writeErr, rotationID)
			}
			return result, opErrorf(pluginapi.E_INTERNAL,
				"轮转移动 %s 失败：%v；已移动 %d 个，可用批次 %s 回滚", from, err, len(result.Moved), rotationID)
		}
		result.Moved = append(result.Moved, BackupMove{From: from, To: to})
	}
	result.Kept = request.Keep
	if err := m.writeRotationManifest(rotationID, result.Moved); err != nil {
		return result, opErrorf(pluginapi.E_INTERNAL, "写回滚清单失败：%v（批次 %s）", err, rotationID)
	}
	return result, nil
}

// newRotationID 生成 UTC 时间戳 + 随机后缀的批次 id。
func newRotationID() (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return time.Now().UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(buf), nil
}

// writeRotationManifest 把轮转清单写到 <dir>/.trash/<id>/manifest.json。
func (m *Maintenance) writeRotationManifest(rotationID string, moves []BackupMove) error {
	base := filepath.Join(m.dir, trashDirName, rotationID)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	manifest := rotationManifest{
		RotationID: rotationID,
		CreatedAt:  time.Now().Format(time.RFC3339),
		Moves:      moves,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(base, "manifest.json"), raw, 0o600)
}

// pathWithin 判断 target 是否位于 base 之内（不含 base 本身）。
func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// rotationIDPattern 是轮转批次 id 的编译后校验。
var rotationIDPattern = regexp.MustCompile(rotationIDRE)

// UndoRotate 把一次轮转的文件移回原位；目标已存在则跳过，不覆盖。
func (m *Maintenance) UndoRotate(_ context.Context, request UndoRequest) (UndoResult, error) {
	if m.dir == "" {
		return UndoResult{}, opErrorf(pluginapi.E_UNSUPPORTED,
			"KORE_STATE_DIR 未设置，无法定位备份目录；请由内核启动插件（会注入状态目录）或设置该环境变量")
	}
	rotationID := strings.TrimSpace(request.RotationID)
	if !rotationIDPattern.MatchString(rotationID) {
		return UndoResult{}, opErrorf(pluginapi.E_INVALID, "rotation_id 形状不合法：%s", request.RotationID)
	}
	base := filepath.Join(m.dir, trashDirName, rotationID)
	raw, err := os.ReadFile(filepath.Join(base, "manifest.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return UndoResult{}, opErrorf(pluginapi.E_NOTFOUND, "轮转批次不存在：%s", rotationID)
		}
		return UndoResult{}, opErrorf(pluginapi.E_INTERNAL, "读取轮转清单失败：%v", err)
	}
	var manifest rotationManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return UndoResult{}, opErrorf(pluginapi.E_INVALID, "轮转清单解析失败：%v", err)
	}
	result := UndoResult{RotationID: rotationID, Restored: []BackupMove{}, Skipped: []string{}}
	trashRoot := filepath.Join(m.dir, trashDirName)
	for _, move := range manifest.Moves {
		if !pathWithin(m.dir, move.From) || pathWithin(trashRoot, move.From) || !pathWithin(base, move.To) {
			result.Skipped = append(result.Skipped, move.From)
			continue
		}
		if _, lstatErr := os.Lstat(move.From); lstatErr == nil {
			result.Skipped = append(result.Skipped, move.From)
			continue
		}
		if _, lstatErr := os.Lstat(move.To); lstatErr != nil {
			result.Skipped = append(result.Skipped, move.From)
			continue
		}
		if mkErr := os.MkdirAll(filepath.Dir(move.From), 0o700); mkErr != nil {
			return result, opErrorf(pluginapi.E_INTERNAL, "创建目标目录失败：%v", mkErr)
		}
		if renameErr := os.Rename(move.To, move.From); renameErr != nil {
			return result, opErrorf(pluginapi.E_INTERNAL, "回滚移动 %s 失败：%v", move.To, renameErr)
		}
		result.Restored = append(result.Restored, move)
	}
	return result, nil
}

// 编译期断言：Maintenance 实现 MaintenanceDriver。
var _ MaintenanceDriver = (*Maintenance)(nil)
