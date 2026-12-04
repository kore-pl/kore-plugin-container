package main

import (
	"context"

	"github.com/pengtang1024/kore-plugin-container/internal/containerop"
)

// fakeExecutor 是 main 包测试用的执行面：只回固定数据、记录调用顺序，不触达 docker。
type fakeExecutor struct {
	entries []containerop.ContainerEntry
	inspect *containerop.InspectResult
	logs    containerop.LogsResult
	stats   containerop.StatsResult
	images  []containerop.ImageEntry
	ref     containerop.ContainerRef
	err     error
	calls   []string
}

// newFakeExecutor 构造带一条 web 容器数据的执行面。
func newFakeExecutor() *fakeExecutor {
	const fullID = "0123456789ab0123456789ab0123456789ab0123456789ab0123456789ab"
	return &fakeExecutor{
		entries: []containerop.ContainerEntry{{
			ID: "0123456789ab", Name: "web", Image: "nginx:alpine", State: "running",
			Status: "Up 1 minute", Ports: "0.0.0.0:18081->80/tcp",
		}},
		inspect: &containerop.InspectResult{
			ID: fullID, Name: "web", Image: "nginx:alpine",
			State: containerop.InspectState{Status: "running", Running: true},
		},
		logs:  containerop.LogsResult{ID: "web", Lines: []string{"started"}},
		stats: containerop.StatsResult{ID: "web", Name: "web", PIDs: 1},
		ref:   containerop.ContainerRef{ID: fullID, Name: "web"},
	}
}

func (f *fakeExecutor) List(all bool) ([]containerop.ContainerEntry, error) {
	f.calls = append(f.calls, "list")
	if f.err != nil {
		return nil, f.err
	}
	return f.entries, nil
}

func (f *fakeExecutor) Inspect(id string) (*containerop.InspectResult, error) {
	f.calls = append(f.calls, "inspect")
	if f.err != nil {
		return nil, f.err
	}
	return f.inspect, nil
}

func (f *fakeExecutor) Logs(id string, tail int, since string) (containerop.LogsResult, error) {
	f.calls = append(f.calls, "logs")
	if f.err != nil {
		return containerop.LogsResult{}, f.err
	}
	return f.logs, nil
}

func (f *fakeExecutor) Start(id string) error {
	f.calls = append(f.calls, "start")
	return f.err
}

func (f *fakeExecutor) Stop(id string, timeout int) error {
	f.calls = append(f.calls, "stop")
	return f.err
}

func (f *fakeExecutor) Restart(id string, timeout int) error {
	f.calls = append(f.calls, "restart")
	return f.err
}

func (f *fakeExecutor) Stats(id string) (containerop.StatsResult, error) {
	f.calls = append(f.calls, "stats")
	if f.err != nil {
		return containerop.StatsResult{}, f.err
	}
	return f.stats, nil
}

func (f *fakeExecutor) Images() ([]containerop.ImageEntry, error) {
	f.calls = append(f.calls, "images")
	if f.err != nil {
		return nil, f.err
	}
	return f.images, nil
}

func (f *fakeExecutor) Pull(ref string) (containerop.PullResult, error) {
	f.calls = append(f.calls, "pull")
	if f.err != nil {
		return containerop.PullResult{}, f.err
	}
	return containerop.PullResult{Ref: ref, OK: true, Message: "Status: Downloaded newer image for " + ref}, nil
}

func (f *fakeExecutor) RemoveImage(ref string, force bool) error {
	f.calls = append(f.calls, "rmi")
	return f.err
}

func (f *fakeExecutor) Update(id string, update containerop.ContainerUpdate) error {
	f.calls = append(f.calls, "update")
	return f.err
}

func (f *fakeExecutor) Exec(req containerop.ExecRequest) (containerop.ExecResult, error) {
	return containerop.ExecResult{ExitCode: 0}, nil
}

func (f *fakeExecutor) Resolve(id string) (containerop.ContainerRef, error) {
	f.calls = append(f.calls, "resolve")
	if f.err != nil {
		return containerop.ContainerRef{}, f.err
	}
	if f.ref.ID == "" {
		return containerop.ContainerRef{ID: id, Name: id}, nil
	}
	return f.ref, nil
}

// testRuntime 构造注入假执行面的 Runtime（GOOS 固定 linux，避免测试依赖宿主平台）。
func testRuntime(exec containerop.Executor) *containerop.Runtime {
	return containerop.NewRuntime(containerop.Options{
		GOOS: "linux", Engine: newFakeEngine(), Maintenance: newFakeMaintenance(),
	}, exec)
}

// fakeMaintenance 是 D6/D7 执行面的假实现。
type fakeMaintenance struct {
	usage    containerop.DiskUsageResult
	entries  []containerop.BackupEntry
	backup   containerop.BackupResult
	restore  containerop.RestoreResult
	rotate   containerop.RotateKindResult
	undo     containerop.UndoResult
	err      error
	calls    []string
	last     containerop.BackupRequest
	lastRest containerop.RestoreRequest
	lastRot  containerop.RotateRequest
	lastUndo containerop.UndoRequest
}

func newFakeMaintenance() *fakeMaintenance {
	return &fakeMaintenance{
		usage: containerop.DiskUsageResult{
			CheckedAt: "2026-12-04T10:00:00+08:00",
			Entries:   []containerop.DiskUsageEntry{{Type: "Images", Total: 3, Active: 1, Size: "1.2GB"}},
		},
		entries: []containerop.BackupEntry{{Kind: "image", File: "/backups/nginx.tar", Bytes: 1024}},
		backup:  containerop.BackupResult{Kind: "image", Ref: "nginx:1.27", Path: "/backups/nginx.tar", Bytes: 1024},
		restore: containerop.RestoreResult{Kind: "image", File: "/backups/nginx.tar", OK: true},
		rotate:  containerop.RotateKindResult{Kind: "image", Keep: 2, Kept: 2, RotationID: "20261204T100000.000000000Z-deadbeef"},
		undo:    containerop.UndoResult{RotationID: "20261204T100000.000000000Z-deadbeef"},
	}
}

func (f *fakeMaintenance) DiskUsage(context.Context) (containerop.DiskUsageResult, error) {
	f.calls = append(f.calls, "diskUsage")
	return f.usage, f.err
}

func (f *fakeMaintenance) Backups(context.Context) ([]containerop.BackupEntry, error) {
	f.calls = append(f.calls, "backups")
	return f.entries, f.err
}

func (f *fakeMaintenance) Backup(_ context.Context, request containerop.BackupRequest) (containerop.BackupResult, error) {
	f.calls = append(f.calls, "backup")
	f.last = request
	return f.backup, f.err
}

func (f *fakeMaintenance) Restore(_ context.Context, request containerop.RestoreRequest) (containerop.RestoreResult, error) {
	f.calls = append(f.calls, "restore")
	f.lastRest = request
	return f.restore, f.err
}

func (f *fakeMaintenance) Rotate(_ context.Context, request containerop.RotateRequest) (containerop.RotateKindResult, error) {
	f.calls = append(f.calls, "rotate:"+request.Kind)
	f.lastRot = request
	result := f.rotate
	result.Kind = request.Kind
	return result, f.err
}

func (f *fakeMaintenance) UndoRotate(_ context.Context, request containerop.UndoRequest) (containerop.UndoResult, error) {
	f.calls = append(f.calls, "undo")
	f.lastUndo = request
	return f.undo, f.err
}

// fakeEngine 是引擎生命周期执行面的假实现：只回固定数据、记录控制调用。
type fakeEngine struct {
	info    containerop.EngineInfo
	upgrade containerop.EngineUpgrade
	err     error
	calls   []string
}

// newFakeEngine 构造「引擎可用且单元 active」的假实现。
func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		info: containerop.EngineInfo{
			Available: true, CLIVersion: "27.1.1", EngineVersion: "27.1.1",
			Unit: "docker", Active: true, Enabled: true,
		},
		upgrade: containerop.EngineUpgrade{
			Manager: "apt", Package: "docker-ce", Installed: "27.1.1", Candidate: "27.2.0",
			Upgradable: true, Commands: []string{"sudo apt-get update"},
		},
	}
}

func (f *fakeEngine) Info(context.Context) containerop.EngineInfo {
	f.calls = append(f.calls, "info")
	return f.info
}

func (f *fakeEngine) Upgrade(context.Context) containerop.EngineUpgrade {
	f.calls = append(f.calls, "upgrade")
	return f.upgrade
}

func (f *fakeEngine) Control(_ context.Context, action, unit string) error {
	f.calls = append(f.calls, action+":"+unit)
	if f.err != nil {
		return f.err
	}
	return nil
}
