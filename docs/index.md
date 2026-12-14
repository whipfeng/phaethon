# Docs - phaethon 文档中心

> 本目录是项目所有文档的唯一归口，遵循 MDD (Markdown-Driven Development) 体系。
> 文档管理规范详见 [specs/doc_management_spec.md](specs/doc_management_spec.md)。

## 目录结构

| 目录 | 用途 | 内容示例 |
|------|------|----------|
| `inputs/` | 原始需求与历史分析 | 用户需求、会议纪要、故障分析、历史设计草稿 |
| `specs/` | 规格定义 | API 规格、数据模型、行为规则、文档管理规范 |
| `plans/` | 架构设计 | 分层架构图、时序图、状态机、关键决策 ADR |
| `tasks/` | 任务归档 | 已完成分支/模块的开发任务记录 |
| `runbooks/` | 运维经验 | 部署踩坑、故障处理、性能调优 |
| `templates/` | 文档模板 | spec / plan / task 模板 |
| `glossary.md` | 术语表 | 项目术语与缩写 |

## 文档索引

### specs/ (规格定义)

| 文档 | 描述 | 版本 | 状态 |
|------|------|------|------|
| [doc_management_spec.md](specs/doc_management_spec.md) | 文档管理规范 | 1.0.0 | ACTIVE |
| [core_spec.md](specs/core_spec.md) | 核心数据模型、API 规格与业务规则 | v0.2.0 | DRAFT |
| [admin_spec.md](specs/admin_spec.md) | Admin 面板页面与完整 API 总览 | v0.1.0 | DRAFT |
| [admin_mobile_mesh_spec.md](specs/admin_mobile_mesh_spec.md) | Admin 移动端适配与 Mesh 页面交互规格 | v0.1.0 | DRAFT |
| [protocol_spec.md](specs/protocol_spec.md) | 入站/出站协议支持矩阵与实现约定 | v0.1.0 | DRAFT |
| [reverse_spec.md](specs/reverse_spec.md) | 反向连接、Registry 与统一帧协议规格 | v0.1.0 | DRAFT |
| [tun_spec.md](specs/tun_spec.md) | TUN 模式架构、路由与 DNS 规则 | v0.3.0 | DRAFT |
| [config_spec.md](specs/config_spec.md) | 配置格式、加载顺序、环境变量与 Mesh 诊断开关 | 1.2.0 | ACTIVE |

### plans/ (架构设计)

| 文档 | 描述 | 版本 | 状态 |
|------|------|------|------|
| [extract_design.md](plans/extract_design.md) | 项目提取与配置重构设计 | 1.0.0 | ACTIVE |
| [subscription_group_refactor.md](plans/subscription_group_refactor.md) | 订阅组概念重构：移除 static/dynamic，解耦 membership 与 active | v0.2.1 | DRAFT |
| [subscription_group_ui_design.md](plans/subscription_group_ui_design.md) | 订阅/代理组 UI 简化设计 | v0.1.2 | DRAFT |
| [tun_design.md](plans/tun_design.md) | TUN 模式实现：问题修复、路由决策与 Proxifier 方案对比 | v0.1.0 | DRAFT |
| [tun_watchdog_design.md](plans/tun_watchdog_design.md) | 统一跨平台 TUN 实现 + 引擎级看门狗 | v0.1.0 | DRAFT |
| [ssh_design.md](plans/ssh_design.md) | SSH 代理改进计划 | v0.1.0 | DRAFT |
| [reverse_control_channel_design.md](plans/reverse_control_channel_design.md) | 动态反向控制通道设计 | - | DRAFT |
| [reverse_udp_design.md](plans/reverse_udp_design.md) | 反向 UDP 通道设计 | - | DRAFT |
| [unified_frame_protocol_design.md](plans/unified_frame_protocol_design.md) | 统一反向连接帧协议设计 | - | DRAFT |
| [tun_stability_design.md](plans/tun_stability_design.md) | TUN 稳定性修复：竞态、goroutine 泄漏、Fake-IP 清理 | v0.1.0 | DRAFT |
| [tun_route_and_fakeip_fixes.md](plans/tun_route_and_fakeip_fixes.md) | TUN 路由清理顺序与 Fake-IP 注册/释放一致性修复 | v0.1.0 | DRAFT |
| [mesh-fakeip-local-dst-disambiguation.md](plans/mesh-fakeip-local-dst-disambiguation.md) | fake-IP 入站被误判为本地 mesh 服务：根因（IsMeshIP 归属化）与修复 | v0.1.0 | ACTIVE |
| [code-review-20261211-hardening.md](plans/code-review-20261211-hardening.md) | 2026-12-11 评审遗留 5 项修复：身份懒加载、策略校验、E2E 分片预算、回退分片、引用释放 | v0.1.0 | ACTIVE |
| [e2e-plaintext-bootstrap-design.md](plans/e2e-plaintext-bootstrap-design.md) | E2E 明文引导帧替代 IPIP：信封明文类型 + 非签名能力位 + 逐 peer 选择 | v0.1.0 | ACTIVE |
| [onboarding-default-subscription-design.md](plans/onboarding-default-subscription-design.md) | 入网包默认订阅：identity/subscription.json 多订阅、首启自动导入 | v0.1.0 | ACTIVE |
| [tun_watchdog_http_probe_design.md](plans/tun_watchdog_http_probe_design.md) | TUN watchdog HTTP 真实连通性探测改造 | v0.1.0 | ACTIVE |
| [mesh_multi_vip_design.md](plans/mesh_multi_vip_design.md) | Mesh 多 VIP 支持与源 IP 选择机制 | v0.4.1 | DRAFT |
| [mesh_network_improvements.md](plans/mesh_network_improvements.md) | Mesh 网络改进：src IP 重写、Auto P2P、地址空间扩大、Mode B 路由 | v0.3.0 | DRAFT |
| [admin_mobile_mesh_design.md](plans/admin_mobile_mesh_design.md) | Admin 移动端适配与 Mesh 页面交互重构设计 | v0.1.0 | DRAFT |
| [p2p_v6_and_mesh_package_distribution.md](plans/p2p_v6_and_mesh_package_distribution.md) | P2P 协议 v6 统一 hello/gossip 与 Mesh 包分发 | v2.1.2 | ACTIVE |
| [p2p_control_frame_congestion.md](plans/p2p_control_frame_congestion.md) | P2P 控制帧拥塞韧性与传输缓冲治理 | v0.3.0 | DRAFT |
| [p2p_mesh_data_frame_loss_design.md](plans/p2p_mesh_data_frame_loss_design.md) | P2P 会话写入串行化与生命周期修复 | v0.1.0 | ACTIVE |
| [mesh_forwarding_trace_design.md](plans/mesh_forwarding_trace_design.md) | Mesh 跨层转发关联诊断 | v0.1.1 | ACTIVE |
| [htunnel_transport_optimization.md](plans/htunnel_transport_optimization.md) | h_tunnel 传输优化：共享 Client + RTT 节奏合帧批量 | v0.1.0 | DRAFT |
| [htunnel_p2p_direct_mode.md](plans/htunnel_p2p_direct_mode.md) | h_tunnel P2P 直发模式：FrameTransport 多态 + MESH 通道 | v0.1.0 | DRAFT |
| [p2p_udp_transport_design.md](plans/p2p_udp_transport_design.md) | P2P 数据面 UDP 传输：复用现有代理 UDP 通道（SOCKS5 UDP ASSOCIATE 等）承载 P2P 帧 | v1.0.0 | DRAFT |
| [p2p_aware_routing.md](plans/p2p_aware_routing.md) | 规则感知 P2P 路由：规则匹配后优先 P2P 直连 + 连接缓存表 | v0.1.0 | DRAFT |
| [mesh-transit-fastpath.md](plans/mesh-transit-fastpath.md) | Mesh 中转快路径：transit 帧绕过 netstack 直接转发 | v0.1.0 | DRAFT |
| [embedded_database_design.md](plans/embedded_database_design.md) | 嵌入式数据库（bbolt）：统一数据存储、动态配置、持久化 | v0.1.0 | DRAFT |
| [htunnel_v1_netstack.md](plans/htunnel_v1_netstack.md) | h_tunnel v1 重构：基于 gVisor Netstack 的非对称架构 | v0.1.0 | DRAFT |
| [mesh_ipip_smart_routing.md](plans/mesh_ipip_smart_routing.md) | Mesh IPIP 封装与智能选路：统一路由结构 + 三阶段优化（数据平面 + 质量监控 + 智能选路） | v0.2.0 | DRAFT |
| [gvisor_route_selector_architecture.md](plans/gvisor_route_selector_architecture.md) | gVisor 路由架构最终方案：RouteSelector + Link NICs | v1.0.0 | ACTIVE |
| [mesh_reply_forward_drop_fix.md](plans/mesh_reply_forward_drop_fix.md) | Mesh 转发流 reply 方向丢包修复：FindRouteViaNIC fallback + SNAT 毒源实锤 | v0.1.0 | DRAFT |
| [gvisor_stack_integration_design.md](plans/gvisor_stack_integration_design.md) | gVisor 栈内集成方案：路由 / NAT / IPIP 下沉设计 | v0.1.0 | PARTIAL_OUTDATED |
| [gvisor_routing_evolution.md](plans/gvisor_routing_evolution.md) | gVisor 路由栈演进方向（历史调研） | - | OUTDATED |
| [multi_nic_architecture.md](plans/multi_nic_architecture.md) | 多 NIC 架构设计 v1 | v1.0.0 | OUTDATED |
| [multi_nic_architecture_v2.md](plans/multi_nic_architecture_v2.md) | Multi-NIC 架构设计 v2（手动 NAT 方案） | - | OUTDATED |
| [multi_nic_implementation_plan.md](plans/multi_nic_implementation_plan.md) | 多 NIC 架构实现计划（历史实现记录） | - | OUTDATED |
| [graceful_shutdown_and_tun_cleanup_design.md](plans/graceful_shutdown_and_tun_cleanup_design.md) | 优雅关闭挂死修复（DNS hijacker 未停）+ TUN 残留按真实地址清理 | v0.1.0 | DRAFT |
| [tun_cleanup_scoping_and_pfroute_design.md](plans/tun_cleanup_scoping_and_pfroute_design.md) | TUN 清理作用域收敛（不误伤共存 VPN）+ darwin 路由操作迁移 PF_ROUTE | v0.1.0 | DRAFT |
| [mesh-link-rebuild-stability.md](plans/mesh-link-rebuild-stability.md) | Mesh 链路误断与重建后遗症修复（LinkNIC 竞态、ping 误判死、NIC 删除后重选路、sackedOut、SetPipe、SSH keepalive） | - | 已完成 |
| [watchdog-residual-kill.md](plans/watchdog-residual-kill.md) | watchdog 职责边界与单实例清理（实例锁替代 /proc 清扫，worker Pdeathsig，退出码契约） | - | 已完成 |
| [security-hardening-batch1.md](plans/security-hardening-batch1.md) | 安全止血批次设计（包分发手动升级、调试接口默认关闭、监听地址、注册端口、会话安全） | v0.1.0 | 已实施（待部署验证） |
| [datapath-correctness-batch2.md](plans/datapath-correctness-batch2.md) | 数据面正确性批次（matcher 快照、P2P 清理串行化、按流路由、入站队列、包内存零拷贝） | v0.1.0 | 已完成（待部署验证） |
| [tun-lifecycle-batch3.md](plans/tun-lifecycle-batch3.md) | TUN 生命周期与清理批次（状态机、Windows 精确清理、Linux/macOS 清理加固） | v0.1.0 | 已完成（待实机验证） |
| [health-dial-batch4.md](plans/health-dial-batch4.md) | 健康检查与拨号批次（配置/运行态分离、订阅并发、SSH 池、版本协商） | v0.1.0 | DRAFT（仅版本协商骨架） |
| [mesh-control-isolation-inflight-cap.md](plans/mesh-control-isolation-inflight-cap.md) | 链路控制面隔离（专用数据 lane）+ 在途量上限（LaneAck 门控）+ HT v2 控制帧分离 | - | DRAFT |
| [mesh-integrated-ssh.md](plans/mesh-integrated-ssh.md) | Mesh 内建 SSH 服务（nodeid.phn:22 经 netstack 终止，不经 OS 监听端口） | - | 已实施 |
| [ssh-shell-configurable.md](plans/ssh-shell-configurable.md) | 内建 SSH 默认 Shell db 可配置（覆盖自动探测） | v0.1.0 | DRAFT |

### tasks/ (任务归档)

| 文档 | 描述 | 分支/模块 |
|------|------|----------|
| [extract-init.md](tasks/extract-init.md) | 提取与配置重构任务 | extract-init |
| [subscription-group-refactor.md](tasks/subscription-group-refactor.md) | 订阅组概念重构 | subscription-group-refactor |
| [subscription-ui-simplify.md](tasks/subscription-ui-simplify.md) | 订阅/代理组 UI 简化 | subscription-ui-simplify |
| [tun-tasks.md](tasks/tun-tasks.md) | TUN 问题修复与路由优化 | master |
| [tun-watchdog-tasks.md](tasks/tun-watchdog-tasks.md) | 跨平台 TUN + 引擎看门狗 | master |
| [ssh-tasks.md](tasks/ssh-tasks.md) | SSH 代理改进 | master |
| [tun-stability-tasks.md](tasks/tun-stability-tasks.md) | TUN 稳定性修复 | master |
| [tun-route-fakeip-fixes.md](tasks/tun-route-fakeip-fixes.md) | TUN 路由与 Fake-IP 修复 | master |
| [tun-watchdog-http-probe-tasks.md](tasks/tun-watchdog-http-probe-tasks.md) | TUN watchdog HTTP 连通性探测改造 | master |
| [graceful-shutdown-cleanup-tasks.md](tasks/graceful-shutdown-cleanup-tasks.md) | 优雅关闭挂死修复 + TUN 残留清理 | master |
| [tun-cleanup-scoping-pfroute-tasks.md](tasks/tun-cleanup-scoping-pfroute-tasks.md) | TUN 清理作用域收敛 + darwin PF_ROUTE 改造 | master |
| [gvisor_route_selector_tasks.md](tasks/gvisor_route_selector_tasks.md) | gVisor RouteSelector + Link NICs 实现任务 | gvisor-route-selector-impl |
| [p2p_mesh_data_frame_loss_tasks.md](tasks/p2p_mesh_data_frame_loss_tasks.md) | P2P 会话写入与生命周期修复任务 | master |
| [mesh-forwarding-trace-tasks.md](tasks/mesh-forwarding-trace-tasks.md) | Mesh 跨层转发关联诊断任务 | master |
| [mesh-reply-forward-drop-fix.md](tasks/mesh-reply-forward-drop-fix.md) | Mesh 转发流 reply 方向丢包修复任务 | master |
| [ssh-shell-configurable-tasks.md](tasks/ssh-shell-configurable-tasks.md) | 内建 SSH 默认 Shell db 可配置任务 | master |
| [security-hardening-batch1-tasks.md](tasks/security-hardening-batch1-tasks.md) | 安全止血批次（包分发手动升级、调试接口默认关闭、监听地址、注册端口、会话安全） | master |
| [datapath-correctness-batch2-tasks.md](tasks/datapath-correctness-batch2-tasks.md) | 数据面正确性批次（快照、清理串行化、按流路由、入站队列、包内存） | master |
| [tun-lifecycle-batch3-tasks.md](tasks/tun-lifecycle-batch3-tasks.md) | TUN 生命周期与清理批次（状态机、三平台清理与状态落盘） | master |
| [health-dial-batch4-tasks.md](tasks/health-dial-batch4-tasks.md) | 健康检查与拨号批次任务 | master |

### issues/ (问题跟踪)

| 文档 | 描述 | 状态 |
|------|------|------|
| [edge-a-trojan-sni-dpi-20261130.md](issues/edge-a-trojan-sni-dpi-20261130.md) | edge-a trojan 映射 Shadowrocket 连不上：链路 DPI 精确拦截 example.com，含 SNI→密码严格化与证书 SAN 修复 | 已定位 |
| [p2p-v8-mesh-regression.md](issues/p2p-v8-mesh-regression.md) | P2P v8 重写审查发现（10 项 + 路由环路分析，含阻断级 mesh 注册丢失） | 已修复（10/10） |
| [shadowrocket-gg-ssh-idle-freeze.md](issues/shadowrocket-gg-ssh-idle-freeze.md) | Shadowrocket → GG → mesh SSH 空闲 freeze：两端 relay 日志闭环，确认关闭发起方为 SR 客户端 | 已结案 |
| [full-code-audit-20261109.md](issues/full-code-audit-20261109.md) | 全仓功能设计与代码逻辑审计（6 组只读审阅，P0/P1/P2 清单 + 决策点 + 修复批次） | 待讨论 |
| [session-<session-id>-handoff-20261109.md](issues/session-<session-id>-handoff-20261109.md) | 会话上下文压缩死锁事故：成因、rewind 回滚范围、恢复过程与设计符合性审查 | 已恢复 |
| [mesh-topology-edge-loss-20261109.md](issues/mesh-topology-edge-loss-20261109.md) | Mesh 拓扑丢边（desk-c 缺 gg--vm）：观测数据、已排除项、bestClaims 单份选取假设、埋点与取证方法 | 待复现 |
| [ssh-worker-env-and-qg-memory-20261109.md](issues/ssh-worker-env-and-qg-memory-20261109.md) | 内建 SSH 继承 PHAETHON_WORKER 导致无看护 worker；QG 内存/swap 耗尽的定位与恢复 | 已修复 |
| [mesh-transfer-throughput-20261109.md](issues/mesh-transfer-throughput-20261109.md) | Mesh 大文件传输吞吐对比：历史 v4/v5 方法与结论 vs 今日实测（mesh 单流 ~50-200KB/s，直连/局域网 ~6MB/s） | 待专项复测 |
| [admin-mtls-ios-cert-20261214.md](issues/admin-mtls-ios-cert-20261214.md) | iOS 导入管理控制台 mTLS 客户端证书：p12 算法兼容性与 `CN=all` 的 roster 指纹授权 | 已结案 |

### inputs/ (原始需求与历史分析)

| 文档 | 描述 |
|------|------|
| [reverse-udp-topology-bug-analysis.md](inputs/reverse-udp-topology-bug-analysis.md) | 反向 UDP 拓扑 Bug 分析 |
| [reverse-udp-topology-correct.md](inputs/reverse-udp-topology-correct.md) | 反向 UDP 正确拓扑记录 |
| [proxy_server_tun_routing_issue.md](inputs/proxy_server_tun_routing_issue.md) | 代理 Server 流量被 TUN 路由规则错误匹配问题 |
| [admin_mobile_and_mesh_ux.md](inputs/admin_mobile_and_mesh_ux.md) | Admin 控制台移动端适配与 Mesh 页面交互改进 |
| [p2p_mesh_data_frame_loss.md](inputs/p2p_mesh_data_frame_loss.md) | P2P Mesh 数据帧间歇性丢失故障记录 |
| [20261009_mesh_forwarding_trace.md](inputs/20261009_mesh_forwarding_trace.md) | QG → JF Mesh 转发关联诊断需求 |
| [20261010_mesh_forwarding_trace_vm_result.md](inputs/20261010_mesh_forwarding_trace_vm_result.md) | VM 转发追踪验证记录 |

### runbooks/ (运维经验)

| 文档 | 描述 |
|------|------|
| [deployment-environments.md](runbooks/deployment-environments.md) | 部署环境运维手册：启动方式、进程架构、部署注意事项 |
| [20260918_gg_migration_issues.md](runbooks/20260918_gg_migration_issues.md) | GG 迁移踩坑：日志路径变更、BindingStore bug、SSH 连接限制 |
| [verification-checklist-20261109.md](runbooks/verification-checklist-20261109.md) | 批次 1–6 实机验证清单（命令 + 预期结果 + 已知遗留） |

### templates/ (文档模板)

| 文档 | 用途 |
|------|------|
| [spec_template.md](templates/spec_template.md) | Spec 模板 |
| [plan_template.md](templates/plan_template.md) | Plan 模板 |
| [task_template.md](templates/task_template.md) | Task 模板 |

### 术语表

| 文档 | 描述 |
|------|------|
| [glossary.md](glossary.md) | 项目术语表 |

## 核心原则

1. **单向流动**: `inputs → specs → plans → tasks → code`
2. **只增不改**: `inputs/` 保留原始面貌，不修改。
3. **版本控制**: spec/plan 变更需版本号递增 + Review。
4. **ADR 嵌入 plan**: 关键架构决策直接写在对应 design 文档中，不再单独维护 `decisions/` 目录。
5. **经验沉淀**: 运维问题解决了就归档到 `runbooks/`，避免重复踩坑。
6. **严格按设计方案执行**: 设计方案（spec/plan/设计文档）确定后，实现必须严格按方案执行。如果实现过程中发现方案有问题，必须停下来与方案作者讨论确认，不得擅自更改方案。
