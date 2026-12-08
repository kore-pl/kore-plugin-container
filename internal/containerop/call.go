package containerop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// Call 执行一个 container 方法：先校验方法名与参数，再调用执行面并结构化结果。
// opts 为运行期配置；exec 为 nil 时使用基于本机 docker CLI 的 Client。
func Call(method string, params json.RawMessage, opts Options, exec Executor) (json.RawMessage, *pluginapi.Error) {
	return NewRuntime(opts, exec).Call(method, params)
}

// Runtime 是 container 方法面的生命周期容器：持有执行面与运行期配置。
type Runtime struct {
	opts        Options
	exec        Executor
	engine      EngineDriver
	maintenance MaintenanceDriver
}

// NewRuntime 构造 Runtime；exec 为 nil 时使用真实 docker CLI 执行面。
func NewRuntime(opts Options, exec Executor) *Runtime {
	opts = opts.normalize()
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if exec == nil {
		exec = NewClient(opts.DockerBin, opts.Timeout)
	}
	if opts.Engine == nil {
		opts.Engine = NewEngine(opts.DockerBin, opts.Timeout, opts.Root)
	}
	if opts.Maintenance == nil {
		opts.Maintenance = NewMaintenance(opts.DockerBin, opts.Timeout, opts.BackupDir)
	}
	return &Runtime{opts: opts, exec: exec, engine: opts.Engine, maintenance: opts.Maintenance}
}

// Call 执行一个 container.<verb> 方法。
func (r *Runtime) Call(method string, params json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	if r.opts.GOOS != "linux" {
		return nil, unsupported("container 插件只在 Linux 提供真实实现（当前 " + r.opts.GOOS + "）")
	}
	verb, ok := businessVerb(method)
	if !ok {
		return nil, notFound("未知方法: " + method)
	}
	// exec / shell / attach 明确不做：即使调用方直接构造方法名，也在触达 docker 前拒绝。
	if isDeniedVerb(verb) {
		return nil, unsupported("container 插件不提供 " + verb +
			"：插件进程以低权身份运行，容器内命令执行等同绕过插件权限模型（ADR-0018）；容器编排不在 v1 范围（G-11）")
	}
	switch verb {
	case "list":
		return r.callList(params)
	case "exec":
		return r.callExec(params)
	case "inspect":
		return r.callInspect(params)
	case "logs":
		return r.callLogs(params)
	case "start", "stop", "restart":
		return r.callAction(verb, params)
	case "stats":
		return r.callStats(params)
	case "images":
		return r.callImages()
	case "pull":
		return r.callPull(params)
	case "rmi":
		return r.callRemoveImage(params)
	case "update":
		return r.callUpdate(params)
	case "health":
		return r.callHealth(params)
	case "engine":
		return r.callEngine()
	case "engine.install":
		return r.callEngineInstall(params)
	case "engine.upgrade":
		return r.callEngineUpgrade()
	case "engine.start", "engine.stop", "engine.restart":
		return r.callEngineAction(strings.TrimPrefix(verb, "engine."), params)
	case "diskUsage":
		return r.callDiskUsage()
	case "backups":
		return r.callBackups()
	case "backup":
		return r.callBackup(params)
	case "restore":
		return r.callRestore(params)
	case "backup.rotate":
		return r.callBackupRotate(params)
	case "backup.rotate.undo":
		return r.callBackupRotateUndo(params)
	default:
		return nil, notFound("未知方法: " + method)
	}
}

// methodPrefix 是方法名的插件域前缀：协议要求 `<plugin-id>.<action>`（PLUGIN-PROTOCOL §7.2）。
const methodPrefix = "container."

// businessVerb 把 container.<verb> 归一为动词名；域不是本插件 id 的一律拒绝。
func businessVerb(method string) (string, bool) {
	verb, ok := strings.CutPrefix(method, methodPrefix)
	if !ok {
		return "", false
	}
	switch verb {
	case "list", "inspect", "logs", "start", "stop", "restart", "stats",
		"images", "pull", "rmi", "update", "health",
		"engine", "engine.install", "engine.upgrade", "engine.start", "engine.stop", "engine.restart",
		"diskUsage", "backup", "backups", "restore", "backup.rotate", "backup.rotate.undo",
		"exec", "shell", "attach":
		return verb, true
	default:
		return "", false
	}
}

// callList 处理 container.list：all=true 时包含已停止容器。
func (r *Runtime) callList(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p listParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	containers, err := r.exec.List(p.All)
	if err != nil {
		return nil, classify(err)
	}
	// protected 是读操作可以直接给的前端提示：命中保护名单的行在前端锁标 + 禁用启停。
	for i := range containers {
		containers[i].Protected = CheckProtected(
			ContainerRef{ID: containers[i].ID, Name: containers[i].Name}, r.opts.Protected) != nil
	}
	if containers == nil {
		containers = []ContainerEntry{}
	}
	return encode(ListResult{Containers: containers, Count: len(containers), All: p.All})
}

// callInspect 处理 container.inspect：校验 id 形状后读取精简详情。
func (r *Runtime) callInspect(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p inspectParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	result, err := r.exec.Inspect(p.ID)
	if err != nil {
		return nil, classify(err)
	}
	if result == nil {
		return nil, notFound("容器不存在: " + p.ID)
	}
	return encode(*result)
}

// callLogs 处理 container.logs：tail 缺省 200，范围 1..2000。
func (r *Runtime) callLogs(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p logsParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	tail := DefaultLogTail
	if p.Tail != nil {
		tail = *p.Tail
	}
	if tail < 1 || tail > MaxLogTail {
		return nil, invalid(fmt.Sprintf("tail 必须在 1..%d 之间", MaxLogTail))
	}
	// since 原样作为 docker logs --since 的一个 argv 元素（固定 argv 不经 shell，无注入面），
	// 但仍限制形状，拒绝空白/控制字符等显然的误传。
	since := p.Since
	if sincePerr := ValidateSince(since); sincePerr != nil {
		return nil, sincePerr
	}
	result, err := r.exec.Logs(p.ID, tail, since)
	if err != nil {
		return nil, classify(err)
	}
	if result.ID == "" {
		result.ID = p.ID
	}
	if result.Lines == nil {
		result.Lines = []string{}
	}
	return encode(result)
}

// callAction 处理 start/stop/restart：stop/restart 必须 confirm=true，写操作前先过保护名单。
func (r *Runtime) callAction(verb string, raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p actionParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	if verb != "start" && !p.Confirm {
		return nil, invalid(verb + " 需要二次确认：请传 confirm=true 后重试")
	}
	timeout := -1
	if p.Timeout != nil {
		if *p.Timeout < 0 || *p.Timeout > MaxStopTimeout {
			return nil, invalid(fmt.Sprintf("timeout 必须在 0..%d 秒之间", MaxStopTimeout))
		}
		timeout = *p.Timeout
	}
	ref, err := r.exec.Resolve(p.ID)
	if err != nil {
		return nil, classify(err)
	}
	if perr := CheckProtected(ref, r.opts.Protected); perr != nil {
		return nil, perr
	}
	switch verb {
	case "start":
		err = r.exec.Start(ref.ID)
	case "stop":
		err = r.exec.Stop(ref.ID, timeout)
	case "restart":
		err = r.exec.Restart(ref.ID, timeout)
	}
	if err != nil {
		return nil, classify(err)
	}
	// 动作已成功：状态是尽力补充信息，取不到（如 --rm 容器已被删除）不把成功改判为失败。
	state := ""
	if inspect, inspectErr := r.exec.Inspect(ref.ID); inspectErr == nil && inspect != nil {
		state = inspect.State.Status
	}
	return encode(ActionResult{ID: ref.ID, Action: verb, OK: true, State: state})
}

// callStats 处理 container.stats：一次无流式采样。
func (r *Runtime) callStats(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p inspectParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	result, err := r.exec.Stats(p.ID)
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callImages 处理 container.images：只读列出本机镜像，不触达网络。
func (r *Runtime) callImages() (json.RawMessage, *pluginapi.Error) {
	images, err := r.exec.Images()
	if err != nil {
		return nil, classify(err)
	}
	if images == nil {
		images = []ImageEntry{}
	}
	return encode(ImagesResult{Images: images, Count: len(images)})
}

// callPull 处理 container.pull：必须 confirm=true（显式用户触发），ref 形状先校验再触达网络。
func (r *Runtime) callPull(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p pullParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateImageRef(p.Ref); perr != nil {
		return nil, perr
	}
	if !p.Confirm {
		return nil, invalid("pull 会联网拉取镜像，需要二次确认：请传 confirm=true 后重试")
	}
	result, err := r.exec.Pull(p.Ref)
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callRemoveImage 处理 container.rmi：必须 confirm=true，force 可选。
func (r *Runtime) callRemoveImage(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p rmiParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateImageRef(p.Ref); perr != nil {
		return nil, perr
	}
	if !p.Confirm {
		return nil, invalid("rmi 会删除镜像，需要二次确认：请传 confirm=true 后重试")
	}
	if err := r.exec.RemoveImage(p.Ref, p.Force); err != nil {
		return nil, classify(err)
	}
	return encode(ImageRemoveResult{Ref: p.Ref, OK: true, Force: p.Force})
}

// callUpdate 处理 container.update：改内存 / CPU 限额，必须 confirm=true；
// 写入前先解析容器真实身份并过保护名单，与 start/stop/restart 同口径。
func (r *Runtime) callUpdate(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p updateParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	if !p.Confirm {
		return nil, invalid("update 会修改容器资源限额，需要二次确认：请传 confirm=true 后重试")
	}
	if p.MemoryBytes == nil && p.CPUs == nil {
		return nil, invalid("update 至少需要 memory_bytes 或 cpus 之一")
	}
	if p.MemoryBytes != nil && (*p.MemoryBytes < MinUpdateMemoryBytes || *p.MemoryBytes > MaxUpdateMemoryBytes) {
		return nil, invalid(fmt.Sprintf("memory_bytes 必须在 %d..%d 字节之间（6 MiB..1 TiB）",
			MinUpdateMemoryBytes, MaxUpdateMemoryBytes))
	}
	if p.CPUs != nil && (*p.CPUs < MinUpdateCPUs || *p.CPUs > MaxUpdateCPUs) {
		return nil, invalid(fmt.Sprintf("cpus 必须在 %.2f..%.0f 之间", MinUpdateCPUs, MaxUpdateCPUs))
	}
	ref, err := r.exec.Resolve(p.ID)
	if err != nil {
		return nil, classify(err)
	}
	if perr := CheckProtected(ref, r.opts.Protected); perr != nil {
		return nil, perr
	}
	if err := r.exec.Update(ref.ID, ContainerUpdate{MemoryBytes: p.MemoryBytes, CPUs: p.CPUs}); err != nil {
		return nil, classify(err)
	}
	return encode(UpdateResult{ID: ref.ID, OK: true, MemoryBytes: p.MemoryBytes, CPUs: p.CPUs})
}

// callHealth 处理 container.health：投影 inspect 已有的 state/health 字段，不额外起子进程。
func (r *Runtime) callHealth(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p inspectParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	if perr := ValidateID(p.ID); perr != nil {
		return nil, perr
	}
	result, err := r.exec.Inspect(p.ID)
	if err != nil {
		return nil, classify(err)
	}
	if result == nil {
		return nil, notFound("容器不存在: " + p.ID)
	}
	return encode(HealthResult{
		ID:           result.ID,
		Status:       result.State.Status,
		Health:       result.Health,
		Running:      result.State.Running,
		RestartCount: result.State.RestartCount,
		StartedAt:    result.State.StartedAt,
	})
}

// callDiskUsage 处理 container.diskUsage：docker system df（D7 引擎级磁盘占用）。
func (r *Runtime) callDiskUsage() (json.RawMessage, *pluginapi.Error) {
	result, err := r.maintenance.DiskUsage(context.Background())
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callBackups 处理 container.backups：列出插件状态目录内的历史备份（D6）。
func (r *Runtime) callBackups() (json.RawMessage, *pluginapi.Error) {
	entries, err := r.maintenance.Backups(context.Background())
	if err != nil {
		return nil, classify(err)
	}
	return encode(entries)
}

// callBackup 处理 container.backup：镜像 docker image save / 卷 helper 容器打包（D6），必须 confirm。
func (r *Runtime) callBackup(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p backupParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	ref := strings.TrimSpace(p.Ref)
	switch kind {
	case BackupKindImage:
		if perr := ValidateImageRef(ref); perr != nil {
			return nil, perr
		}
	case BackupKindVolume:
		if perr := ValidateVolumeName(ref); perr != nil {
			return nil, perr
		}
	default:
		return nil, invalid("未知备份类型，请选择 image 或 volume 后重试: " + p.Kind)
	}
	helper := strings.TrimSpace(p.HelperImage)
	if helper != "" {
		if perr := ValidateImageRef(helper); perr != nil {
			return nil, invalid("helper_image 不合法，请检查镜像引用后重试: " + perr.Message)
		}
	}
	if !p.Confirm {
		return nil, invalid("备份会读取镜像/卷并写入插件状态目录，需要二次确认：请传 confirm=true 后重试")
	}
	result, err := r.maintenance.Backup(context.Background(), BackupRequest{Kind: kind, Ref: ref, HelperImage: helper})
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callRestore 处理 container.restore：从插件备份目录恢复镜像/卷，必须 confirm；
// overwrite=false 时目标已存在即拒绝覆盖。
func (r *Runtime) callRestore(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p restoreParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	ref := strings.TrimSpace(p.Ref)
	file := strings.TrimSpace(p.File)
	switch kind {
	case BackupKindImage:
		// 镜像恢复从备份清单读取标签，ref 不参与执行；给了也不强制校验。
	case BackupKindVolume:
		if perr := ValidateVolumeName(ref); perr != nil {
			return nil, perr
		}
	default:
		return nil, invalid("未知恢复类型，请选择 image 或 volume 后重试: " + p.Kind)
	}
	if file == "" {
		return nil, invalid("file 不能为空：请用 container.backups 返回的 file 路径")
	}
	helper := strings.TrimSpace(p.HelperImage)
	if helper != "" {
		if perr := ValidateImageRef(helper); perr != nil {
			return nil, invalid("helper_image 不合法，请检查镜像引用后重试: " + perr.Message)
		}
	}
	if !p.Confirm {
		return nil, invalid("恢复会覆盖镜像标签或卷内容，需要二次确认：请传 confirm=true 后重试")
	}
	result, err := r.maintenance.Restore(context.Background(), RestoreRequest{
		Kind: kind, Ref: ref, File: file, HelperImage: helper, Overwrite: p.Overwrite,
	})
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callBackupRotate 处理 container.backup.rotate：把超出 keep 的备份移入隔离区，必须 confirm。
func (r *Runtime) callBackupRotate(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p rotateParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	if kind != "" && kind != BackupKindImage && kind != BackupKindVolume {
		return nil, invalid("未知轮转类型，请选择 image 或 volume，留空表示两者都轮转后重试: " + p.Kind)
	}
	if p.Keep < MinRotateKeep || p.Keep > MaxRotateKeep {
		return nil, invalid(fmt.Sprintf("keep 必须在 %d..%d 之间", MinRotateKeep, MaxRotateKeep))
	}
	if !p.Confirm {
		return nil, invalid("轮转会移动旧备份（可回滚），需要二次确认：请传 confirm=true 后重试")
	}
	kinds := []string{BackupKindImage, BackupKindVolume}
	if kind != "" {
		kinds = []string{kind}
	}
	result := RotateResult{CheckedAt: time.Now().Format(time.RFC3339), Results: make([]RotateKindResult, 0, len(kinds))}
	for _, current := range kinds {
		item, err := r.maintenance.Rotate(context.Background(), RotateRequest{Kind: current, Keep: p.Keep})
		if err != nil {
			return nil, classify(err)
		}
		result.Results = append(result.Results, item)
	}
	return encode(result)
}

// callBackupRotateUndo 处理 container.backup.rotate.undo：把一次轮转移回原位，必须 confirm。
func (r *Runtime) callBackupRotateUndo(raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p undoRotateParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	rotationID := strings.TrimSpace(p.RotationID)
	if rotationID == "" {
		return nil, invalid("rotation_id 不能为空：请用 container.backup.rotate 返回的 rotation_id")
	}
	if !p.Confirm {
		return nil, invalid("回滚会把隔离区文件移回备份目录，需要二次确认：请传 confirm=true 后重试")
	}
	result, err := r.maintenance.UndoRotate(context.Background(), UndoRequest{RotationID: rotationID})
	if err != nil {
		return nil, classify(err)
	}
	return encode(result)
}

// callEngine 处理 container.engine：探测容器引擎版本、运行态与开机自启（D1 / D5）。
func (r *Runtime) callEngine() (json.RawMessage, *pluginapi.Error) {
	return encode(r.engine.Info(context.Background()))
}

// callEngineUpgrade 处理 container.engine.upgrade：只给出升级计划与可复制命令（D10），不代执行。
func (r *Runtime) callEngineUpgrade() (json.RawMessage, *pluginapi.Error) {
	return encode(r.engine.Upgrade(context.Background()))
}

// callEngineAction 处理 engine.start / engine.stop / engine.restart（D5）：
// 经内核提权通道执行 systemctl，动作后重新探测运行态；stop/restart 必须 confirm。
func (r *Runtime) callEngineAction(action string, raw json.RawMessage) (json.RawMessage, *pluginapi.Error) {
	var p engineActionParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	unit := strings.TrimSpace(p.Unit)
	if unit == "" {
		unit = DefaultDockerUnit
	}
	if !EngineUnitAllowed[unit] {
		return nil, invalid("不支持的引擎单元，请选择 docker / docker.service / containerd / containerd.service 后重试: " + unit)
	}
	if action != "start" && !p.Confirm {
		return nil, invalid(action + " 会中断所有运行中的容器，需要二次确认：请传 confirm=true 后重试")
	}
	if err := r.engine.Control(context.Background(), action, unit); err != nil {
		return nil, classify(err)
	}
	info := r.engine.Info(context.Background())
	return encode(EngineActionResult{
		Unit:          unit,
		Action:        action,
		OK:            true,
		Active:        info.Active,
		Enabled:       info.Enabled,
		EngineVersion: info.EngineVersion,
		Hint:          "引擎动作已提交；容器会按各自重启策略恢复。",
	})
}

// classify 把执行面错误映射为协议错误码：四类故障各有对应，其次 OpError，最后 E_INTERNAL。
func classify(err error) *pluginapi.Error {
	var faultErr *FaultError
	if errors.As(err, &faultErr) {
		switch faultErr.Kind {
		case FaultKill:
			return upstream("docker 进程被信号 9 终止: " + faultErr.Message)
		case FaultTimeout:
			return upstream("调用超时: " + faultErr.Message)
		case FaultDisk:
			return internalErr("磁盘满: " + faultErr.Message)
		case FaultCgroup:
			return unsupported("cgroup 限额触发: " + faultErr.Message)
		}
	}
	var opErr *OpError
	if errors.As(err, &opErr) {
		switch opErr.Code {
		case pluginapi.E_UNSUPPORTED:
			// docker CLI 缺失 / daemon 不可达：显式 docker_missing，供前端区分。
			return reasonError(opErr.Code, opErr.Message, ExecReasonDockerMissing)
		case pluginapi.E_NEED_ROOT:
			// ADR-0018 降级矩阵：docker.sock 无权访问 → E_NEED_ROOT。
			// reason 与 docker_missing 分开，前端据此展示「去授权」而不是「去装 docker」。
			return reasonError(opErr.Code, opErr.Message, ExecReasonNeedRoot)
		}
		return &pluginapi.Error{Code: opErr.Code, Message: opErr.Message}
	}
	return internalErr("执行面失败: " + err.Error())
}

func invalid(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_INVALID, Message: msg}
}

// reasonError 构造带显式 detail.reason 的协议错误（ADR-0026 前端契约：不靠 message 字符串判别）。
// reason 取值见 execReason* 常量；Detail 是显式 JSON 字段，不用 any/object（G-24）。
func reasonError(code, msg, reason string) *pluginapi.Error {
	return &pluginapi.Error{Code: code, Message: msg,
		Detail: json.RawMessage(`{"reason":"` + reason + `"}`)}
}

// exec 错误的可判别原因（detail.reason）。
const (
	ExecReasonDenylist        = "denylist"
	ExecReasonEscapeFlag      = "escape_flag"
	ExecReasonConfirmRequired = "confirm_required"
	ExecReasonDockerMissing   = "docker_missing"
	// ExecReasonNeedRoot 表示 docker.sock 无权访问（ADR-0018：需宿主 root 经提权通道授权）。
	ExecReasonNeedRoot = "need_root"
)

func notFound(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_NOTFOUND, Message: msg}
}

func unauthorized(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_UNAUTHORIZED, Message: msg}
}

func unsupported(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_UNSUPPORTED, Message: msg}
}

func upstream(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_UPSTREAM, Message: msg}
}

func internalErr(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_INTERNAL, Message: msg}
}

// decodeParams 校验 params 是 JSON 对象并反序列化到目标形状；空值/null 视为空对象。
func decodeParams(raw json.RawMessage, target any) *pluginapi.Error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	if trimmed[0] != '{' {
		return invalid("params 必须是 JSON 对象，请改为 JSON 对象后重试")
	}
	if err := json.Unmarshal(trimmed, target); err != nil {
		return invalid("params 解析失败，请检查 JSON 格式后重试: " + err.Error())
	}
	return nil
}

// encode 把结果编码为 json.RawMessage；序列化失败归 E_INTERNAL。
func encode(v any) (json.RawMessage, *pluginapi.Error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, internalErr("序列化结果失败: " + err.Error())
	}
	return data, nil
}
