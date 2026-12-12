# 自托管订阅发布服务设计

状态：设计定稿（待实施）
日期：2026-12-06
关联：`config/subscription.go`、`config/config.go`、`admin/admin.go`、`admin/templates/mappings.html`、`admin/templates/proxies.html`、`db/apikeys.go`

## 1. 背景与目标

phaethon 目前只有订阅**拉取**能力（`config/subscription.go`、`/subscriptions`），没有对外**发布**能力。目标是让每个节点都能承载一个订阅服务：首次交互启动时引导用户填一个订阅地址，之后由节点自己把「怎么连我 / 我聚合了哪些节点」发布成 Clash YAML，供其它 phaethon 节点或标准 Clash 客户端拉取。

目标：

1. 节点可在控制台配置并对外发布一份订阅，内容只包含**本节点入站映射**、**已拉取的其它订阅节点**、**外部上游订阅节点**三类来源。
2. 发布内容携带 `p2p` / `p2p-udp` / `v2` 开关的**显式值**，客户端拉取后立即按值生效，不依赖任何默认推断。
3. 发布凭据独立于管理凭据：新增 `phs_` 订阅 token，与管理 API token（`phk_`）分开存储、分开页面。
4. 消费端可对订阅节点做本地覆盖，覆盖持久化，刷新不丢；不自动建代理组。
5. 首次终端交互初始化（`db/init.go`）新增可跳过的订阅地址步骤，失败不阻断初始化。

非目标：

- 不做多格式输出，只输出 Clash YAML。
- 不做订阅发布项的独立 profile 实体：token 记录本身就是发布配置。
- 不把 `path-mtu` 发布出去，交给客户端自动探测。
- 不自动创建代理组。

## 2. 关键决策

| # | 决策 | 说明 |
|---|---|---|
| D1 | 开关语义统一为「缺省即关闭」 | `p2p` / `p2p-udp` / `v2` / `udp` 未显式设置一律 `false`；手动配置与订阅拉取同一语义，不做来源区分 |
| D2 | 发布端始终显式输出四个开关 | 即使值等于默认也写出来，订阅内容自解释 |
| D3 | 发布 token 即发布配置，1:1 | 一个 token 对应一套发布视图；要多个视图就建多个 token |
| D4 | 订阅 token 独立存储、独立页面 | 前缀 `phs_`，只接受 URL 传输；管理 token `phk_` 永不接受 URL 传输 |
| D5 | 只输出 Clash YAML | `Content-Type: text/yaml; charset=utf-8` |
| D6 | 发布入口挂在映射页 | `mappings.html` 拆成两个块：映射块 + 发布块，各自独立列表和弹窗 |
| D7 | 订阅页保持独立 | 拉取与发布不混在同一块/同一 tab |
| D8 | 不自动建默认组 | 组由用户手动创建，组只引用订阅节点池，不参与开关决策 |
| D9 | 消费端本地覆盖三态 | 跟随订阅 / 强制开 / 强制关；覆盖按「订阅 + 节点名」持久化 |
| D10 | 存量迁移走 API 重存 | 发布新版本前，用现有 admin API 把存量 proxy 逐条显式写回有效值，不写迁移代码 |

## 3. 开关默认值变更（D1、D2）

### 3.1 现状

- `config.Proxy.IsP2P()`：兼容类型（`socks5` / `trojan` / `h_tunnel`）字段缺失默认 `true`（`config/config.go:92-107`）。
- `config.Proxy.IsUDP()`：兼容类型字段缺失默认 `true`（`config/config.go:174-190`）。
- `IsP2PUDP()` / `IsV2()` 已是缺省 `false`（`config/config.go:124-172`）。

### 3.2 变更

- `IsP2P()`：`P2P == nil` 返回 `false`。
- `IsUDP()`：`UDP == nil` 返回 `false`。
- 类型白名单保留：非兼容类型始终 `false`。
- 单测 `config/proxy_p2p_session_test.go:11-24` 反向修正。
- 控制台新建代理默认勾选 p2p 的两处删除：`admin/templates/proxies.html:799-803`、`:2057-2061`。
- 代理表单提交本来就总是显式携带布尔值，新建数据不会出现 `nil`。

### 3.3 存量迁移（D10）

升级后存量 `nil` 会静默变关，因此按以下顺序操作：

1. 在**旧版本**上跑一次性脚本，遍历所有节点、所有 proxy，逐条调用现有保存接口，把「旧语义下的有效值」显式写回（兼容类型 `p2p/udp` 补 `true`）。
2. 确认所有节点数据已显式化后，再部署新版本。
3. 脚本放 `scripts/migrate-link-defaults.ps1`（或 Go 工具），只读列表 + 逐条保存，不做并发写。

## 4. 发布端数据模型

新增 bucket：`publish-tokens`（`db/db.go` 常量区新增，加入初始化列表）。

存储方式沿用 `db/apikeys.go` 的约定：bucket key = `SHA-256(token)`，明文只在创建/轮换时返回一次。

```go
// config/publish_token.go
type PublishToken struct {
    Name      string     `json:"name"`
    Prefix    string     `json:"prefix"`      // phs_ 前缀，便于识别
    Enabled   bool       `json:"enabled"`
    ExpiresAt *time.Time `json:"expires_at,omitempty"` // nil = 永不
    CreatedAt time.Time  `json:"created_at"`
    LastUsedAt *time.Time `json:"last_used_at,omitempty"`
    Entries   []PublishEntry `json:"entries"`
}

type PublishEntry struct {
    Name       string `json:"name"`        // 输出到订阅里的节点名
    SourceKind string `json:"source_kind"` // "mapping" | "subscription"
    SourceRef  string `json:"source_ref"`  // mapping 名 / 订阅名
    NodeRef    string `json:"node_ref"`    // subscription 来源时的节点名；mapping 来源为空
    P2P        bool   `json:"p2p"`
    P2PUDP     bool   `json:"p2p-udp"`
    V2         bool   `json:"v2"`
    UDP        bool   `json:"udp"`
    // 载体 TLS 不自验（mapping 的 trojan 监听用自签/mesh CA 证书）；
    // 节点身份仍由 P2P 内层 mTLS 认证。
    SkipCertVerify bool `json:"skip-cert-verify,omitempty"`
    Server     string `json:"server,omitempty"` // 覆盖对外地址；空 = <nodeid>.phn
    Port       int    `json:"port,omitempty"`   // 覆盖对外端口；空 = 源端口
}
```

要点：

- 不存 `path-mtu`。
- `SourceKind=mapping` 时，类型/凭据/端口从 `config.Mapping` 实时读取；mapping 改了，订阅自动跟随。
- `SourceKind=subscription` 时，从该订阅节点池实时读取节点；节点消失则该条目渲染时跳过并记日志。
- `skip-cert-verify` 只影响载体 TLS 校验：mapping 来源按条目值渲染，subscription 来源保留节点自身值、条目置 true 时强制打开。P2P 身份认证不受影响。
- 同一个源节点可被多个 token 引用，互不影响。

## 5. 发布端 HTTP 接口

均在管理认证内（`/api/...`），沿用 `authMiddleware`：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/publish-tokens` | 列表（不含明文，含节点数、状态、最近访问） |
| POST | `/api/publish-tokens` | 创建，返回一次明文 token |
| PUT | `/api/publish-tokens/{name}` | 更新配置（名称、来源、开关、有效期） |
| POST | `/api/publish-tokens/{name}/rotate` | 轮换 token，返回一次新明文，旧值立即失效 |
| POST | `/api/publish-tokens/{name}/renew` | 续期（更新 `expires_at`） |
| DELETE | `/api/publish-tokens/{name}` | 删除 |
| GET | `/api/publish-sources` | 可选来源枚举：mapping 列表、订阅列表及各节点 |

公开接口：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/sub/{token}` | 返回该 token 的 Clash YAML |

公开接口规则：

- 仅 `GET`；其余方法返回 405。
- 加入 `isPublicPath` 白名单（`admin/admin.go:1197-1224`），但 handler 内部自行校验 token；管理 API 仍走原认证。
- 只接受 `phs_` token。管理 token `phk_`、`X-Admin-Token`、`Authorization` 一律不参与该路径认证。
- 校验顺序：token 存在 → 未禁用 → 未过期 → 渲染。任一失败统一 `404`，不区分原因。
- `Cache-Control: no-store`、`Pragma: no-cache`。
- 日志不记录完整路径/query，只记 token 前缀与来源 IP。
- 简单内存限流：按 token 每分钟 60 次，超限 429。
- 每次成功访问按分钟粒度更新 `LastUsedAt`（同 `db.TouchAPIKey`）。

## 6. 订阅内容渲染

只输出 Clash YAML，结构：

```yaml
proxies:
  - name: mb-trojan
    type: trojan
    server: mb.phn
    port: 443
    password: ...
    sni: ...
    p2p: false
    p2p-udp: false
    v2: false
```

规则：

- `server`：条目 `server` 覆盖 > 节点自身 `server`（订阅来源）> `<nodeid>.phn`（mapping 来源）。
- `port`：条目 `port` 覆盖 > mapping 端口 / 订阅节点端口。
- `mapping` 来源映射为 `config.Proxy`：`type=m.Type`、`port=m.Port`、`username/password/sni` 取 mapping 字段；反向映射类（`reverse-proxy`/`reverse-address` 非空）不进入可选来源。
- `subscription` 来源直接复制该节点，再套用条目覆盖的四个开关与地址。
- 四个开关始终显式写出。
- 节点名冲突：按 `来源名-节点名` 加前缀去重，保证输出内唯一。
- 空结果输出 `proxies: []`，不报错。

## 7. 控制台交互

### 7.1 映射页拆两个块（D6）

`admin/templates/mappings.html` 顶部保留现有映射块，新增「发布」块：

- 发布块列表列：名称 / 状态（启用、过期时间）/ 节点数 / 订阅地址（脱敏 + 复制）/ 最近访问 / 操作。
- 操作：编辑、复制链接、轮换、续期、启用/停用、删除。
- 新建/编辑走弹窗，三段式：
  1. 基本信息：名称、启用、有效期（永久 / 7 天 / 30 天 / 自定义日期，存 UTC）。
  2. 来源：三类来源添加器。
     - 本节点映射：勾选映射（只列可直接连接的监听型映射）。
     - 其它节点订阅：选订阅 → 多选节点（搜索、全选、按前缀过滤）。
     - 外部上游订阅：同上。
  3. 节点与开关：逐节点 `p2p / p2p-udp / v2`（默认全关）+ mapping 来源的 `server/port` 覆盖。
- token 明文只在创建和轮换后显示一次；列表只显示前缀。
- 刷新沿用版本号通知机制，不整页刷新。

### 7.2 订阅页（D7）

订阅页保持独立，不出现发布内容。每行新增「节点」入口，打开节点清单：

- 显示：名称 / 类型 / `server:port` / 四个开关的当前生效值 / 来源标记。
- 每个节点可编辑本地覆盖：跟随订阅 / 强制开 / 强制关。
- 覆盖即时生效（写库后重算节点池），不依赖刷新，不影响组。

## 8. 消费端覆盖（D8、D9）

### 8.1 存储

`config.Subscription` 新增持久化字段：

```go
type LinkOverride struct {
    P2P    *bool `json:"p2p,omitempty" yaml:"p2p,omitempty"`
    P2PUDP *bool `json:"p2p-udp,omitempty" yaml:"p2p-udp,omitempty"`
    V2     *bool `json:"v2,omitempty" yaml:"v2,omitempty"`
    UDP    *bool `json:"udp,omitempty" yaml:"udp,omitempty"`
}

// Subscription 增加：
Overrides map[string]LinkOverride `json:"node-overrides,omitempty" yaml:"node-overrides,omitempty"`
```

`nil` = 跟随订阅，非 `nil` = 本地强制。

### 8.2 应用时机

`Subscription.SetNodes`（`config/config.go:266-280`）在解析结果入池前统一套用覆盖：

1. 解析订阅内容得到节点。
2. 按节点名查 `Overrides`，非空字段覆盖节点对应字段。
3. 写入节点池。
4. 清理 `Overrides` 中已不存在的节点名（避免陈旧项），并落库。

开关在**拉取/刷新时**生效，不等建组；组只从节点池取节点。

### 8.3 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| PATCH | `/api/subscriptions/{name}/nodes/{node}/options` | 设置/清除四个开关覆盖，只传需要改的字段 |

## 9. 首次交互初始化

`db/init.go` 的交互式向导新增一步「订阅地址」：

- 可跳过；也允许直接回车跳过。
- 输入后校验协议（`http`/`https`），尝试拉取并解析；失败只提示，不阻断初始化。
- 成功后创建订阅记录并触发一次节点拉取。
- 交互文本走现有中英文案体系，不新增网页引导。

## 10. 安全

- `phs_` token 只存 SHA-256，明文一次性返回。
- URL 传输是订阅场景的固有要求，用以下手段降低泄露面：`no-store`、不记日志路径、限流、可禁用/过期/轮换。
- 管理 token 继续只走 header（`admin/admin.go:1316-1351`），`/sub/*` 不接受任何管理凭据。
- 输出前对节点名做转义，避免 YAML 注入。
- 上游订阅内容不落日志。

## 11. 测试

单测：

- `IsP2P` / `IsUDP` 缺省为 `false`，显式值优先。
- 发布渲染：四个开关恒显式；`server/port` 覆盖优先级；同名去重；空结果。
- token：过期/禁用/不存在统一 404；轮换后旧 token 失效；续期恢复。
- `/sub/*` 仅在 `GET` 公开；管理 token 不能访问。
- `SetNodes` 套用覆盖；刷新保留覆盖；节点消失清理覆盖。
- mapping 来源不包含反向映射；上游订阅节点缺失时跳过。

联调：

- 本地起服务，创建 token，用标准 Clash 拉取（`skip-cert-verify`）核对字段。
- 用两个节点互拉，验证 `p2p` 开/关两种行为。
- 验证订阅页覆盖在刷新后仍生效。

## 12. 实施切片

1. 开关缺省语义变更 + 单测反转 + 控制台默认勾选移除。
2. `publish-tokens` 存储与 CRUD API（含 token 生成、过期、轮换、续期）。
3. 来源枚举与订阅渲染（mapping / 订阅节点、覆盖、去重）。
4. `/sub/{token}` 公开端点（认证旁路、限流、no-store、日志脱敏）。
5. 映射页新增发布块 + 三段式弹窗。
6. 消费端覆盖存储、`SetNodes` 套用、订阅页节点清单与覆盖编辑。
7. 首次初始化订阅步骤。
8. 存量 proxy 显式化脚本；本地/小范围验证。

部署约束：本文档只做设计与本地验证，不部署现网；存量显式化脚本在正式升级前执行。
