// 节点任务存储：任务编排系统的持久化状态（设计 docs/plans/node-task-orchestration-design.md）。
// 任务表是节点上任务状态的唯一权威，跨重启续跑的基础；驱动端/控制台零状态。
package db

import (
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

// BucketNodeTasks 保存节点任务（任务编排系统的权威状态）。
var BucketNodeTasks = []byte("node-tasks")

// BucketNodeTaskIdem 幂等键索引：key=幂等键，value=任务 ID。
var BucketNodeTaskIdem = []byte("node-tasks-idem")

// NodeTask 一个节点任务。Params 由任务类型自描述，存储层不解释。
type NodeTask struct {
	ID             string          `json:"id"`
	IdempotencyKey string          `json:"idempotency_key"`
	Type           string          `json:"type"`
	Params         json.RawMessage `json:"params,omitempty"`
	State          string          `json:"state"`
	NotBefore      time.Time       `json:"not_before,omitempty"`
	DependsOn      []string        `json:"depends_on,omitempty"` // 本地 "taskID" 或跨节点 "nodeID/taskID"
	Group          string          `json:"group,omitempty"`      // 展示聚合标签（驱动端零状态的关键）
	Attempts       int             `json:"attempts"`
	MaxAttempts    int             `json:"max_attempts"`
	NextRetryAt    time.Time       `json:"next_retry_at,omitempty"`
	Committed      bool            `json:"committed"` // handler 已过不可中断点（激活已写升级请求）
	CancelFlag     bool            `json:"cancel_flag"`
	Progress       string          `json:"progress,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	LastError      string          `json:"last_error,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	StartedAt      time.Time       `json:"started_at,omitempty"`
	FinishedAt     time.Time       `json:"finished_at,omitempty"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// PutNodeTask 落库（UpdatedAt 自动刷新）。
func PutNodeTask(t *NodeTask) error {
	t.UpdatedAt = time.Now()
	return Put(BucketNodeTasks, []byte(t.ID), t)
}

// GetNodeTask 按 ID 读取。
func GetNodeTask(id string) (*NodeTask, error) {
	return getView[NodeTask](BucketNodeTasks, []byte(id))
}

// GetNodeTaskByIdem 按幂等键读取（索引缺失/悬空返回 nil, nil）。
// 索引值经 db.Put 的 JSON 序列化存储（带引号的 JSON 字符串），读取时需反序列化。
func GetNodeTaskByIdem(key string) (*NodeTask, error) {
	var id string
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketNodeTaskIdem)
		if b == nil {
			return nil
		}
		v := b.Get([]byte(key))
		if len(v) == 0 {
			return nil
		}
		if jerr := json.Unmarshal(v, &id); jerr != nil {
			id = string(v) // 兼容裸字节写入
		}
		return nil
	})
	if err != nil || id == "" {
		return nil, err
	}
	return GetNodeTask(id)
}

// PutNodeTaskIdem 写幂等键索引。
func PutNodeTaskIdem(key, taskID string) error {
	return Put(BucketNodeTaskIdem, []byte(key), taskID)
}

// DeleteNodeTask 删除任务及其幂等索引。
func DeleteNodeTask(id string) error {
	t, err := GetNodeTask(id)
	if err != nil {
		return err
	}
	if t != nil && t.IdempotencyKey != "" {
		if derr := Delete(BucketNodeTaskIdem, []byte(t.IdempotencyKey)); derr != nil {
			return derr
		}
	}
	return Delete(BucketNodeTasks, []byte(id))
}

// ListNodeTasks 返回全部任务（按创建时间倒序）。filter 非 nil 时只保留命中的任务。
func ListNodeTasks(filter func(*NodeTask) bool) ([]*NodeTask, error) {
	var result []*NodeTask
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketNodeTasks)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var t NodeTask
			if err := json.Unmarshal(v, &t); err != nil {
				return nil // 跳过损坏记录，不阻断列表
			}
			if filter != nil && !filter(&t) {
				return nil
			}
			result = append(result, &t)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(result); i++ {
		for j := i; j > 0 && result[j].CreatedAt.After(result[j-1].CreatedAt); j-- {
			result[j], result[j-1] = result[j-1], result[j]
		}
	}
	return result, nil
}

// CountNodeTasksByGroup 返回指定分组的任务数（控制台聚合用）。
func CountNodeTasksByGroup(group string) (int, error) {
	tasks, err := ListNodeTasks(func(t *NodeTask) bool { return t.Group == group })
	if err != nil {
		return 0, err
	}
	return len(tasks), nil
}
