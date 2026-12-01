package task

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
)

// Handler 任务类型实现。一切动作语义由 handler 承担：
// 幂等性（重跑发现已完成即成功）、取消检查（ctx/标记）、确认逻辑都在 Execute 内。
// 调度器只有一套通用状态机，不感知具体类型。
type Handler interface {
	// Type 注册类型名（唯一）。
	Type() string
	// Validate 创建时校验参数，拒绝非法请求。
	Validate(params json.RawMessage) error
	// Execute 执行任务。ctx 被取消时应在可中断边界尽快返回（返回 ctx.Err()
	// 视为协作取消）。MarkCommitted 在 handler 的不可中断点调用——之后调度器
	// 拒绝取消该任务（T12）。
	Execute(ctx context.Context, params json.RawMessage, h ExecHandle) (json.RawMessage, error)
	// DefaultMaxAttempts 该类型的默认重试上限。
	DefaultMaxAttempts() int
	// Exclusive 报告执行期是否独占调度（activate 会重启节点，防其他任务被腰斩）。
	Exclusive() bool
}

// ExecHandle 执行期句柄：进度上报 + 不可中断点标记。
type ExecHandle interface {
	// Report 上报进度摘要（控制台展示；覆盖式更新）。
	Report(progress string)
	// MarkCommitted 标记任务已过不可中断点（激活场景 = upgrade-request 已落盘，
	// 进程即将重启）。此后 Cancel 拒绝（T12），任务只能走完或失败。
	MarkCommitted()
}

// registry 类型注册表（进程内单例）。
var (
	regMu    sync.RWMutex
	registry = map[string]Handler{}
)

// Register 注册任务类型。同名注册为编程错误（panic 语义交给调用方自查）。
func Register(h Handler) error {
	if h == nil || h.Type() == "" {
		return fmt.Errorf("task: handler 或类型名为空")
	}
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[h.Type()]; dup {
		return fmt.Errorf("task: 类型 %q 重复注册", h.Type())
	}
	registry[h.Type()] = h
	return nil
}

// MustRegister 注册失败直接 panic（启动期接线用）。
func MustRegister(h Handler) {
	if err := Register(h); err != nil {
		panic(err)
	}
}

// Lookup 按类型取 handler。
func Lookup(taskType string) (Handler, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	h, ok := registry[taskType]
	return h, ok
}

// ResetRegistryForTest 清空注册表（仅测试用）。
func ResetRegistryForTest() {
	regMu.Lock()
	registry = map[string]Handler{}
	regMu.Unlock()
}

// Types 返回已注册类型名（排序，展示用）。
func Types() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
