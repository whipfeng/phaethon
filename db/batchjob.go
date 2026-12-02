// 批量包操作的协调器侧 Job 存储已退役（2026-12-02 架构归位：批量拉取/激活
// 由节点任务编排系统承载，权威状态在各节点任务表 + pin，协调器零持久化，
// 见 docs/plans/batch-package-operations.md §4）。仅保留一次性清空：
// 历史 BucketBatchJobs 记录从头到尾只是展示缓存，启动清空即修复全部
// 历史卡单（如 vm 自激活后永久卡在 activating 的记录）。
package db

// BucketBatchJobs 是退役的协调器侧展示缓存桶（保留常量供 db.go 建桶列表与
// 本文件的启动清空使用）。
var BucketBatchJobs = []byte("batch-jobs")

// PurgeBatchJobs empties the legacy batch-job display cache. Idempotent and
// safe to call at every startup.
func PurgeBatchJobs() error {
	var keys [][]byte
	err := ForEach(BucketBatchJobs, func(k, v []byte) error {
		keys = append(keys, append([]byte(nil), k...))
		return nil
	})
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := Delete(BucketBatchJobs, k); err != nil {
			return err
		}
	}
	return nil
}
