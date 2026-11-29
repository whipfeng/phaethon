# Mesh Gossip 协议优化与全网拓扑设计方案

> **历史文档**：其中基于 hop 距离与邻居互证的传播模型已被 v11 链路状态取代，现行方案见 `mesh-link-state-convergence.md`。

## 背景

### 原始需求
当前 Mesh 拓扑图只显示本地节点的直接邻居（一跳范围）。用户希望看到全网视图，了解完整的网络拓扑结构。

### 发现的问题
在实现全网拓扑功能时，发现了现有 gossip 协议的严重问题：

1. **过时路由游荡问题**：当节点停止通告某个路由/subnet后，其他节点存储的旧信息不会被清除，继续在网络中传播，每次 hop+1，导致 hop count 累积到 400+
2. **字段冗余问题**：GossipInfo 中存在多个冗余字段，增加了协议复杂性和报文大小

## 目标

- 解决过时路由游荡问题
- 消除协议冗余，简化设计
- 每个节点能够展示完整的 Mesh 网络拓扑
- 显示所有节点及其连接关系
- 支持故障排查（查看路由路径）
- 复用现有 gossip 机制，不引入新的消息类型

## 问题分析

### 过时路由游荡问题

**场景**：节点A原来有subnet X，后来改成Y

1. A通告X给B（hop=0）
2. B存储并传播给C（hop=1）
3. C存储并传播给B（hop=2，但split horizon阻止回传给B）
4. A改成Y，停止通告X
5. B更新A.PeerInfo，不再包含X
6. **但是** B的bestClaims还会从C.PeerInfo中包含X（hop=2）
7. B继续传播X给其他节点，hop count不断累积

**根本原因**：当前协议没有路由老化机制，一旦学到某个路由就会一直保留并传播。

### 字段冗余分析

| 字段 | 冗余？ | 原因 |
|------|--------|------|
| NodeID | ✅ 冗余 | 发送方身份已通过PeerSender识别 |
| Subnet | ✅ 冗余 | 可从ClaimedSubnets中hop=0的条目推导 |
| Routes.Hop | ✅ 冗余 | 路由所有者的距离已在ClaimedSubnets中维护 |
| DomainSuffixes.Hop | ✅ 冗余 | 域名后缀所有者的距离已在ClaimedSubnets中维护 |
| DomainSuffixes.Subnet | ✅ 冗余 | 域名后缀所有者的subnet已在ClaimedSubnets中维护 |
| TopologyEdges | ✅ 冗余 | 可通过在ClaimedSubnets中添加Neighbors字段表达 |

## 设计方案

### 核心思路

1. **简化GossipInfo**：移除冗余字段
2. **引用式设计**：Routes和DomainSuffixes引用nodeID，hop count从ClaimedSubnets推导
3. **合并拓扑信息**：在ClaimedSubnets中添加Neighbors字段，替代TopologyEdges

### 新的数据结构

```go
// GossipInfo 简化后的结构
type GossipInfo struct {
    // 移除 NodeID 字段（通过PeerSender识别）
    // 移除 Subnet 字段（从ClaimedSubnets推导）
    
    DomainSuffixes []GossipDomainSuffix    `json:"domainSuffixes,omitempty"`
    Routes         []GossipRoute           `json:"routes,omitempty"`
    ClaimedSubnets []GossipClaimedSubnet   `json:"claimedSubnets,omitempty"`
    // 移除 TopologyEdges 字段（通过ClaimedSubnets.Neighbors表达）
}

// GossipRoute 简化：只引用所有者，不维护hop count
type GossipRoute struct {
    Prefix string `json:"prefix"`
    NodeID string `json:"nodeId"`  // 路由所有者
}

// GossipDomainSuffix 简化：只引用所有者，不维护hop count和subnet
type GossipDomainSuffix struct {
    Suffix string `json:"suffix"`
    NodeID string `json:"nodeId"`  // 域名后缀所有者
}

// GossipClaimedSubnet 增强：添加Neighbors字段表达拓扑
type GossipClaimedSubnet struct {
    Subnet    string   `json:"subnet"`
    NodeID    string   `json:"nodeId"`
    Hop       int      `json:"hop"`
    Neighbors []string `json:"neighbors,omitempty"`  // 该节点直连的节点列表
}
```

### 报文示例

```json
{
  "claimedSubnets": [
    {
      "subnet": "<IP_OTHER_042>/16",
      "nodeId": "gg",
      "hop": 0,
      "neighbors": ["ms9", "ms10"]
    },
    {
      "subnet": "<IP_OTHER_062>/16",
      "nodeId": "ms9",
      "hop": 1,
      "neighbors": ["gg", "x"]
    },
    {
      "subnet": "<IP_OTHER_063>/16",
      "nodeId": "ms10",
      "hop": 1,
      "neighbors": ["gg"]
    }
  ],
  "routes": [
    {"prefix": "<IP_QG_LAN_NET>/24", "nodeId": "gg"},
    {"prefix": "<IP_OTHER_064>/16", "nodeId": "ms9"}
  ],
  "domainSuffixes": [
    {"suffix": ".internal", "nodeId": "gg"},
    {"suffix": ".ms9.internal", "nodeId": "ms9"}
  ]
}
```

### 处理逻辑

#### 发送方（broadcastGossip）

1. **构建ClaimedSubnets**：
   - 自己的条目：`{subnet: m.subnetStr, nodeID: m.nodeID, hop: 0, neighbors: [所有直连peer的nodeID]}`
   - 从peer学到的条目：保留原hop count和neighbors，hop+1

2. **构建Routes**：
   - 自己的路由：`{prefix: r, nodeID: m.nodeID}`
   - 从peer学到的路由：`{prefix: r.Prefix, nodeID: r.NodeID}`（保留原nodeID）

3. **构建DomainSuffixes**：
   - 自己的后缀：`{suffix: s, nodeID: m.nodeID}`
   - 从peer学到的后缀：`{suffix: entry.Suffix, nodeID: entry.NodeID}`（保留原nodeID）

4. **Split horizon过滤**：
   - 对每个peer，过滤掉nextHop==该peer的条目
   - 使用nodeID比较而非指针比较，更可靠

#### 接收方（UpdateGossip）

**注意**：接收方**不做**互相声明验证。验证只在发送方（broadcastGossip）进行，原因：
1. **避免重复验证**：发送方已经验证过，接收方再验证是冗余的
2. **提高效率**：减少不必要的计算
3. **简化逻辑**：接收方只需存储，不需要复杂验证

接收方的处理逻辑：

1. **解析ClaimedSubnets**：
   - 建立nodeID到hop count的映射
   - 建立nodeID到neighbors的映射
   - 建立nodeID到subnet的映射

2. **解析Routes**：
   - 查找route.NodeID的hop count
   - 路由的实际hop = route.NodeID的hop count

3. **解析DomainSuffixes**：
   - 查找suffix.NodeID的hop count和subnet
   - 后缀的实际hop = suffix.NodeID的hop count
   - 后缀的subnet = suffix.NodeID的subnet

4. **构建全网拓扑**：
   - 从所有ClaimedSubnets的Neighbors字段推导边
   - 例如：A.neighbors=[B,C] → 边(A,B), (A,C)

### 解决过时路由游荡问题

#### 问题场景

当节点下线后，它的 ClaimedSubnet 可能继续在网络中游荡：

**拓扑：A-B-C 成环，D 连 A，D 下线**

1. D 在线时：D 通告 `{nodeID: "D", neighbors: ["A"]}`，A/B/C 都存储
2. D 下线：A 检测到断开，删除 D 的 peer 条目，停止通告 D 的 claim
3. **但 B 和 C 还存着 D 的 claim**（从 A 学来的）
4. B 和 C 互相转发 D 的 claim，形成环路游荡

#### 解决方案：互相声明验证

**规则**：如果节点 X 声明邻居包含 [Y, Z, ...]，那么 Y、Z 等**所有**邻居都必须也声明 X。否则 X 的 claim 无效，丢弃。

**验证逻辑**：当你收到一个 claim 时，检查 claim 的 origin 声明的**每一个** neighbor 是否也声明了 origin。如果有任何一个 neighbor 不再声明 origin（或 neighbor 本身不存在），则该 claim 无效。

```go
// 验证 claim 的有效性：必须所有邻居都通过验证
for _, cs := range claimedSubnets {
    originID := cs.NodeID
    originNeighbors := cs.Neighbors  // origin 声明的邻居列表
    
    // 检查：origin 的每个邻居是否也声明了 origin
    validated := true
    for _, neighborID := range originNeighbors {
        neighborClaim, ok := findClaim(neighborID)
        if !ok {
            // neighbor 不存在（下线了）→ 验证失败
            validated = false
            break
        }
        if !contains(neighborClaim.neighbors, originID) {
            // neighbor 存在但没有声明 origin → 验证失败
            validated = false
            break
        }
    }
    if !validated {
        continue  // 丢弃无效 claim
    }
}
```

**关键点**：
- **全部检查**：必须 origin 的**所有**邻居都声明 origin，claim 才有效
- **等价逻辑**：neighbor 不存在（下线）和 neighbor 存在但不声明 origin，在验证逻辑看来是等价的——都导致验证失败
- **严格验证**：只要有一个邻居不满足，整个 claim 就无效。这确保 neighbors 列表的准确性

**场景追踪**：

D 在线时：
- D 通告：`{nodeID: "D", neighbors: ["A"]}`
- A 通告：`{nodeID: "A", neighbors: ["B", "D"]}`（包含 D）
- B 收到 D 的 claim：检查 D.Neighbors=["A"]，A 在通告 D 的 claim → ✓ 有效
- C 收到 D 的 claim：同样检查，A 在通告 → ✓ 有效

D 下线后：
- A 检测到断开，A 的 Neighbors 变成 `["B"]`（不再包含 D）
- A 停止通告 D 的 claim
- B 收到 D 的 claim（从 C 转发）：检查 D.Neighbors=["A"]，A **不再通告** D 的 claim → ✗ **无效，丢弃！**
- C 同样丢弃
- D 的 claim 在一轮 gossip 内从全网消失 ✓

**多跳传播**：

拓扑 A-B-C-D-E，A 的 claim: neighbors=["B"]

- B 收到 A 的 claim：检查 A.Neighbors=["B"]，B 在通告 A 的 claim → ✓ 有效
- C 收到 A 的 claim：同样检查，B 在通告 → ✓ 有效
- D 收到 A 的 claim：同样检查，B 在通告 → ✓ 有效
- E 收到 A 的 claim：同样检查，B 在通告 → ✓ 有效

Claim 自由传播，因为验证的是 claim 内容本身（A 和 B 的互相声明关系），不是检查 sender。

A 下线后：
- B 检测到断开，B 的 Neighbors 不再包含 A
- B 停止通告 A 的 claim
- C 收到 A 的 claim：检查 A.Neighbors=["B"]，B **不再通告** → ✗ 无效，丢弃
- D、E 同样丢弃
- 全网清理 ✓

**优势**：
- 不需要 TTL/时间戳
- 不需要新消息类型
- 纯拓扑推理，自动清理 stale claims
- 支持多跳传播
- 逻辑统一，不检查 sender，只验证 claim 内容

### 链路级互相印证（Link-Level Mutual Validation）

#### 设计决策

**将节点级互相印证改造为链路级互相印证**，在同一个位置（路由验证逻辑）实现，验证粒度从"节点关系"细化到"具体链路"。

**原因**：
1. **节点级验证不够**：节点关系有效时，stale link 也会通过验证
2. **统一位置**：和节点级验证在同一个地方，逻辑一致
3. **统一数据流**：路由和拓扑都使用 `validatedClaims`，保持一致
4. **自然消亡机制**：严格验证，等双向确认，反向没到就过滤，到了就通过

#### 实现

**位置**：`mesh/mesh.go` 路由验证逻辑（原节点级验证位置）

**规则**：如果 X 声明到 Y 的链路为 (localSeq=L, remoteSeq=R)，那么 Y 声明到 X 的链路必须有 (localSeq=R, remoteSeq=L)。否则该链路无效，从 claim 中移除。

**逻辑**：
```go
// 对每个 claim 的每个 neighbor 的每个 link
for _, neighbor := range claim.neighbors {
    neighborClaim := nodeIDToClaim[neighbor.NodeID]
    for _, gossipLink := range neighbor.Links {
        // 在 neighbor 的 claim 中查找反向 link
        for _, reverseNeighbor := range neighborClaim.neighbors {
            if reverseNeighbor.NodeID == claim.nodeID {
                for _, reverseLink := range reverseNeighbor.Links {
                    if reverseLink.LocalSeq == gossipLink.RemoteSeq && 
                       reverseLink.RemoteSeq == gossipLink.LocalSeq {
                        // 反向匹配，保留此 link
                        validatedLinks = append(validatedLinks, gossipLink)
                    }
                }
            }
        }
    }
}
```

**传播延迟处理**：

与节点级验证相同，采用**严格过滤，等待双向确认**：

- 反向 link 没到 → 过滤掉
- 反向 link 到了 → 重新验证时通过
- 原始数据保留在 `peers[].ClaimedSubnets`，每次重新构建 `bestClaims` 并验证

#### Stale Link 清理

**场景**：QG 重启后，旧 link (seq=7) 如何被清理？

1. QG 重启，与 VM 建立新连接（localSeq=8, remoteSeq=2）
2. QG 发送新 gossip，`ClaimedSubnets` 只包含新 link (seq=8)
3. VM 收到新 gossip，更新 `peers[peerQG].ClaimedSubnets`（整体替换）
4. VM 构建 `bestClaims` 时，只看到新 link (seq=8)
5. 链路级验证：检查反向 link → VM 自己的 claim 有 (2, 8) ✓
6. 新 link 通过验证，进入 `validatedClaims`
7. **旧 link (seq=7) 不在原始数据中**（被新数据覆盖），自然消失
8. VM 向其他节点转发新 gossip，全网逐步更新
9. 全网清理完成 ✓

**优势**：
- 与节点级验证机制一致，逻辑统一
- 自动清理 stale link，不需要额外的老化机制
- 传播窗口期内临时过滤，最终一致性保证
- 路由和拓扑都使用验证后的数据，保持一致

### 全网拓扑推导

从**经过邻居印证的** ClaimedSubnets 推导拓扑边（`buildValidatedClaims` + `buildTopologyGraph`）：

```go
// 从 validatedClaims 推导拓扑（不用原始 peer.ClaimedSubnets）
validatedClaims := m.buildValidatedClaims(allPeers)
graph := m.buildTopologyGraph(validatedClaims)
```

**关键设计决策**：`buildTopologyGraph` 必须使用经过邻居印证的 `validatedClaims`，而不是原始的 `peer.ClaimedSubnets`。原因：

- 原始 `ClaimedSubnets` 在 `UpdateGossip` 中不验证，直接存储
- 如果直接使用原始数据，拓扑图会包含已过时的节点/链路（如 qgw 下线后仍被纳入拓扑）
- Dijkstra 基于这个拓扑图计算的 `bestPaths` 会指向不存在的节点，导致数据面不通
- 使用印证后的数据，拓扑图与路由表（`bestClaims`/`bestRoutes`）同步收敛

**示例**（qgw 下线后）：
- qgw 下线前：validatedClaims 包含 qgw，bestPaths 指向 qgw ✓
- qgw 下线后：qgw 的直连邻居（如 qg）停止通告 qgw 的 claim
- 一轮 gossip 内：全网其他节点的 validatedClaims 都删除 qgw
- buildTopologyGraph 立即反映：qgw 节点和边从拓扑图消失
- Dijkstra 重新计算：bestPaths 指向新的下一跳（如 jf） ✓

**原始 ClaimedSubnets 推导（已废弃）**：
```go
// 从ClaimedSubnets推导拓扑（旧实现，未印证）
edgeSet := make(map[string]FullTopologyEdge)
for _, cs := range allClaimedSubnets {
    for _, neighbor := range cs.Neighbors {
        key := edgeKey(cs.NodeID, neighbor)
        edgeSet[key] = FullTopologyEdge{From: cs.NodeID, To: neighbor}
    }
}
```

**印证后 ClaimedSubnets 推导（当前实现）**：
- gg.neighbors=[ms9, ms10]（经过 ms9/ms10 反向印证） → 边(gg,ms9), (gg,ms10)
- ms9.neighbors=[gg, x]（经过 gg/x 反向印证） → 边(ms9,gg), (ms9,x)
- ms10.neighbors=[gg]（经过 gg 反向印证） → 边(ms10,gg)
- qgw 下线后：qgw 的 claim 因无法通过印证被过滤，不出现在拓扑图中 ✓

去重后得到全网拓扑。

## 实现步骤

1. **协议层**（已完成）：
   - 修改GossipInfo结构，移除NodeID和Subnet字段
   - 修改GossipRoute和GossipDomainSuffix，移除Hop字段，添加NodeID字段
   - 修改GossipClaimedSubnet，添加Neighbors字段
   - 移除GossipTopologyEdge结构
   - **P2PProtocolVersion 从 2 升到 3**（协议不兼容，旧版本节点会拒绝连接）

2. **发送逻辑**（已完成）：
   - 修改broadcastGossip()，构建新的报文格式
   - 自己的ClaimedSubnet条目包含Neighbors
   - Routes和DomainSuffixes引用nodeID

3. **接收逻辑**（已完成）：
   - 修改UpdateGossip()，解析新格式
   - **移除互相声明验证**：验证只在发送方进行，接收方只负责存储
   - 建立nodeID到hop/subnet/neighbors的映射
   - Routes和DomainSuffixes的hop从映射中查找

4. **聚合逻辑**（已完成）：
   - 在broadcastGossip()聚合时，对每个claim执行互相声明验证
   - 无效的claim（origin的某个neighbor不再声明origin）不纳入bestClaims
   - **验证只在发送方进行**，避免重复验证

5. **拓扑展示**：
   - 修改GetFullTopology()，从ClaimedSubnets.Neighbors推导边
   - 移除对TopologyEdges的依赖

6. **测试验证**：
   - 验证节点下线后claim自动清理
   - 验证全网拓扑正确展示
   - 验证split horizon正常工作
   - 验证多跳传播正常

## 优势

1. **解决游荡问题**：过时路由自动清理，不会累积到400+ hop
2. **消除冗余**：减少字段重复，简化协议
3. **减小报文**：移除冗余字段，减少网络开销
4. **逻辑清晰**：引用式设计，关系明确
5. **自动一致性**：节点信息变更时，相关路由和拓扑自动更新

## DNS 域名解析优化

### 问题

在实现全网拓扑后，发现间接节点（如 ms9.phn、ms10.phn）无法通过 DNS 解析。原因是 `ResolveMeshDomain` 函数只检查直接连接的 peers，不检查通过 gossip 学习到的间接节点。

### 解决方案

修改 `ResolveMeshDomain` 函数，增加对 `ClaimedSubnets` 的检查：

```go
func (m *MeshManager) ResolveMeshDomain(domain string) net.IP {
    nodeID := ParseNodeDomain(domain)
    if nodeID == "" {
        return nil
    }
    // 1. 先检查直接连接的 peers
    for _, peer := range m.topology.GetAllPeers() {
        if peer.NodeID() == nodeID && peer.Subnet != nil {
            vip := DeriveVIPFromSubnet(peer.Subnet)
            if vip != nil {
                util.LogDebug("[MESH] DNS resolve: %s -> %s", domain, vip)
            }
            return vip
        }
    }
    // 2. 再检查所有 peers 的 ClaimedSubnets（间接节点）
    for _, peer := range m.topology.GetAllPeers() {
        for _, cs := range peer.ClaimedSubnets {
            if cs.NodeID == nodeID && cs.Subnet != nil {
                vip := DeriveVIPFromSubnet(cs.Subnet)
                if vip != nil {
                    util.LogDebug("[MESH] DNS resolve: %s -> %s (via %s)", domain, vip, peer.NodeID())
                }
                return vip
            }
        }
    }
    return nil
}
```

### 优势

- 支持解析所有已知节点的域名（包括间接节点）
- 逻辑清晰：先直接，后间接
- 性能影响小：只在 DNS 解析时执行，不在关键路径上

## 验证逻辑优化

### 问题

最初设计在两个地方进行互相声明验证：
1. **UpdateGossip**（接收方）：收到 gossip 时验证
2. **broadcastGossip**（发送方）：发送 gossip 前验证

这导致重复验证，降低效率。

### 解决方案

**只在发送方（broadcastGossip）进行验证**，接收方（UpdateGossip）不做验证。

**原因**：
1. **避免重复验证**：发送方已经验证过，接收方再验证是冗余的
2. **提高效率**：减少不必要的计算
3. **简化逻辑**：接收方只需存储，不需要复杂验证
4. **结果一致**：发送方过滤掉无效 claims，接收方不会收到无效数据

### 实现

- **UpdateGossip**：移除验证逻辑，直接存储所有 claims
- **broadcastGossip**：保留验证逻辑，只发送经过验证的 claims

## 状态

- [x] 问题分析完成
- [x] 冗余分析完成
- [x] 新设计完成
- [x] 互相声明验证规则设计
- [x] 实现互相声明验证（只在发送方）
- [x] 实现 recomputeRoutes 更新
- [x] 实现 GetFullTopology 更新
- [x] 实现 DNS 域名解析优化
- [x] 优化验证逻辑（移除接收方验证）
- [ ] 测试验证
