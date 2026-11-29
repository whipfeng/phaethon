# Mesh Gossip 链路状态化（v11）——分区收敛根治

**状态**: IMPLEMENTED（2026-11-30）
**创建**: 2026-11-30
**问题来源**: 现场拓扑出现“中间节点与环路断开后，另一侧节点永久滞留在环路中”的计数到无穷（count-to-infinity）现象
**取代**: `mutual_validation_delay_handling.md`（邻居互证）、`mesh-full-topology-design.md` 中的距离矢量与 hop 传播部分
**协议版本**: `P2PProtocolVersion = 11`，`P2PProtocolVersionMin = 11`（不兼容 v10）

## 1. 现象与根因

### 1.1 现象

```text
        Ring A                      Ring B
   A1 ── A2 ── A3              B1 ── B2 ── B3
    \           /                \           /
     \         /                  \         /
      └── X ──┘                    └── X ──┘
           \__________________________/
                 X 是两环之间的桥
```

X 掉线或 X 与其中一个环的边断开后，另一侧的节点仍然反复出现在路由/拓扑里，`hop` 越加越大，永远不会消失。

### 1.2 根因：距离矢量 + 逐跳自增 + 无 origin 版本

旧协议里每个节点转发别人的声明时把 `Hop+1` 当成距离，且没有“这份声明是谁发的、发到第几版”的概念。于是：

```text
时间线（X 已经不可达）
A1 从 A2 听到 X(hop=3)  → 转发 X(hop=4)
A2 从 A1 听到 X(hop=4)  → 转发 X(hop=5)
A3 从 A2 听到 X(hop=5)  → 转发 X(hop=6)
...                                    永远互相刷新，永远不老化
```

环路中的节点彼此为对方续命，这就是经典的**计数到无穷**。只要还有一个环，坏消息永远传不出去。

邻居互证（要求两侧互相声明）只是把“生效时间”往后推，无法解决“两侧都还在、但外侧已经断开”的持久错误声明；它也不是主流路由协议的做法。

## 2. 根治方案：标准链路状态（Link-State）

### 2.1 核心规则

1. **每个节点只声明自己**：全网每个 origin 有且只有一份 LSA（Link-State Advertisement）。
   LSA 内容 = `Origin + Version + Subnet + Neighbors + Routes + Domains`。
2. **逐字泛洪**：收到别人的 LSA 原样转发，不改 hop、不改内容、不挑“最优副本”。
3. **版本只由 origin 递增**：只有 origin 自己会发布更大的 `Version`；中继永远只转发它听到的那一版。
4. **只有更新版本才刷新存活时间**：收到同版本或旧版本直接丢弃，**不刷新 `LastSeen`**。
5. **TTL 老化**：任何 LSA 超过 `LSATTL = 45s` 没有 origin 的新版本，就从 LSA 表中删除。
6. **版本地板（floor）**：删除时记录该 origin 的最后版本；此后版本 `<= floor` 的声明永久拒绝，防止环路把旧版本“复活”。
7. **origin 版本持久化**：本节点最后发布的版本写入 DB，重启或时钟回拨后仍严格递增，不会被对端的地板永久拒绝。
8. **split horizon**：不把某个 origin 的 LSA 发回给这个 origin 自己；也不接收/存储自己的回显。

### 2.2 数据流

```text
        origin O                       relay R                     receiver S
          │                              │                            │
  每 15s 发布 O(vN) ───────────────────▶ 存储 O(vN) ───原样转发────▶ 存储 O(vN)
          │                              │                            │
  停止发布（掉线/分区）                   │                            │
          ✕                              │ 仍然只有 O(vN)              │ 仍然只有 O(vN)
                                         │ 再收到 O(vN) → 丢弃         │ 再收到 O(vN) → 丢弃
                                         │ （不刷新 LastSeen）          │ （不刷新 LastSeen）
                                         ▼                            ▼
                                   45s 后删除 O(vN)              45s 后删除 O(vN)
                                   记录 floor=vN                 记录 floor=vN
```

关键点：**中继无法为 origin 续命**。旧版本再次出现时既不会刷新时间，也会被 floor 拒绝，所以任何环路都只能把同一个版本转来转去，转不出新的 LastSeen。

## 3. 收敛性验证

### 3.1 单个 origin 掉线

- origin 不再发布新版本；
- 全网任意节点最多 `LSATTL` 后删除其 LSA；
- 其 subnet、routes、domains、邻居边同时消失。

### 3.2 桥节点 X 掉线（两个环被拆开）

```text
Ring A（仍连通）        X ✕         Ring B（仍连通）
A1 ── A2 ── A3                     B1 ── B2 ── B3
```

- X 的 LSA 在两侧都停止刷新，`LSATTL` 后删除，X 及 X 声明的边全部消失；
- Ring A 内部节点继续互相发布，Ring A 仍然是合法连通域；
- Ring B 内部节点继续互相发布，Ring B 仍然是合法连通域；
- 两侧**不会**再互相携带对方的旧 LSA：没有新的 origin 版本，中继无法续命；
- 若 X 只是“与 Ring A 的边断开”而 X 仍在 Ring B 中，X 会继续在 Ring B 发布自己的 LSA（邻居列表里没有 Ring A），Ring A 侧收不到新版本，`LSATTL` 后清掉 X 及其边。这就是现场“割裂后另一侧一直不消失”的直接修复。

### 3.3 分区后重连

- 分区期间各节点已把对方 LSA 删除并记录 floor；
- 重连后 origin 重新发布的是**更大的持久化版本**（`> floor`），立即被接受；
- 不需要等待版本自然追平，也不存在“重连后仍被 floor 永久拒绝”的时钟回拨死角。

### 3.4 重启

- 版本持久化在 `mesh_lsa_version` bucket；
- 启动后 `max(墙钟毫秒, 上次持久化版本+1)`，跨重启严格单调；
- 对端 floor 一定小于该值。

## 4. 协议与实现

### 4.1 线上格式（v11）

`GossipClaimedSubnet`：

| 字段 | 含义 |
|------|------|
| `nodeId` | LSA origin，唯一权威 |
| `version` | origin 递增的版本 |
| `subnet` / `routes` / `domains` | origin 拥有的资源 |
| `neighbors[].links[]` | origin 的直接邻居及链路质量 |
| `hop` | 仅握手标记：`0` = 发送者自己的 LSA，`1` = 中继；**不再表示距离** |

`GossipInfo.Routes` / `DomainSuffixes` 仅保留给 hello 的旧读法；路由计算只读 LSA 表。

### 4.2 关键代码

- `mesh/topology.go`：`NodeLSA`、`lsaTable`、`lsaFloor`、`UpdateGossip`、`pruneStaleLSAs`
- `mesh/mesh.go`：`broadcastGossip`（逐字泛洪 + split horizon）、`buildOwnLSA`、`bumpOwnLSAVersion`（持久化）、`buildTopologyGraph`（只读 LSA）、`recomputeRoutes`（只读 LSA）、`gossipWorker`（15s 老化扫描）
- 单元测试：`mesh/topology_lsa_test.go`（中继不续命、floor 防复活、origin 重发刷新、自身回显忽略）

### 4.3 常量

```go
P2PProtocolVersion    = 11
P2PProtocolVersionMin = 11
LSATTL                = 45 * time.Second  // 广播周期 15s 的 3 倍
```

## 5. 为什么不再需要邻居互证

主流链路状态协议（OSPF、IS-IS、Babel）都不依赖邻居互证，而是依赖：

1. **origin 唯一权威 + 版本单调**；
2. **逐字泛洪**；
3. **带 TTL 的老化**（OSPF 的 LSA age、IS-IS 的 remaining lifetime、Babel 的 seqno 请求）。

互证只能证明“对方还活着并且也看到了我”，不能证明“我声明的这条边现在还在”；一旦两侧各自还有环，互证依然会被环内的旧声明满足。v11 用“版本 + TTL + floor”直接把错误声明变成可过期对象，才是根因层面的收敛。

## 6. 升级与兼容

- v11 与 v10 不兼容：版本协商失败会断开并按现有重试逻辑反复探测，不会误接入旧节点。
- 必须**所有节点升级到 v11** 才能恢复全网拓扑；混跑期间新旧节点之间只保留直连 P2P 数据面，不会交换拓扑。
- 升级后无需手工清理数据；旧 LSA 不存在于新表，`mesh_lsa_version` 首次使用时从墙钟播种。
