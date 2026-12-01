// Package task 实现节点任务编排系统（设计 docs/plans/node-task-orchestration-design.md）：
// 任务表是节点上的唯一权威状态，调度器定时推进状态机，类型注册表可扩展任意动作。
// 拉取/激活只是内置两个 handler；驱动端/控制台零状态，仅投递与展示。
package task

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"phaethon/db"
)

// 任务状态（设计 §3.2 状态机）。
const (
	StateScheduled = "scheduled" // 等待：到时+依赖满足+无退避限制
	StateRunning   = "running"   // handler 执行中
	StateSucceeded = "succeeded" // 终态
	StateFailed    = "failed"    // 终态：达到重试上限
	StateCancelled = "cancelled" // 终态：取消
	StateSkipped   = "skipped"   // 终态：依赖失败级联
)

// Terminal 报告状态是否为终态。
func Terminal(state string) bool {
	switch state {
	case StateSucceeded, StateFailed, StateCancelled, StateSkipped:
		return true
	}
	return false
}

// NewTaskID 生成任务 ID（时间前缀 + 随机段，时间序便于排序）。
func NewTaskID() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("task-%d-%06d", time.Now().UnixNano(), time.Now().UnixNano()%1e6)
	}
	return "task-" + time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// CreateRequest 创建任务请求（POST /api/tasks 载荷）。
type CreateRequest struct {
	Type           string          `json:"type"`
	Params         json.RawMessage `json:"params,omitempty"`
	NotBefore      time.Time       `json:"not_before,omitempty"`
	DependsOn      []string        `json:"depends_on,omitempty"`
	Group          string          `json:"group,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	MaxAttempts    int             `json:"max_attempts,omitempty"`
}

// DependencyRef 拆解依赖引用："taskID"（本节点）或 "nodeID/taskID"（跨节点）。
type DependencyRef struct {
	Node   string // 空 = 本节点
	TaskID string
}

// ParseDependencyRef 解析并校验依赖引用格式。
func ParseDependencyRef(ref string) (DependencyRef, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return DependencyRef{}, fmt.Errorf("依赖引用为空")
	}
	if node, task, found := strings.Cut(ref, "/"); found {
		if strings.TrimSpace(node) == "" || strings.TrimSpace(task) == "" {
			return DependencyRef{}, fmt.Errorf("跨节点依赖引用格式非法: %q", ref)
		}
		return DependencyRef{Node: strings.TrimSpace(node), TaskID: strings.TrimSpace(task)}, nil
	}
	return DependencyRef{TaskID: ref}, nil
}

// NewTask 由创建请求构造任务（T1：ID/幂等键/默认值填充；校验由 Scheduler 做）。
func NewTask(req CreateRequest, idempotencyKey string) *db.NodeTask {
	now := time.Now()
	maxAttempts := req.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	return &db.NodeTask{
		ID:             NewTaskID(),
		IdempotencyKey: idempotencyKey,
		Type:           req.Type,
		Params:         req.Params,
		State:          StateScheduled,
		NotBefore:      req.NotBefore,
		DependsOn:      req.DependsOn,
		Group:          req.Group,
		MaxAttempts:    maxAttempts,
		CreatedAt:      now,
	}
}
