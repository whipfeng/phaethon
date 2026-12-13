// 节点任务编排的内置 handler（切片2）：pull / activate。
// 一切动作语义由 handler 幂等性承担：activate 重跑发现"已在目标版本"即成功，
// 重启打断走调度器通用重试路径（设计 docs/plans/node-task-orchestration-design.md）。
package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"phaethon/db"
	"phaethon/pkg/signing"
	"phaethon/pkg/upgrade"
	"phaethon/task"
)

// TaskDeps handler 依赖的窄接口集合——由 AdminServer 接线，测试注入假实现。
// 刻意不暴露 *AdminServer，保持 handler 可单测。
type TaskDeps struct {
	// PullFromPeer 从 source 节点拉取指定版本对应本机平台的包（验签后落
	// data/packages，Published=false），返回本地包 ID。
	PullFromPeer func(source, version string) (packageID string, err error)
	// LocalVersion 当前运行版本。
	LocalVersion func() string
	// FindLocalPackage 按版本查找本机包，返回 (meta, 包路径, 错误)。
	FindLocalPackage func(version string) (*db.PackageMeta, string, error)
	// MarkActivated 标记包为已激活（Published=true）并执行 retention——
	// 与 admin API 的 activate 共用同一实现，两条激活路径不再分叉。
	// 生产接线（taskDeps）必须提供；nil 仅出现在测试假依赖里，会被跳过。
	MarkActivated func(meta *db.PackageMeta) error
	// WriteUpgradeRequest 写升级请求（触发 watchdog 应用）。
	WriteUpgradeRequest func(version, packageID string) error
	// VerifyPackage 校验本地包签名（pkgPath → 错误）。
	VerifyPackage func(pkgPath string) error
}

// commitWaitTimeout 激活提交后的本地确认窗口：等自己 pin 到目标版本。
// 超窗返回错误走通用重试，重跑命中"已在目标版本"幂等成功。
var commitWaitTimeout = 20 * time.Second

// ---- pull handler ----

type TaskPullHandler struct{ deps TaskDeps }

func (h *TaskPullHandler) Type() string            { return "pull" }
func (h *TaskPullHandler) Exclusive() bool         { return false }
func (h *TaskPullHandler) DefaultMaxAttempts() int { return 3 }

type pullParams struct {
	Version string `json:"version"`
	Source  string `json:"source"`
}

func (h *TaskPullHandler) Validate(params json.RawMessage) error {
	var p pullParams
	if err := json.Unmarshal(params, &p); err != nil {
		return fmt.Errorf("params 需为 {version, source}: %w", err)
	}
	if p.Version == "" || p.Source == "" {
		return fmt.Errorf("version 与 source 必填")
	}
	return nil
}

func (h *TaskPullHandler) Execute(ctx context.Context, params json.RawMessage, handle task.ExecHandle) (json.RawMessage, error) {
	var p pullParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	// 协作取消点：开始拉取前。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle.Report("pulling " + p.Version + " from " + p.Source)
	packageID, err := h.deps.PullFromPeer(p.Source, p.Version)
	if err != nil {
		return nil, fmt.Errorf("pull from %s: %w", p.Source, err)
	}
	return json.Marshal(map[string]string{"package_id": packageID, "version": p.Version})
}

// ---- activate handler ----

type TaskActivateHandler struct{ deps TaskDeps }

func (h *TaskActivateHandler) Type() string            { return "activate" }
func (h *TaskActivateHandler) Exclusive() bool         { return true } // 会重启节点，独占调度
func (h *TaskActivateHandler) DefaultMaxAttempts() int { return 3 }

type activateParams struct {
	Version string `json:"version"`
}

func (h *TaskActivateHandler) Validate(params json.RawMessage) error {
	var p activateParams
	if err := json.Unmarshal(params, &p); err != nil {
		return fmt.Errorf("params 需为 {version}: %w", err)
	}
	if p.Version == "" {
		return fmt.Errorf("version 必填")
	}
	return nil
}

func (h *TaskActivateHandler) Execute(ctx context.Context, params json.RawMessage, handle task.ExecHandle) (json.RawMessage, error) {
	var p activateParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	// 幂等出口：已在目标版本（重跑/重复投递/重启打断后重跑均命中此处）。
	if h.deps.LocalVersion() == p.Version {
		handle.Report("already at " + p.Version)
		return json.Marshal(map[string]string{"version": p.Version, "idempotent": "true"})
	}

	meta, pkgPath, err := h.deps.FindLocalPackage(p.Version)
	if err != nil {
		return nil, fmt.Errorf("本地无 %s 的可激活包（先拉取）: %w", p.Version, err)
	}
	if err := ctx.Err(); err != nil { // 协作取消点：提交之前
		return nil, err
	}
	if err := h.deps.VerifyPackage(pkgPath); err != nil {
		return nil, fmt.Errorf("包验签失败: %w", err)
	}
	// Explicit activation is also the rollback path: the immutable signed
	// package and the operator action are the authorization, so a lower version
	// is allowed. Implicit pull/auto-upgrade remains monotonic elsewhere.

	// 激活元数据（Published + retention，与手动激活同款）：可失败、可重试，
	// 放在不可中断的提交点之前。
	if h.deps.MarkActivated != nil {
		if err := h.deps.MarkActivated(meta); err != nil {
			return nil, fmt.Errorf("激活包元数据: %w", err)
		}
	}

	// 不可中断点：先标记提交，再写升级请求——两步之间没有取消窗口。
	handle.MarkCommitted()
	handle.Report("writing upgrade request for " + p.Version)
	if err := h.deps.WriteUpgradeRequest(p.Version, meta.ID); err != nil {
		return nil, fmt.Errorf("写升级请求: %w", err)
	}

	// 本地确认窗口：等自己 pin 到目标版本（watchdog ~2s 内应用）。
	// 提交后的等待不受任务取消影响（commit 之后语义上只可能成功或失败）。
	deadline := time.Now().Add(commitWaitTimeout)
	for time.Now().Before(deadline) {
		if h.deps.LocalVersion() == p.Version {
			return json.Marshal(map[string]string{"version": p.Version})
		}
		time.Sleep(500 * time.Millisecond)
	}
	// 超窗：请求已写、watchdog 会应用；返回错误走通用重试，重跑命中幂等出口。
	return nil, fmt.Errorf("升级请求已提交，本地确认超窗（%s），等待重试确认", p.Version)
}

// RegisterTaskHandlers 由 AdminServer 接线并注册内置 handler（main 调用一次）。
func (s *AdminServer) RegisterTaskHandlers() error {
	deps := s.taskDeps()
	if err := task.Register(&TaskPullHandler{deps: deps}); err != nil {
		return err
	}
	return task.Register(&TaskActivateHandler{deps: deps})
}

func (s *AdminServer) taskDeps() TaskDeps {
	return TaskDeps{
		PullFromPeer: func(source, version string) (string, error) {
			platform, arch := "linux", "amd64"
			if s.GetPlatform != nil {
				platform = s.GetPlatform()
			}
			if s.GetArch != nil {
				arch = s.GetArch()
			}
			id, _, err := s.pullPackageFromPeer(source, version, platform, arch)
			return id, err
		},
		LocalVersion: func() string {
			if s.GetCurrentVersion != nil {
				return s.GetCurrentVersion()
			}
			return ""
		},
		FindLocalPackage: func(version string) (*db.PackageMeta, string, error) {
			for _, p := range s.listPackages() {
				if p.Version == version && s.platformMatch(p) {
					path, ok := pkgPathFor(p.ID)
					if !ok {
						continue
					}
					return p, path, nil
				}
			}
			return nil, "", fmt.Errorf("package not found: %s", version)
		},
		MarkActivated: func(meta *db.PackageMeta) error {
			return s.activatePackageMeta(meta)
		},
		WriteUpgradeRequest: func(version, packageID string) error {
			return upgrade.WriteRequest(upgrade.Request{Version: version, PackageID: packageID})
		},
		VerifyPackage: func(pkgPath string) error {
			_, err := signing.VerifyPkgMetaWithKeys(pkgPath, signing.PublicKeys)
			return err
		},
	}
}

// platformMatch 包平台与本机匹配（GetPlatform/GetArch 缺省时不过滤）。
func (s *AdminServer) platformMatch(p *db.PackageMeta) bool {
	if s.GetPlatform != nil && p.Platform != s.GetPlatform() {
		return false
	}
	if s.GetArch != nil && p.Arch != s.GetArch() {
		return false
	}
	return true
}
