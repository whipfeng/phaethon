package db

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bolt "go.etcd.io/bbolt"
	"phaethon/config"
	"phaethon/util"
)

// ruleSnapshot is an immutable view of the configuration used by the data
// path. Writers build a new snapshot and atomically publish it, so readers
// never touch maps that are being mutated.
type ruleSnapshot struct {
	proxies           map[string]*config.Proxy
	groups            map[string]*config.ProxyGroup
	subscriptions     map[string]*config.Subscription
	mappings          map[string]*config.Mapping
	rules             []*config.Rule
	resolvers         []*config.Resolver
	matchers          []config.Matcher
	matcherTimeRanges []config.TimeRange
	matcherRules      []string // raw rule text, parallel to matchers
}

var emptyRuleSnapshot = &ruleSnapshot{
	proxies:       map[string]*config.Proxy{},
	groups:        map[string]*config.ProxyGroup{},
	subscriptions: map[string]*config.Subscription{},
	mappings:      map[string]*config.Mapping{},
}

// RuleMatcher 是统一的规则匹配器
// 所有配置（静态+动态）存储在对象 Map 中，通过 Watch 实时同步
type RuleMatcher struct {
	// 统一对象 Map（包含静态+动态）
	proxies       map[string]*config.Proxy
	groups        map[string]*config.ProxyGroup
	subscriptions map[string]*config.Subscription
	mappings      map[string]*config.Mapping
	rules         []*config.Rule
	resolvers     []*config.Resolver
	mesh          *config.MeshConfig

	// 编译后的匹配器（从 rules 生成）
	matchers          []config.Matcher
	matcherTimeRanges []config.TimeRange
	matcherRules      []string // 原始规则文本，与 matchers 一一对应

	// 保护并发访问
	mu sync.RWMutex

	// snap is the lock-free snapshot read by the data path.
	snap atomic.Pointer[ruleSnapshot]
}

// currentSnapshot returns the latest published snapshot.
func (m *RuleMatcher) currentSnapshot() *ruleSnapshot {
	if s := m.snap.Load(); s != nil {
		return s
	}
	return emptyRuleSnapshot
}

// publishLocked rebuilds and publishes the immutable snapshot.
// Callers must hold m.mu (or be in single-threaded construction).
func (m *RuleMatcher) publishLocked() {
	s := &ruleSnapshot{
		proxies:           make(map[string]*config.Proxy, len(m.proxies)),
		groups:            make(map[string]*config.ProxyGroup, len(m.groups)),
		subscriptions:     make(map[string]*config.Subscription, len(m.subscriptions)),
		mappings:          make(map[string]*config.Mapping, len(m.mappings)),
		rules:             m.rules,
		resolvers:         m.resolvers,
		matchers:          m.matchers,
		matcherTimeRanges: m.matcherTimeRanges,
		matcherRules:      m.matcherRules,
	}
	for k, v := range m.proxies {
		s.proxies[k] = v
	}
	for k, v := range m.groups {
		s.groups[k] = v
	}
	for k, v := range m.subscriptions {
		s.subscriptions[k] = v
	}
	for k, v := range m.mappings {
		s.mappings[k] = v
	}
	m.snap.Store(s)
}

// lookupProxy/lookupGroup/lookupSubscription are lock-free lookups used by
// group resolution callbacks, which may run on the data path.
func (m *RuleMatcher) lookupProxy(name string) *config.Proxy {
	return m.currentSnapshot().proxies[name]
}

func (m *RuleMatcher) lookupGroup(name string) *config.ProxyGroup {
	return m.currentSnapshot().groups[name]
}

func (m *RuleMatcher) lookupSubscription(name string) *config.Subscription {
	return m.currentSnapshot().subscriptions[name]
}

// BuildRuleMatcher 从数据库构建 RuleMatcher
func BuildRuleMatcher() (*RuleMatcher, error) {
	m := &RuleMatcher{
		proxies:       make(map[string]*config.Proxy),
		groups:        make(map[string]*config.ProxyGroup),
		subscriptions: make(map[string]*config.Subscription),
		mappings:      make(map[string]*config.Mapping),
	}

	// 从数据库加载规则匹配需要的数据
	err := View(func(tx *bolt.Tx) error {
		// 加载代理到 map
		proxies, err := listTx[config.Proxy](tx, BucketProxies)
		if err != nil {
			return fmt.Errorf("load proxies: %w", err)
		}
		for _, p := range proxies {
			m.proxies[p.Name] = p
		}

		// 加载代理组到 map
		groups, err := listTx[config.ProxyGroup](tx, BucketProxyGroups)
		if err != nil {
			return fmt.Errorf("load proxy groups: %w", err)
		}
		for _, g := range groups {
			m.groups[g.Name] = g
		}

		// 加载订阅到 map（元数据 + 节点池）
		subs, err := listTx[config.Subscription](tx, BucketSubscriptions)
		if err != nil {
			return fmt.Errorf("load subscriptions: %w", err)
		}
		for _, sub := range subs {
			// 直接在当前事务中读取订阅节点，避免嵌套事务
			var nodesData *SubscriptionNodes
			nodesData, err = getTx[SubscriptionNodes](tx, BucketSubscriptionNodes, []byte(sub.Name))
			if err != nil && err != ErrNotFound {
				return fmt.Errorf("load subscription nodes for %s: %w", sub.Name, err)
			}
			var nodes map[string]*config.Proxy
			if nodesData != nil {
				nodes = nodesData.Proxies
			}
			if nodes != nil {
				sub.ApplyOverridesTo(nodes)
				attachSubscriptionResolver(sub, nodes)
				sub.SubMu.Lock()
				sub.SubProxies = nodes
				sub.SubMu.Unlock()
			}
			m.subscriptions[sub.Name] = sub
		}

		// 加载规则（字符串，后续解析为 Rule 对象）
		ruleStrs, err := listRulesTx(tx)
		if err != nil {
			return fmt.Errorf("load rules: %w", err)
		}
		var ruleErrs []error
		m.rules, ruleErrs = parseRules(ruleStrs)
		// 历史脏数据不允许阻断启动（D15）：跳过并告警，由用户在管理面修正。
		for _, e := range ruleErrs {
			util.LogModuleWarn("db", "skip invalid rule: %v", e)
		}

		// 加载映射到 map
		mappings, err := listTx[config.Mapping](tx, BucketMappings)
		if err != nil {
			return fmt.Errorf("load mappings: %w", err)
		}
		for _, mp := range mappings {
			m.mappings[mp.Name] = mp
		}

		// 加载解析器
		if m.resolvers, err = listTx[config.Resolver](tx, BucketResolvers); err != nil {
			return fmt.Errorf("load resolvers: %w", err)
		}

		// 加载 Mesh 配置（仅用于 resolver 的 src-relative）
		cb := tx.Bucket(BucketMeshConfig)
		if cb != nil {
			var mesh config.MeshConfig
			if present, err := readScalarInto(cb, BucketMeshConfig, keyMesh, &mesh); err != nil {
				return err
			} else if present {
				m.mesh = &mesh
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// 调用 init() 构建对象关系
	if err := m.init(); err != nil {
		return nil, fmt.Errorf("config init: %w", err)
	}

	return m, nil
}

// parseRules 将规则字符串解析为 Rule 对象。非法规则不阻断加载（历史数据容忍），
// 但会逐条返回带行号的错误，交由调用方告警或拒绝保存。
func parseRules(ruleStrs []string) ([]*config.Rule, []error) {
	rules := make([]*config.Rule, 0, len(ruleStrs))
	var errs []error
	for i, ruleStr := range ruleStrs {
		rule, err := parseRule(ruleStr)
		if err != nil {
			errs = append(errs, fmt.Errorf("第 %d 条规则 %q: %w", i+1, strings.TrimSpace(ruleStr), err))
			continue
		}
		if rule != nil {
			rules = append(rules, rule)
		}
	}
	return rules, errs
}

// parseRule 严格解析单条规则字符串（D15）。
// 支持 "//" 前缀表示禁用（转为结构化 Enabled=false），末尾可带 no-resolve。
func parseRule(ruleStr string) (*config.Rule, error) {
	raw := strings.TrimSpace(ruleStr)
	if raw == "" {
		return nil, nil
	}

	enabled := true
	if strings.HasPrefix(raw, "//") {
		enabled = false
		raw = strings.TrimSpace(strings.TrimPrefix(raw, "//"))
	}
	if raw == "" {
		return nil, nil // 纯注释行
	}

	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	if len(parts) < 2 {
		return nil, fmt.Errorf("格式应为 TYPE,PATTERN,TARGET")
	}

	// 末尾的 no-resolve 是 Clash 兼容选项，不属于目标代理
	if len(parts) >= 3 && strings.EqualFold(parts[len(parts)-1], "no-resolve") {
		parts = parts[:len(parts)-1]
	}
	if len(parts) < 2 {
		return nil, fmt.Errorf("缺少目标代理")
	}

	ruleType := strings.ToUpper(parts[0])
	action := parts[len(parts)-1]
	if action == "" {
		return nil, fmt.Errorf("缺少目标代理")
	}
	proxyName, mappingName, tr := config.ParseProxyName(action)
	if strings.TrimSpace(proxyName) == "" {
		return nil, fmt.Errorf("目标代理为空")
	}

	var pattern string
	switch ruleType {
	case "MATCH":
		if len(parts) > 2 {
			return nil, fmt.Errorf("MATCH 不接受匹配模式")
		}
	case "DOMAIN":
		if len(parts) < 3 {
			return nil, fmt.Errorf("DOMAIN 缺少域名")
		}
		pattern = strings.ToLower(parts[1])
		if err := validateDomainPattern(pattern); err != nil {
			return nil, err
		}
	case "DOMAIN-SUFFIX":
		if len(parts) < 3 {
			return nil, fmt.Errorf("DOMAIN-SUFFIX 缺少域名后缀")
		}
		pattern = strings.ToLower(strings.TrimPrefix(parts[1], "."))
		if err := validateDomainPattern(pattern); err != nil {
			return nil, err
		}
	case "IP-CIDR", "IP-CIDR6":
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s 缺少网段", ruleType)
		}
		pattern = parts[1]
		if _, _, err := net.ParseCIDR(pattern); err != nil {
			return nil, fmt.Errorf("非法 CIDR %q", pattern)
		}
	default:
		return nil, fmt.Errorf("未知规则类型 %q", ruleType)
	}

	return &config.Rule{
		Type:        ruleType,
		Pattern:     pattern,
		ProxyName:   proxyName,
		MappingName: mappingName,
		TimeRange:   &tr,
		Enabled:     enabled,
		Raw:         strings.TrimSpace(ruleStr),
	}, nil
}

// ValidateRuleString 严格校验一条规则字符串，供管理面在保存前调用（D15）。
// 空行/纯注释返回 nil。
func ValidateRuleString(rule string) error {
	_, err := parseRule(rule)
	return err
}

// ParseRuleForReference 解析规则字符串并返回目标代理与启停状态，供管理面做
// 引用检查（D15：按结构化 Enabled 判断，不再看 "//" 前缀）。
// 非法规则返回 ok=false。
func ParseRuleForReference(rule string) (proxyName string, enabled bool, ok bool) {
	r, err := parseRule(rule)
	if err != nil || r == nil {
		return "", false, false
	}
	return r.ProxyName, r.Enabled, true
}

// validateDomainPattern rejects empty or obviously malformed domain patterns:
// a typo must fail loudly instead of matching everything (D15).
func validateDomainPattern(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("域名为空")
	}
	if strings.ContainsAny(pattern, " \t/") {
		return fmt.Errorf("域名 %q 含非法字符", pattern)
	}
	if pattern == "*" {
		return fmt.Errorf("不支持通配符域名，请用 MATCH 或 DOMAIN-SUFFIX")
	}
	return nil
}

// ResolveMatch 执行规则匹配
func (m *RuleMatcher) ResolveMatch(req *config.AddrRequest, mappingName string) (
	*config.AddrRequest, *config.Proxy, *config.MatchResult, error) {

	util.LogModuleDebug("system", "[RESOLVE-DEBUG] ResolveMatch called: dst=%s:%d mapping=%s", req.DstAddr, req.DstPort, mappingName)

	// Special handling for loopback resolver domain: loc.{nodeid}.phn
	// Bypass rule matching and return DIRECT immediately to ensure loopback
	// traffic always goes direct, regardless of configured rules.
	if m.mesh != nil && m.mesh.NodeID != "" {
		loopbackDomain := "loc." + m.mesh.NodeID + ".phn"
		if strings.EqualFold(req.DstAddr, loopbackDomain) {
			util.LogModuleDebug("system", "[RESOLVE-DEBUG] loopback domain detected: %s -> DIRECT (bypassing rules)", req.DstAddr)
			// Rewrite to 127.0.0.1 but keep the original port
			return &config.AddrRequest{
				DstAddr: "127.0.0.1",
				DstPort: req.DstPort,
				CmdType: req.CmdType,
				Proto:   req.Proto,
			}, config.SingletonProxy(config.ProxyDIRECT), nil, nil
		}
	}

	// Apply resolver rules first
	req = m.resolving(req)

	var mapping *config.Mapping
	if mappingName != "" {
		mapping = m.findMapping(mappingName)
		util.LogModuleDebug("system", "[RESOLVE-DEBUG] findMapping(%s) = %v", mappingName, mapping != nil)
	}

	proxy, matchResult := m.match(req, mapping)
	util.LogModuleDebug("system", "[RESOLVE-DEBUG] ResolveMatch returning: proxy=%v matchResult=%v", proxy != nil, matchResult != nil)
	return req, proxy, matchResult, nil
}

// init builds internal lookup maps and matchers from loaded data
func (m *RuleMatcher) init() error {
	// 添加内置代理
	m.proxies[config.ProxyDIRECT] = config.SingletonProxy(config.ProxyDIRECT)
	m.proxies[config.ProxyREJECT] = config.SingletonProxy(config.ProxyREJECT)

	// 添加内置映射（TUN）
	m.mappings["TUN"] = &config.Mapping{Name: "TUN", Type: "tun"}

	// 初始化代理（类型转换、速率限制器等）
	for _, proxy := range m.proxies {
		if !proxy.IsEnabled() {
			continue
		}
		proxy.Type = strings.ToLower(proxy.Type)

		// Convert Clash/Mihomo shorthand bandwidth (Mbps) to bytes per second.
		if proxy.Up > 0 && proxy.UpBps == 0 {
			proxy.UpBps = proxy.Up * 125000
		}
		if proxy.Down > 0 && proxy.DownBps == 0 {
			proxy.DownBps = proxy.Down * 125000
		}

		if proxy.UpBps > 0 {
			proxy.UpRateLimiter = config.NewRateLimiter("UpRateLimiter_"+proxy.Name, proxy.UpBps)
		}
		if proxy.DownBps > 0 {
			proxy.DownRateLimiter = config.NewRateLimiter("DownRateLimiter_"+proxy.Name, proxy.DownBps)
		}
	}

	// 初始化订阅
	for _, sub := range m.subscriptions {
		if !sub.IsEnabled() {
			continue
		}
		if sub.SubProxies == nil {
			sub.SubProxies = make(map[string]*config.Proxy)
		}
	}

	// Validate and precompute resolvers.
	util.LogModuleInfo("system", "init: mesh=%v resolverCount=%d", m.mesh != nil, len(m.resolvers))
	resolvers, err := m.prepareResolvers(m.resolvers)
	if err != nil {
		return err
	}
	m.resolvers = resolvers

	// 初始化代理组
	for _, group := range m.groups {
		if !group.IsEnabled() {
			continue
		}
		if err := group.Init(); err != nil {
			return err
		}
	}

	// 检测代理组循环引用
	for _, group := range m.groups {
		if !group.IsEnabled() {
			continue
		}
		if err := m.checkGroupCycle(group.Name, make(map[string]bool)); err != nil {
			return err
		}
	}

	// Publish once before wiring, so lock-free callbacks see the built maps.
	m.publishLocked()

	// 注入查找回调（读快照，避免数据面与写路径并发访问 map）
	for _, group := range m.groups {
		g := group
		g.ResolveProxy = m.lookupProxy
		g.ResolveGroup = m.lookupGroup
		g.ResolveSubscription = m.lookupSubscription
	}

	// 验证代理组的订阅引用
	for _, group := range m.groups {
		if !group.IsEnabled() {
			continue
		}
		if group.Subscription != "" {
			if _, ok := m.subscriptions[group.Subscription]; !ok {
				return fmt.Errorf("group %s references unknown subscription: %s", group.Name, group.Subscription)
			}
		}
	}

	// 设置代理链（必须在组注册之后）
	for _, proxy := range m.proxies {
		visited := map[*config.Proxy]bool{}
		if err := m.setNext(proxy, visited); err != nil {
			return err
		}
	}

	// 构建匹配器
	if err := m.buildMatchers(); err != nil {
		return err
	}

	m.publishLocked()
	return nil
}

// prepareResolvers 校验并预计算 resolver 列表（构建期与热更新共用）：
// proto 校验、src-relative 展开为 <host>.<node-id>.phn、注入 loopback。
func (m *RuleMatcher) prepareResolvers(resolvers []*config.Resolver) ([]*config.Resolver, error) {
	nodeID := ""
	if m.mesh != nil {
		nodeID = strings.TrimSpace(m.mesh.NodeID)
	}
	for _, resolver := range resolvers {
		if resolver == nil {
			continue
		}
		resolver.Proto = strings.ToLower(strings.TrimSpace(resolver.Proto))
		switch resolver.Proto {
		case "", "tcp", "udp":
		default:
			return nil, fmt.Errorf("resolver %s: invalid proto %q (must be tcp or udp)", resolver.Name, resolver.Proto)
		}
		resolver.SrcFull = ""
		if resolver.SrcRelative {
			if strings.TrimSpace(resolver.SrcHost) == "" {
				return nil, fmt.Errorf("resolver %s: src-relative requires src-host", resolver.Name)
			}
			if nodeID == "" {
				return nil, fmt.Errorf("resolver %s: src-relative requires mesh node-id", resolver.Name)
			}
			resolver.SrcFull = resolver.SrcHost + "." + nodeID + ".phn"
		}
	}

	// Inject built-in loopback resolver: loc.<node-id>.phn -> 127.0.0.1
	// (host-only rewrite, port preserved). Only when mesh node-id is available
	// and no user-defined resolver already matches this source.
	if nodeID != "" {
		loopbackSrc := "loc." + nodeID + ".phn"
		hasLoopback := false
		for _, resolver := range resolvers {
			if resolver != nil && resolver.EffectiveSrcHost() == loopbackSrc {
				hasLoopback = true
				break
			}
		}
		if !hasLoopback {
			enabled := true
			resolvers = append([]*config.Resolver{{
				Name:    "__LOOPBACK_LOC__",
				Enabled: &enabled,
				SrcHost: loopbackSrc,
				SrcPort: 0,
				DstHost: "127.0.0.1",
				DstPort: 0,
			}}, resolvers...)
			util.LogModuleInfo("system", "injected loopback resolver: %s -> 127.0.0.1", loopbackSrc)
		}
	} else {
		util.LogModuleWarn("system", "nodeID is empty, skip loopback resolver injection")
	}
	return resolvers, nil
}

// GetGroup 获取指定的代理组（用于 API 查询，读快照）
func (m *RuleMatcher) GetGroup(name string) *config.ProxyGroup {
	return m.currentSnapshot().groups[name]
}

// LookupProxy 获取已接好 via 链（Next 指针）的代理。
// 与 db.GetProxy 的区别：后者返回 DB 新鲜副本，Next 恒为 nil；
// 健康检查等需要沿链拨号的场景必须用这里返回的实例。
func (m *RuleMatcher) LookupProxy(name string) *config.Proxy {
	return m.currentSnapshot().proxies[name]
}

// ListGroups 返回 matcher 持有的全部代理组。
// 组的成员解析回调指向 m.proxies，因此拿到手的就是接好链的代理。
func (m *RuleMatcher) ListGroups() []*config.ProxyGroup {
	s := m.currentSnapshot()
	groups := make([]*config.ProxyGroup, 0, len(s.groups))
	for _, g := range s.groups {
		groups = append(groups, g)
	}
	return groups
}

// rewireNextChains 全量重接 via 链。watcher 换入的新代理副本 Next 为 nil，
// 且其他代理的 Next 可能仍指向旧副本，需整体重建（与构建期 setNext 一致）。
func (m *RuleMatcher) rewireNextChains() {
	// Publish first so lock-free lookups used by setNext see the new maps.
	m.publishLocked()
	for _, p := range m.proxies {
		visited := map[*config.Proxy]bool{}
		if err := m.setNext(p, visited); err != nil {
			util.LogModuleWarn("db", "rewire next chain for %s failed: %v", p.Name, err)
		}
	}
}

// AddProxy 添加代理到统一 Map（由 ControlManager 调用）
func (m *RuleMatcher) AddProxy(proxy *config.Proxy) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	m.proxies[proxy.Name] = proxy
	util.LogModuleInfo("db", "added proxy: %s", proxy.Name)
}

// RemoveProxy 从统一 Map 移除代理（由 ControlManager 调用）
func (m *RuleMatcher) RemoveProxy(proxyName string) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	delete(m.proxies, proxyName)
	util.LogModuleInfo("db", "removed proxy: %s", proxyName)
}

// AddMapping 添加映射到统一 Map
func (m *RuleMatcher) AddMapping(mapping *config.Mapping) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	m.mappings[mapping.Name] = mapping
}

// RemoveMapping 从统一 Map 移除映射
func (m *RuleMatcher) RemoveMapping(mappingName string) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	delete(m.mappings, mappingName)
}

// AddRule 添加规则
func (m *RuleMatcher) AddRule(rule *config.Rule) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	// 前置，优先级最高
	m.rules = append([]*config.Rule{rule}, m.rules...)
	// 重建匹配器
	m.buildMatchers()
}

// RemoveRule 移除规则（按代理名）
func (m *RuleMatcher) RemoveRule(proxyName string) {
	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()
	newRules := make([]*config.Rule, 0, len(m.rules))
	for _, rule := range m.rules {
		if rule.ProxyName != proxyName {
			newRules = append(newRules, rule)
		}
	}
	m.rules = newRules
	// 重建匹配器
	m.buildMatchers()
}

// buildMatchers 构建匹配器（从 rules）。禁用规则按结构化 Enabled 跳过（D15），
// 未知类型返回错误而不是静默丢弃。
func (m *RuleMatcher) buildMatchers() error {
	m.matchers = make([]config.Matcher, 0, len(m.rules))
	m.matcherTimeRanges = make([]config.TimeRange, 0, len(m.rules))
	m.matcherRules = make([]string, 0, len(m.rules))

	for idx, rule := range m.rules {
		if !rule.Enabled {
			continue
		}
		var matcher config.Matcher
		switch rule.Type {
		case "DOMAIN":
			matcher = config.NewDomainMatcher(rule.ProxyName, rule.MappingName, rule.Pattern)
		case "DOMAIN-SUFFIX":
			matcher = config.NewDomainSuffixMatcher(rule.ProxyName, rule.MappingName, rule.Pattern)
		case "IP-CIDR", "IP-CIDR6":
			matcher = config.NewIpCidMatcher(rule.ProxyName, rule.MappingName, rule.Pattern)
		case "MATCH":
			matcher = config.NewMatchAllMatcher(rule.ProxyName, rule.MappingName)
		default:
			return fmt.Errorf("rule %d: unknown type %q", idx+1, rule.Type)
		}
		m.matchers = append(m.matchers, matcher)
		m.matcherRules = append(m.matcherRules, rule.Raw)
		if rule.TimeRange != nil {
			m.matcherTimeRanges = append(m.matcherTimeRanges, *rule.TimeRange)
		} else {
			m.matcherTimeRanges = append(m.matcherTimeRanges, config.TimeRange{})
		}
	}
	return nil
}

func (m *RuleMatcher) setNext(proxy *config.Proxy, visited map[*config.Proxy]bool) error {
	next, ok := m.proxies[proxy.ViaProxy]
	if !ok || next == nil {
		// If the name matches a proxy group, resolve it directly.
		if group, gok := m.groups[proxy.ViaProxy]; gok && group != nil {
			next = group.NextWithVisited(make(map[string]bool))
			if next != nil {
				ok = true
			}
		}
	}
	if !ok || next == nil {
		proxy.Next = config.SingletonProxy(config.ProxyDIRECT)
		return nil
	}
	if visited[next] {
		return fmt.Errorf("recycle proxy: %s", proxy.ViaProxy)
	}
	visited[next] = true
	proxy.Next = next
	return m.setNext(next, visited)
}

func (m *RuleMatcher) checkGroupCycle(name string, visited map[string]bool) error {
	if visited[name] {
		return fmt.Errorf("proxy group cycle detected involving %s", name)
	}
	visited[name] = true
	defer delete(visited, name)

	group, ok := m.groups[name]
	if !ok {
		return nil
	}
	for _, member := range group.ManualProxies {
		if _, isGroup := m.groups[member]; isGroup {
			if err := m.checkGroupCycle(member, visited); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *RuleMatcher) findMapping(name string) *config.Mapping {
	if name == "" {
		return nil
	}
	return m.currentSnapshot().mappings[name]
}

func (m *RuleMatcher) match(request *config.AddrRequest, mapping *config.Mapping) (*config.Proxy, *config.MatchResult) {
	s := m.currentSnapshot()
	nowMin := time.Now().Hour()*60 + time.Now().Minute()
	util.LogModuleDebug("system", "[MATCH-DEBUG] Starting match: dst=%s:%d mapping=%s nowMin=%d totalMatchers=%d",
		request.DstAddr, request.DstPort, func() string {
			if mapping != nil {
				return mapping.Name
			}
			return "<nil>"
		}(), nowMin, len(s.matchers))
	for i, matcher := range s.matchers {
		if i < len(s.matcherTimeRanges) && !s.matcherTimeRanges[i].Matches(nowMin) {
			util.LogModuleDebug("system", "[MATCH-DEBUG] Rule %d skipped: time range %s doesn't match nowMin=%d", i, s.matcherTimeRanges[i].String(), nowMin)
			continue
		}
		proxyName := matcher.Match(request, mapping)
		if proxyName == "" {
			util.LogModuleDebug("system", "[MATCH-DEBUG] Rule %d: no match (proxyName empty)", i)
			continue
		}
		util.LogModuleDebug("system", "[MATCH-DEBUG] Rule %d matched: proxyName=%s", i, proxyName)
		result := &config.MatchResult{
			ProxyName: proxyName,
		}
		if i < len(s.matcherRules) {
			result.Rule = s.matcherRules[i]
		}
		if mapping != nil {
			result.Mapping = mapping.Name
		}
		if i < len(s.matcherTimeRanges) {
			tr := s.matcherTimeRanges[i]
			if tr.StartMin >= 0 {
				result.TimeRange = tr.String()
			}
		}
		resolved := m.resolveName(proxyName)
		util.LogModuleDebug("system", "[MATCH-DEBUG] resolveName(%s) = %v", proxyName, resolved != nil)
		return resolved, result
	}
	util.LogModuleDebug("system", "[MATCH-DEBUG] No rule matched, returning nil")
	return nil, nil
}

func (m *RuleMatcher) resolveName(name string) *config.Proxy {
	s := m.currentSnapshot()
	if proxy, ok := s.proxies[name]; ok && proxy != nil {
		return proxy
	}
	group, ok := s.groups[name]
	if !ok || len(group.GetMembers()) == 0 {
		return nil
	}
	return group.NextWithVisited(make(map[string]bool))
}

func (m *RuleMatcher) resolving(req *config.AddrRequest) *config.AddrRequest {
	s := m.currentSnapshot()
	if len(s.resolvers) == 0 {
		util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolving: resolvers is nil, returning original")
		return req
	}
	util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolving: checking %d resolvers for %s:%d", len(s.resolvers), req.DstAddr, req.DstPort)
	for i, resolver := range s.resolvers {
		if !resolver.IsEnabled() {
			util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolver[%d] %s: disabled, skipping", i, resolver.Name)
			continue
		}
		if resolver.Proto != "" && req.Proto != "" && resolver.Proto != req.Proto {
			util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolver[%d] %s: proto mismatch (%s != %s), skipping", i, resolver.Name, resolver.Proto, req.Proto)
			continue
		}
		effectiveSrc := resolver.EffectiveSrcHost()
		if req.DstAddr != effectiveSrc {
			util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolver[%d] %s: src mismatch (req=%s != resolver=%s), skipping", i, resolver.Name, req.DstAddr, effectiveSrc)
			continue
		}
		// SrcPort == 0 means "match any port"; otherwise require exact match.
		if resolver.SrcPort != 0 && req.DstPort != resolver.SrcPort {
			util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolver[%d] %s: port mismatch (%d != %d), skipping", i, resolver.Name, req.DstPort, resolver.SrcPort)
			continue
		}
		// DstPort == 0 means "keep original port" (host-only rewrite).
		newPort := req.DstPort
		if resolver.DstPort != 0 {
			newPort = resolver.DstPort
		}
		util.LogModuleDebug("system", "[RESOLVE-DEBUG] resolver[%d] %s: MATCHED! rewriting %s:%d -> %s:%d", i, resolver.Name, req.DstAddr, req.DstPort, resolver.DstHost, newPort)
		return &config.AddrRequest{
			DstAddr: resolver.DstHost,
			DstPort: newPort,
			CmdType: req.CmdType,
			Proto:   req.Proto,
		}
	}
	util.LogModuleDebug("system", "[RESOLVE-DEBUG] no resolver matched, returning original request")
	return req
}

// ===== 全局缓存和 watcher 机制 =====

var (
	globalMatcher *RuleMatcher
	matcherMu     sync.RWMutex
	watcherID     int64 = -1
)

// GetMatcher 获取当前的 RuleMatcher
func GetMatcher() (*RuleMatcher, error) {
	// 快速路径：读锁获取当前 matcher
	matcherMu.RLock()
	m := globalMatcher
	matcherMu.RUnlock()

	if m != nil {
		return m, nil
	}

	// 慢路径：首次构建
	matcherMu.Lock()
	defer matcherMu.Unlock()

	// 双重检查
	if globalMatcher != nil {
		return globalMatcher, nil
	}

	m, err := BuildRuleMatcher()
	if err != nil {
		return nil, err
	}
	globalMatcher = m

	// 注册 watcher（只需一次）
	if watcherID < 0 {
		watcherID = Subscribe(nil, onConfigChange)
		util.LogModuleInfo("db", "registered RuleMatcher watcher (id=%d)", watcherID)
	}

	return globalMatcher, nil
}

// onConfigChange 处理 DB 变更事件，直接更新 Map
func onConfigChange(event ChangeEvent) {
	matcherMu.RLock()
	m := globalMatcher
	matcherMu.RUnlock()

	if m == nil {
		return
	}

	m.mu.Lock()
	defer func() { m.publishLocked(); m.mu.Unlock() }()

	bucket := string(event.Bucket)
	key := event.Key
	op := string(event.Op)

	switch bucket {
	case string(BucketProxies):
		if op == "delete" {
			delete(m.proxies, key)
			util.LogModuleInfo("db", "watch: removed proxy %s", key)
		} else {
			// Insert or update
			proxy, err := GetProxy(key)
			if err != nil || proxy == nil {
				util.LogModuleError("db", "watch: failed to load proxy %s: %v", key, err)
				return
			}
			m.proxies[key] = proxy
			util.LogModuleInfo("db", "watch: updated proxy %s", key)
		}
		// 代理变更不需要重建成员列表，因为 Members 是按需计算的。
		// 但 Next 指针必须重接：新副本 Next 为 nil，旧副本仍被其他代理引用。
		m.rewireNextChains()

	case string(BucketProxyGroups):
		if op == "delete" {
			delete(m.groups, key)
			util.LogModuleInfo("db", "watch: removed group %s", key)
		} else {
			group, err := GetProxyGroup(key)
			if err != nil || group == nil {
				util.LogModuleError("db", "watch: failed to load group %s: %v", key, err)
				return
			}
			// 注入查找回调（读快照，避免数据面与写路径并发访问 map）
			group.ResolveProxy = m.lookupProxy
			group.ResolveGroup = m.lookupGroup
			group.ResolveSubscription = m.lookupSubscription
			m.groups[key] = group
			util.LogModuleInfo("db", "watch: updated group %s", key)
		}
		// via 可引用组，组变化同样需重接 Next 链
		m.rewireNextChains()

	case string(BucketSubscriptions):
		if op == "delete" {
			delete(m.subscriptions, key)
			util.LogModuleInfo("db", "watch: removed subscription %s", key)
		} else {
			sub, err := GetSubscription(key)
			if err != nil || sub == nil {
				util.LogModuleError("db", "watch: failed to load subscription %s: %v", key, err)
				return
			}
			// 加载节点池
			nodes, err := GetSubscriptionNodes(key)
			if err == nil && nodes != nil {
				sub.ApplyOverridesTo(nodes)
				attachSubscriptionResolver(sub, nodes)
				sub.SubMu.Lock()
				sub.SubProxies = nodes
				sub.SubMu.Unlock()
			}
			m.subscriptions[key] = sub
			util.LogModuleInfo("db", "watch: updated subscription %s", key)
		}
		// 订阅变更不需要重建成员列表，因为 Members 是按需计算的

	case string(BucketSubscriptionNodes):
		// 节点池变更，更新订阅的 SubProxies
		if sub, ok := m.subscriptions[key]; ok {
			nodes, err := GetSubscriptionNodes(key)
			if err == nil && nodes != nil {
				sub.ApplyOverridesTo(nodes)
				attachSubscriptionResolver(sub, nodes)
				sub.SubMu.Lock()
				sub.SubProxies = nodes
				sub.SubMu.Unlock()
				util.LogModuleInfo("db", "watch: updated subscription nodes for %s", key)
			}
			// 订阅节点变更不需要重建成员列表，因为 Members 是按需计算的
		}

	case string(BucketMappings):
		if op == "delete" {
			delete(m.mappings, key)
			util.LogModuleInfo("db", "watch: removed mapping %s", key)
		} else {
			mapping, err := GetMapping(key)
			if err != nil || mapping == nil {
				util.LogModuleError("db", "watch: failed to load mapping %s: %v", key, err)
				return
			}
			m.mappings[key] = mapping
			util.LogModuleInfo("db", "watch: updated mapping %s", key)
		}

	case string(BucketResolvers):
		// resolver 增删改：与构建期同一套校验/预计算，原位替换（不重建
		// matcher，保留注入的动态 mapping 等运行时状态）。
		resolvers, err := ListResolvers()
		if err != nil {
			util.LogModuleError("db", "watch: failed to reload resolvers: %v", err)
			return
		}
		prepared, err := m.prepareResolvers(resolvers)
		if err != nil {
			util.LogModuleError("db", "watch: prepare resolvers failed: %v", err)
			return
		}
		m.resolvers = prepared
		util.LogModuleInfo("db", "watch: reloaded %d resolvers", len(prepared))

	case string(BucketRules):
		// 规则变更，重新加载所有规则
		ruleStrs, err := listRules()
		if err != nil {
			util.LogModuleError("db", "watch: failed to load rules: %v", err)
			return
		}
		var ruleErrs []error
		m.rules, ruleErrs = parseRules(ruleStrs)
		for _, e := range ruleErrs {
			util.LogModuleWarn("db", "skip invalid rule: %v", e)
		}
		m.buildMatchers()
		util.LogModuleInfo("db", "watch: updated rules (%d rules)", len(m.rules))
	}
}

// ===== 便捷接口 =====

// HasReverseAddress checks if any enabled proxy has the given reverse address.
func HasReverseAddress(addr string) bool {
	proxies, err := ListProxies()
	if err != nil {
		return false
	}
	for _, p := range proxies {
		if p.IsEnabled() && p.ReverseAddress == addr {
			return true
		}
	}
	return false
}

// ResolveMatch 从数据库实时匹配
func ResolveMatch(req *config.AddrRequest, mappingName string) (
	*config.AddrRequest, *config.Proxy, *config.MatchResult, error) {

	m, err := GetMatcher()
	if err != nil {
		return nil, nil, nil, err
	}

	return m.ResolveMatch(req, mappingName)
}

// attachSubscriptionResolver builds (when needed) and applies the
// subscription-scoped proxy-server resolver to a node pool. Matcher rebuilds
// pools straight from the DB, bypassing config.SetNodes, so without this every
// dial would fall back to OS DNS.
func attachSubscriptionResolver(sub *config.Subscription, nodes map[string]*config.Proxy) {
	config.EnsureSubscriptionResolver(sub)
	config.AttachResolverToNodes(nodes, sub.Resolver)
}
