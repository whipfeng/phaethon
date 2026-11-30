// 批量包操作 Job 存储：批量拉取/激活的持久化状态（异步、可恢复、可审计）。
package db

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// newBatchJobID 生成带时间前缀的 Job ID（时间序便于排序，随机段防碰撞）。
func NewBatchJobID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("batch-%s-%d", time.Now().UTC().Format("20060102-150405"), time.Now().UnixNano()%1e6)
	}
	return "batch-" + time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// BucketBatchJobs 保存批量拉取/激活 Job 的状态。
var BucketBatchJobs = []byte("batch-jobs")

// 批量 Job 类型。
const (
	BatchTypePull     = "pull"
	BatchTypeActivate = "activate"
)

// 批量 Job 阶段。
const (
	BatchPhasePreparing = "preparing" // P1 预检进行中
	BatchPhaseBlocked   = "blocked"   // P1 有 no 票，待操作员裁决（commit/abort）
	BatchPhaseCommitted = "committed" // P2 进行中
	BatchPhaseDone      = "done"      // 全部目标成功
	BatchPhasePartial   = "partial"   // 部分失败（可 retry 子集）
	BatchPhaseAborted   = "aborted"   // 操作员中止
)

// 目标节点子状态。
const (
	BatchTargetPending    = "pending"
	BatchTargetPrepareOK  = "prepare-ok"
	BatchTargetPrepareNo  = "prepare-no"
	BatchTargetPulling    = "pulling"
	BatchTargetPulled     = "pulled"
	BatchTargetActivating = "activating"
	BatchTargetDone       = "done"
	BatchTargetFailed     = "failed"
)

// BatchTarget 单个目标节点的状态。
type BatchTarget struct {
	Node      string    `json:"node"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	LocalID   string    `json:"local_id,omitempty"` // 该节点本地包 ID（节点各自随机，不可跨节点引用）
	UpdatedAt time.Time `json:"updated_at"`
}

// BatchJob 一次批量拉取/激活的完整状态。
type BatchJob struct {
	ID        string        `json:"id"`
	Type      string        `json:"type"`                 // pull | activate
	PackageID string        `json:"package_id,omitempty"` // 协调器本地参考（可空）
	Version   string        `json:"version"`              // 包版本（跨节点一致的寻址键）
	Platform  string        `json:"platform,omitempty"`
	Arch      string        `json:"arch,omitempty"`
	Source    string        `json:"source,omitempty"` // 拉取源节点
	Waves     [][]string    `json:"waves,omitempty"`  // 激活波次（每波一批目标）
	WaveIndex int           `json:"wave_index"`       // 当前进行到的波（断点续跑）
	Phase     string        `json:"phase"`
	Targets   []BatchTarget `json:"targets"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// Target 返回指定节点的子状态指针；不存在返回 nil。
func (j *BatchJob) Target(node string) *BatchTarget {
	for i := range j.Targets {
		if j.Targets[i].Node == node {
			return &j.Targets[i]
		}
	}
	return nil
}

// SetTarget 更新目标子状态并刷新 Job 更新时间。
func (j *BatchJob) SetTarget(node, state, reason string) {
	if t := j.Target(node); t != nil {
		t.State = state
		t.Reason = reason
		t.UpdatedAt = time.Now()
	}
	j.UpdatedAt = time.Now()
}

func PutBatchJob(j *BatchJob) error {
	j.UpdatedAt = time.Now()
	return Put(BucketBatchJobs, []byte(j.ID), j)
}

func GetBatchJob(id string) (*BatchJob, error) {
	return getView[BatchJob](BucketBatchJobs, []byte(id))
}

func DeleteBatchJob(id string) error {
	return Delete(BucketBatchJobs, []byte(id))
}

// ListBatchJobs 返回全部 Job（按创建时间倒序）。
func ListBatchJobs() ([]*BatchJob, error) {
	var result []*BatchJob
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketBatchJobs)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var j BatchJob
			if err := json.Unmarshal(v, &j); err != nil {
				return nil // 跳过损坏记录，不阻断列表
			}
			result = append(result, &j)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(result); i++ {
		for k := i; k > 0 && result[k].CreatedAt.After(result[k-1].CreatedAt); k-- {
			result[k], result[k-1] = result[k-1], result[k]
		}
	}
	return result, nil
}
