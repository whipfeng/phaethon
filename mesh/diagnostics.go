// 节点诊断快照（2026-12-02 edge-a 事故排查口子，设计 docs/issues/edge-c-bulk-throughput-and-log-silence-20261202.md）：
// 把排查转发枢纽劣化所需的全部计数器/状态收敛到一个接口，事故复现时一处采样即得全貌。
// 原则：只读、无锁争用热路径、无副作用。
package mesh

import (
	"time"

	"phaethon/util"

)

// DiagnosticsSnapshot 节点转发健康快照。
type DiagnosticsSnapshot struct {
	NodeID string `json:"node_id"`

	// 转发快速路径计数（累计值，监控侧做差分得速率）。
	TransitFastPath  uint64 `json:"transit_fast_path"`
	TransitMTUBypass uint64 `json:"transit_mtu_bypass"` // >内层预算落入 netstack 慢速转发的次数（劣化指标）
	TransitIpipReframe uint64 `json:"transit_ipip_reframe"`
	UturnCount       uint64 `json:"uturn_count"`       // 转发视图不一致（路由表跨节点不一致的信号）

	// netstack IP 统计（fork 计数器直通）。
	IPMalformedFragmentsReceived uint64 `json:"ip_malformed_fragments_received"`
	IPMalformedPacketsReceived   uint64 `json:"ip_malformed_packets_received"`

	// conntrack 表规模（转发流条目数——表膨胀拖慢查表）。
	ConnTrackEntries int `json:"conntrack_entries"`

	// 日志健康（轮转阈值 1GB，接近即需处理——日志静默曾阻碍诊断）。
	LogFilePath string  `json:"log_file_path"`
	LogFileSize int64   `json:"log_file_size"`
	LogMaxSize  int64   `json:"log_max_size"`

	SampledAt string `json:"sampled_at"`
}

// DiagnosticsSnapshot 采集当前转发健康快照。
func (m *MeshManager) DiagnosticsSnapshot() *DiagnosticsSnapshot {
	snap := &DiagnosticsSnapshot{
		NodeID:           m.GetNodeID(),
		TransitFastPath:  m.transitFastPath.Load(),
		TransitMTUBypass: m.transitMTUBypass.Load(),
		TransitIpipReframe: m.transitIpipReframe.Load(),
		UturnCount:       m.uturnCount,
		SampledAt:        time.Now().Format(time.RFC3339Nano),
	}
	if ns := m.netstack; ns != nil {
		st := ns.Stack().Stats()
		snap.IPMalformedFragmentsReceived = st.IP.MalformedFragmentsReceived.Value()
		snap.IPMalformedPacketsReceived = st.IP.MalformedPacketsReceived.Value()
		snap.ConnTrackEntries = ns.Stack().IPTables().ConnTrackEntries()
	}
	snap.LogFilePath, snap.LogFileSize, snap.LogMaxSize = util.LogFileHealth()
	return snap
}

// uturnCount 字段锁说明：uint64 非原子字段，快照读取经由 uturnLogMu 同步的
// 调用方在写入侧已持锁；此处容忍轻微撕裂风险（uint64 对齐读取在 amd64 上原子）。
