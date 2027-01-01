// phaethon - L4 proxy forwarding tool
// Copyright (C) 2026 phaethon authors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"phaethon/admin"
	"phaethon/config"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/handler"
	"phaethon/identity"
	"phaethon/mesh"
	"phaethon/p2p"
	"phaethon/reverse"
	"phaethon/server"
	"phaethon/task"
	"phaethon/tun"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/tcpip"
	gvtcp "gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// Build info set via -ldflags at build time.
var (
	Version  = "dev"
	Platform = "" // e.g., "linux", "windows", "darwin"
	Arch     = "" // e.g., "amd64", "arm64"
)

// debugAPIEnabled enables the read-only /api/db browser and debug endpoints.
// Off by default; set by --enable-debug-api or PHAETHON_DEBUG_API=1.
var debugAPIEnabled bool

type activeResources struct {
	listeners          []net.Listener
	reverseServers     []*server.ReverseServer
	mappingListeners   map[string]net.Listener          // mapping name -> listener
	mappingReverse     map[string]*server.ReverseServer // mapping name -> reverse server
	healthStop         chan struct{}
	subscriptionStop   chan struct{}
	reverseClientStop  chan struct{}            // global stop for all reverse clients
	reverseClientStops map[string]chan struct{} // per-config stop channels
	reverseClientWG    sync.WaitGroup
	tunMgr             *tun.Manager
	netstack           *mesh.Netstack
	connHandler        *handler.ConnectionHandler
	meshMgr            *mesh.MeshManager
	stallMonitor       *mesh.StallMonitor
	adminServer        *admin.AdminServer
	once               sync.Once
}

func (r *activeResources) closeAll() {
	r.once.Do(func() {
		for _, ln := range r.listeners {
			ln.Close()
		}
		for _, rs := range r.reverseServers {
			rs.Close()
		}
		if r.healthStop != nil {
			close(r.healthStop)
		}
		if r.subscriptionStop != nil {
			close(r.subscriptionStop)
		}
		if r.reverseClientStop != nil {
			close(r.reverseClientStop)
			r.reverseClientWG.Wait()
		}
		if r.meshMgr != nil {
			r.meshMgr.Stop()
		}
		if r.tunMgr != nil {
			r.tunMgr.Stop()
		}
		if r.adminServer != nil {
			r.adminServer.Close()
		}
	})
}

// toggleTUN starts or stops the TUN device on the running stack.
// The gVisor netstack is always running; this only controls the TUN input source.
func toggleTUN(enable bool, res *activeResources) error {
	if res == nil {
		return fmt.Errorf("runtime not ready")
	}
	if res.tunMgr != nil {
		// Record intent before Start/Stop: the health loop consults it, so a
		// concurrent tick cannot re-enable a TUN the operator just disabled.
		res.tunMgr.SetDesiredTUNEnabled(enable)
	}
	if enable {
		if res.tunMgr == nil {
			return fmt.Errorf("stack not running")
		}
		if res.tunMgr.IsTUNRunning() {
			return nil
		}
		return res.tunMgr.StartTUN()
	}
	if res.tunMgr != nil {
		return res.tunMgr.StopTUN()
	}
	return nil
}

// buildTUNStatus returns the current TUN state for the admin API.
func buildTUNStatus(res *activeResources) map[string]interface{} {
	// Load TUN config directly from DB
	tunConfig, _ := db.GetTUNConfig()
	if res == nil || tunConfig == nil {
		return map[string]interface{}{
			"available":              tun.Available(),
			"enabled":                false,
			"bypassGateway":          false,
			"bypassGatewaySupported": tun.BypassGatewaySupported(),
			"dhcpEnabled":            false,
			"running":                false,
			"deviceName":    "",
			"routes": map[string]interface{}{
				"applied":           false,
				"tunIP":             "",
				"defaultIface":      "",
				"defaultIfaceIndex": 0,
				"originalGateway":   "",
				"exclusions":        []string{},
				"splitTunnels":      []string{},
			},
			"logs":       []string{},
			"stats":      tun.TUNStats{},
			"dhcpLeases": []tun.DHCPLease{},
		}
	}
	enabled := tunConfig.IsEnabled()
	bypassSupported := tun.BypassGatewaySupported()
	status := map[string]interface{}{
		"available":              tun.Available(),
		"enabled":                enabled,
		"bypassGateway":          tunConfig.IsBypassGateway() && bypassSupported,
		"bypassGatewaySupported": bypassSupported,
		"dhcpEnabled":            tunConfig.IsDHCPEnabled(),
		"dhcpStaticBindings": tunConfig.DHCPStaticBindings(),
		"running":            false,
		"deviceName":         "",
		"routes": map[string]interface{}{
			"applied":           false,
			"tunIP":             "",
			"defaultIface":      "",
			"defaultIfaceIndex": 0,
			"originalGateway":   "",
			"exclusions":        []string{},
			"splitTunnels":      []string{},
		},
		"logs":       []string{},
		"stats":      tun.TUNStats{},
		"dhcpLeases": []tun.DHCPLease{},
	}
	if res.tunMgr != nil {
		engine := res.tunMgr
		status["running"] = engine.IsTUNRunning()
		status["degraded"] = engine.TUNDegraded()
		status["lastError"] = engine.TUNLastError()
		status["routes"] = engine.RouteSnapshot()
		status["logs"] = engine.Logs()
		status["stats"] = engine.Stats()
		status["dhcpLeases"] = engine.DHCPLeaseSnapshot()
		if engine.IsTUNRunning() {
			status["deviceName"] = engine.TUNDeviceName()
		}
	} else {
		status["stats"] = tun.TUNStats{}
		status["dhcpLeases"] = []tun.DHCPLease{}
	}
	return status
}

var runCnt int

// dataDir is the unified runtime data directory (data/).
// All non-configuration persistent data (reverse-id, bindings, subscription cache)
// is stored here, separate from the static conf/ directory.
var dataDir = filepath.Join(".", "data")

func run(prev *activeResources) (*activeResources, error) {
	// Configure module log levels from environment variable
	// Example: PHAETHON_LOG_MODULES="route=info,ipip=info,linknic=info,gvisor=info,forward=info"
	if moduleConfig := os.Getenv("PHAETHON_LOG_MODULES"); moduleConfig != "" {
		util.ParseModuleLogLevels(moduleConfig)
		util.LogModuleInfo("system", "Module log levels configured: %s", moduleConfig)
	}

	// Preserve admin server across reloads so the web UI stays up
	// and receives the new config reference.
	var prevAdmin *admin.AdminServer
	if prev != nil {
		if p2p.GlobalP2PManager != nil {
			p2p.GlobalP2PManager.Stop()
		}
		prevAdmin = prev.adminServer
		prev.adminServer = nil // prevent Close() from shutting it down
		prev.closeAll()
	}

	// Refresh reverse registry
	reverse.Refresh()

	// Recreate control manager on every reload so dynamic resources
	// are re-injected. Old sessions/connections
	// are closed → reverse side detects disconnect and reconnects.
	if server.GlobalControlManager != nil {
		server.GlobalControlManager.CloseAll()
	}
	server.GlobalControlManager = server.NewControlManager(dataDir)
	util.LogModuleInfo("system", "ControlManager initialized")

	// Initialize P2P manager
	p2pCache, err := p2p.NewBinaryCache(dataDir)
	if err != nil {
		util.LogModuleInfo("system", "P2P cache init failed: %v", err)
	} else {
		if Platform == "" || Arch == "" {
			util.LogModuleError("system", " Platform and Arch must be set via -ldflags at build time")
		}
		if err := p2pCache.SeedOwnBinary(Version, Platform, Arch, p2p.DetectBuildTag()); err != nil {
			util.LogModuleInfo("system", "P2P seed own binary failed: %v", err)
		}
		// Bound the binary cache (5 versions per platform/arch, 1GiB total).
		p2pCache.Prune(5, 1<<30)
		p2p.CleanupBackup()
	}
	p2p.GlobalP2PManager = p2p.NewP2PManager("phaethon", Version, p2pCache)
	p2p.GlobalP2PManager.OnStatusChange = func() {
		db.BumpRuntimeVersion("p2p")
	}
	// Seed the topic so the version vector always carries "p2p" from startup;
	// pages then get their first runtime snapshot through the normal replay path.
	db.BumpRuntimeVersion("p2p")
	util.LogModuleInfo("system", "P2PManager initialized (version=%s, platform=%s/%s)", Version, Platform, Arch)

	// Inject v2 route lookup: mesh → p2p bridge to avoid circular import
	mesh.V2RouteLookup = func(proxyName string) (tcpip.NICID, *net.IPNet, uint16, bool) {
		return p2p.LookupProxyPeerRoute(proxyName)
	}

	// Initialize mesh overlay network (always enabled)
	// Load mesh config from database
	meshConfig, err := db.GetMeshConfig()
	if err != nil {
		// If bucket or key doesn't exist, use defaults
		if !errors.Is(err, db.ErrNotFound) && !strings.Contains(err.Error(), "不存在") {
			return nil, fmt.Errorf("load mesh config: %w", err)
		}
		util.LogModuleInfo("system", "Mesh: no config found (%v), using defaults", err)
		meshConfig = &config.MeshConfig{}
	} else if meshConfig == nil {
		meshConfig = &config.MeshConfig{}
		util.LogModuleInfo("system", "Mesh: no config found, using defaults")
	}
	// P2P links are protected by their carrier protocol (and the UDP leg
	// reuses that link's own proxy credential); there is no mesh-wide key.

	var meshMgr *mesh.MeshManager
	{
		// Set the overall mesh network range (e.g., 100.0.0.0/8)
		meshNetworkStr := meshConfig.GetNetwork()
		_, meshNetwork, err := net.ParseCIDR(meshNetworkStr)
		if err != nil {
			return nil, fmt.Errorf("mesh network invalid: %w", err)
		}
		if err := mesh.SetMeshCIDR(meshNetworkStr); err != nil {
			return nil, fmt.Errorf("mesh set network fail: %w", err)
		}

		// Determine subnet prefix length:
		// - If config has an explicit subnet, use its prefix length
		// - Otherwise, default to network_prefix + 8 (legacy auto-allocation)
		// The node subnet itself is free-form (arbitrary CIDR/prefix length,
		// not required to be inside the network pool).
		networkPrefixLen, _ := meshNetwork.Mask.Size()
		subnetPrefixLen := networkPrefixLen + 8
		if cfgSubnet := meshConfig.GetSubnet(); cfgSubnet != "" {
			if _, cfgNet, err := net.ParseCIDR(cfgSubnet); err == nil {
				subnetPrefixLen, _ = cfgNet.Mask.Size()
			}
		}

		// 身份强制模式门禁（设计 §10 步三）：required 且身份未部署 → 拒绝入网。
		if meshConfig.GetIdentityMode() == config.IdentityModeRequired && identity.Current() == nil {
			return nil, fmt.Errorf("identity-mode=required 但 identity/ 未部署：拒绝入网（先由部署机签发并推送节点身份）")
		}

		// nodeID 唯一来源是身份证书 CN（docs/plans/mesh-node-identity-pki-design.md §5）。
		// 身份未部署（optional 混跑期）时回落旧流程：config / 向导生成。
		meshConfigDirty := false
		if id := identity.Current(); id != nil {
			if meshConfig.NodeID != "" && meshConfig.NodeID != id.NodeID {
				util.LogModuleWarn("system", "residual config node-id %q ignored; identity cert CN %q is authoritative",
					meshConfig.NodeID, id.NodeID)
			}
			meshConfig.NodeID = id.NodeID
		} else if meshConfig.NodeID == "" {
			meshConfig.NodeID, err = mesh.GenerateNodeID()
			if err != nil {
				return nil, fmt.Errorf("mesh generate node id fail: %w", err)
			}
			util.LogModuleInfo("system", "Mesh: generated new nodeID: %s", meshConfig.NodeID)
			meshConfigDirty = true
		}

		// 授权策略是 mesh 子网的权威来源：config 为空时用 policy 条目；
		// 显式配置必须与策略一致（required 不一致拒绝启动）。无策略时保持
		// 旧流程（optional/未启用授权面）。
		res, rerr := mesh.ResolveOwnSubnet(meshConfig.NodeID, meshConfig.GetSubnet(), meshConfig.GetPolicyMode())
		if rerr != nil {
			return nil, fmt.Errorf("resolve mesh subnet from policy: %w", rerr)
		}
		if res.Subnet != meshConfig.GetSubnet() {
			meshConfig.Subnet = res.Subnet
			meshConfigDirty = true
			util.LogModuleInfo("system", "Mesh: subnet from policy epoch %d: %s", res.PolicyEpoch, res.Subnet)
		}

		// Auto-allocate subnet if still empty. Avoid every subnet already
		// assigned by the authorization policy (optional/legacy mode).
		if meshConfig.GetSubnet() == "" {
			meshConfig.Subnet, err = mesh.AllocateSubnet(meshNetwork, subnetPrefixLen, res.UsedSubnets)
			if err != nil {
				return nil, fmt.Errorf("mesh allocate subnet fail: %w", err)
			}
			util.LogModuleInfo("system", "Mesh: auto-allocated subnet: %s", meshConfig.Subnet)
			meshConfigDirty = true
		}
		if meshConfigDirty {
			if err := db.PutMeshConfig(meshConfig); err != nil {
				util.LogModuleWarn("system", " persist mesh config fail: %v", err)
			}
		}

		meshSubnetStr := meshConfig.GetSubnet()

		// Parse subnet and derive VIP
		_, meshSubnet, err := net.ParseCIDR(meshSubnetStr)
		if err != nil {
			return nil, fmt.Errorf("mesh subnet invalid: %w", err)
		}
		if err := mesh.ValidateNodeSubnet(meshSubnet); err != nil {
			return nil, err
		}
		vip := mesh.DeriveVIPFromSubnet(meshSubnet)

		util.LogModuleDebug("system", "[MESH-DEBUG] Before MeshManager creation: nodeID=%s subnet=%s vip=%s",
			meshConfig.NodeID, meshSubnetStr, vip)

		// Disabled route entries stay stored but must never reach the data
		// plane: start from the active (filtered) lists.
		domainSuffixes := meshConfig.ActiveDomainSuffixes()
		advertise := meshConfig.ActiveAdvertise()
		meshMgr = mesh.NewMeshManager(meshConfig.NodeID, vip, nil, meshSubnet, meshSubnetStr, domainSuffixes, advertise, meshNetwork, subnetPrefixLen)
		mesh.SetForwardingTrace(meshConfig.ForwardingTrace)
		util.LogModuleDebug("system", "[MESH-DEBUG] ForwardingTrace config=%v enabled=%v", meshConfig.ForwardingTrace, mesh.ForwardingTraceEnabled())
		meshMgr.SetDataDir(dataDir)
		// 身份模式接线（设计 §10）：required 切换未验签 LSA 门控，可由 admin 热改。
		meshMgr.SetIdentityRequired(meshConfig.GetIdentityMode() == config.IdentityModeRequired)
		// 授权策略模式（设计 §8.1）：optional 下已有策略即执行；required 失败关闭。
		meshMgr.SetPolicyRequired(meshConfig.GetPolicyMode() == config.PolicyModeRequired)
		config.SetP2PIdentityOptionalDefault(meshConfig.GetP2PIdentityOptionalDefault())
		// gossip v2 G2：LSDB 兜底周期接线（TTL 由 lsaTTL() 联动）。
		meshMgr.SetGossipInterval(meshConfig.GetGossipInterval())
		meshMgr.SetTCPKeepalive(meshConfig.TCPKeepalive)
		config.SetHTunnel(meshConfig.HTunnel)

		// Set static IPIP routes
		staticRoutes := meshConfig.StaticRoutes
		staticDomainSuffixes := meshConfig.GetStaticDomainSuffixes()
		meshMgr.SetStaticRoutes(staticRoutes, staticDomainSuffixes)

		mesh.GlobalMeshManager = meshMgr
		p2p.GlobalP2PManager.SetMeshInfo(meshConfig.NodeID, vip.String())
		p2p.GlobalP2PManager.SetMeshHandler(meshMgr)
		util.LogModuleInfo("system", "Mesh enabled: nodeID=%s vip=%s subnet=%s network=%s subnetPrefix=/%d domainSuffixes=%v advertise=%v", meshConfig.NodeID, vip, meshSubnetStr, meshNetworkStr, subnetPrefixLen, domainSuffixes, advertise)

		// node-id is guaranteed present and persisted at this point; reverse
		// clients read it from here on (ordering invariant).
		_ = loadInstanceReverseID()
	}

	// Start TUN engine BEFORE P2P peers so mesh has its TUN reference
	// ready when P2P receives the first mesh frames.
	res := &activeResources{
		mappingListeners:   make(map[string]net.Listener),
		mappingReverse:     make(map[string]*server.ReverseServer),
		reverseClientStops: make(map[string]chan struct{}),
	}
	tunMgr, netstack, connHandler, engineErr := startEngine(meshMgr, meshConfig, nil)
	if engineErr != nil {
		util.LogModuleError("system", "[STARTUP] engine init failed: %v; exiting so the watchdog retries", engineErr)
		os.Exit(1)
	}
	res.tunMgr, res.netstack, res.connHandler = tunMgr, netstack, connHandler
	util.LogModuleInfo("system", "[STARTUP] startEngine returned: tunMgr=%v netstack=%v handler=%v meshMgr=%v", res.tunMgr != nil, res.netstack != nil, res.connHandler != nil, meshMgr != nil)
	if res.tunMgr != nil {
		res.meshMgr = meshMgr
	}
	// Stall monitor: passive data-plane health watcher + automatic forensic
	// dump (docs/tasks/mesh-data-plane-stall-tasks.md 路径2). Purely
	// observational — never touches business locks or data paths.
	if res.meshMgr != nil && res.netstack != nil && res.tunMgr != nil {
		res.stallMonitor = mesh.NewStallMonitor(res.meshMgr, res.netstack, func() uint64 {
			return res.tunMgr.Stats().ReadPackets
		}, Version, filepath.Join(dataDir, "logs"))
		res.stallMonitor.Start()
	}

	// Load proxies from database for P2P
	proxies, err := db.ListProxies()
	if err != nil {
		util.LogModuleWarn("main", "load proxies for P2P fail: %v", err)
		proxies = nil
	}

	// Load proxy groups from database (health checks use the matcher's wired table instead)
	if _, err := db.ListProxyGroups(); err != nil {
		util.LogModuleWarn("main", "load proxy groups fail: %v", err)
	}

	// Start P2P peers:
	// Mesh is always enabled, so ALL compatible proxies (SOCKS5/Trojan/HTunnel) with P2P enabled get P2P automatically
	util.LogModuleInfo("main", "Starting P2P peers, total proxies: %d", len(proxies))
	for _, proxy := range proxies {
		util.LogModuleInfo("main", "Checking proxy %s (type=%s, enabled=%v, p2p=%v)", proxy.Name, proxy.Type, proxy.IsEnabled(), proxy.IsP2P())
		if !proxy.IsEnabled() {
			continue
		}
		isCompatible := config.IsP2PCompatibleType(proxy.Type)
		if !isCompatible {
			continue
		}
		if !proxy.IsP2P() {
			util.LogModuleInfo("main", "Skipping P2P for proxy %s (p2p disabled)", proxy.Name)
			continue
		}
		util.LogModuleInfo("main", "Starting P2P peer for proxy %s (type=%s)", proxy.Name, proxy.Type)
		go p2p.GlobalP2PManager.StartPeer(proxy)
	}

	// Subscription nodes are peers too, but they have no proxy record for the
	// watcher above. Reconcile them from the stored subscription pools.
	go reconcileSubscriptionPeers()

	// Load mappings from database
	mappings, err := db.ListMappings()
	if err != nil {
		util.LogModuleWarn("main", "load mappings fail: %v", err)
		mappings = nil
	}

	// Group trojan mappings by port for SNI routing (non-reverse only)
	trojanPortGroups := make(map[int][]*config.Mapping)
	var otherMappings []*config.Mapping

	for _, m := range mappings {
		if !m.IsEnabled() {
			continue
		}
		if m.Type == "trojan" && m.ReverseAddress == "" {
			trojanPortGroups[m.Port] = append(trojanPortGroups[m.Port], m)
		} else {
			otherMappings = append(otherMappings, m)
		}
	}

	// 1. Start trojan port groups (SNI routing)
	for port, trojanMappings := range trojanPortGroups {
		if len(trojanMappings) == 1 && trojanMappings[0].Sni == "" {
			// Single trojan, no SNI
			m := trojanMappings[0]
			util.LogModuleInfo("system", "Binding mapping: %+v", m)
			ln, err := server.StartTrojan(m)
			if err != nil {
				util.LogModuleError("system", " bind trojan fail: %v", err)
				continue
			}
			res.listeners = append(res.listeners, ln)
		} else {
			// Multiple trojans on same port, use SNI routing
			for _, m := range trojanMappings {
				util.LogModuleInfo("system", "Binding mapping(SNI): %+v", m)
			}
			ln, err := server.StartTrojanSNI(trojanMappings, port)
			if err != nil {
				util.LogModuleError("system", " bind trojan-sni fail: %v", err)
				continue
			}
			res.listeners = append(res.listeners, ln)
		}
	}

	// 2. Start other mappings
	for _, m := range otherMappings {
		util.LogModuleInfo("system", "Binding mapping: %+v", m)

		if m.ReverseAddress != "" {
			// This mapping uses reverse outbound connections instead of TCP listener
			rs, err := startReverseBinding(m)
			if err != nil {
				util.LogModuleError("system", " bind reverse fail: %v", err)
				continue
			}
			res.reverseServers = append(res.reverseServers, rs)
			res.mappingReverse[m.Name] = rs
			continue
		}

		ln, err := server.StartListener(m)
		if err != nil {
			util.LogModuleError("system", " bind %s fail: %v", m.Type, err)
			continue
		}
		res.listeners = append(res.listeners, ln)
		res.mappingListeners[m.Name] = ln
	}

	runCnt++
	util.LogModuleInfo("system", "------------------------started ok %d------------------------", runCnt)

	// Load admin config from database
	adminConfig, err := db.GetAdminConfig()
	if err != nil {
		util.LogModuleWarn("system", "load admin config fail: %v", err)
		adminConfig = nil
	}

	// Load reverse configs from database
	reverseConfigs, err := db.ListReverseConfigs()
	if err != nil {
		util.LogModuleWarn("system", "load reverse configs fail: %v", err)
		reverseConfigs = nil
	}

	// Load subscriptions from database
	subscriptions, err := db.ListSubscriptions()
	if err != nil {
		util.LogModuleWarn("system", "load subscriptions fail: %v", err)
		subscriptions = nil
	}
	// Restore the provider nameservers before any proxy dial can happen.
	applySubscriptionResolvers(subscriptions)

	// Start health check for best groups
	res.healthStop = startHealthChecks()

	// Start subscription refresh
	res.subscriptionStop = startSubscriptionRefresh(subscriptions)

	// Start web admin panel (if configured)
	util.LogModuleInfo("system", "Admin check: Admin=%v, Enabled=%v, prevAdmin=%v",
		adminConfig != nil,
		func() bool {
			if adminConfig != nil {
				return adminConfig.Enabled
			}
			return false
		}(),
		prevAdmin != nil)
	if adminConfig != nil && adminConfig.Enabled {
		if prevAdmin != nil {
			// Reuse existing admin server
			util.LogModuleInfo("system", "Reusing existing admin server")
			res.adminServer = prevAdmin
		} else {
			util.LogModuleInfo("system", "Creating new admin server")
			res.adminServer = admin.NewAdminServer(adminConfig)
			util.LogModuleInfo("system", "Calling admin server Start()")
			if err := res.adminServer.Start(); err != nil {
				return nil, fmt.Errorf("admin server start fail: %w", err)
			}
			util.LogModuleInfo("system", "Admin server Start() completed")
			// 节点任务编排（设计 docs/plans/node-task-orchestration-design.md）：
			// 注册内置 handler、注入控制台通道、启动调度器。仅本进程首次创建 admin 时接线。
			res.adminServer.SetConsoleMesh(meshMgr)
			if meshMgr != nil {
				res.adminServer.SetRosterAuthorizer(meshMgr.PeerAuthorized)
			}
			if err := res.adminServer.RegisterTaskHandlers(); err != nil {
				util.LogModuleError("system", "task handler register fail: %v", err)
			} else if task.Default() == nil {
				task.SetDefaultScheduler(task.NewScheduler(task.SchedulerConfig{
					PeerTaskState: func(nodeID, taskID string) (string, error) {
						return res.adminServer.QueryPeerTaskState(nodeID, taskID)
					},
				}))
				task.Default().Start()
				util.LogModuleInfo("system", "task scheduler started")
			}
		}
		// Debug endpoints are off unless explicitly enabled at startup.
		res.adminServer.SetDebugAPIEnabled(debugAPIEnabled)
		// Inject admin handler into connection handler for direct connection handling
		if res.connHandler != nil {
			res.connHandler.SetAdminHandler(res.adminServer)
			util.LogModuleInfo("system", "Admin handler injected into ConnectionHandler for direct connection handling")
		}
		// Built-in SSH service: nodeID.phn:22 → SSH over netstack (no OS listener).
		// Management plane is the admin page, so SSH rides on admin being enabled.
		sshServer, err := server.NewSSHServer()
		if err != nil {
			util.LogModuleWarn("system", "SSH server init fail: %v", err)
		} else {
			util.LogModuleInfo("system", "Built-in SSH service ready (nodeID.phn:22, host key fp=%s)", sshServer.HostKeyFingerprint())
			if res.connHandler != nil {
				res.connHandler.SetSSHHandler(sshServer)
			}
		}
	}

	// Start reverse clients for all enabled reverse configs. A single stop channel
	// broadcasts shutdown to every goroutine; the WaitGroup waits for all of them.
	res.reverseClientStop = make(chan struct{})
	for _, rc := range reverseConfigs {
		if rc == nil || !rc.Enabled {
			continue
		}
		configStop := make(chan struct{})
		res.reverseClientStops[rc.Name] = configStop
		res.reverseClientWG.Add(1)
		go func(rc *config.ReverseConfig) {
			defer res.reverseClientWG.Done()
			startReverseClient(rc, configStop, res.reverseClientStop)
		}(rc)
	}

	return res, nil
}

// startReverseBinding starts a mapping using outbound reverse connections.
// It delegates to server.StartReverseMapping which handles all protocol types.
func startReverseBinding(m *config.Mapping) (*server.ReverseServer, error) {
	return server.StartReverseMapping(m)
}

// loadSubscriptionCaches loads subscription node pools from database
func loadSubscriptionCaches() {
	subscriptions, err := db.ListSubscriptions()
	if err != nil {
		util.LogModuleWarn("system", "load subscriptions for cache fail: %v", err)
		return
	}

	proxyGroups, err := db.ListProxyGroups()
	if err != nil {
		util.LogModuleWarn("system", "load proxy groups for cache fail: %v", err)
		return
	}

	for _, sub := range subscriptions {
		if !sub.IsEnabled() || sub.URL == "" {
			continue
		}
		// Load from database instead of file cache
		proxiesMap, err := db.GetSubscriptionNodes(sub.Name)
		if sub.DNS != nil {
			applySubscriptionResolvers([]*config.Subscription{sub})
		}
		if err != nil {
			util.LogModuleInfo("system", "subscription %s db load failed: %v", sub.Name, err)
			continue
		}
		if proxiesMap == nil {
			continue
		}
		// Convert map to slice
		proxies := make([]*config.Proxy, 0, len(proxiesMap))
		for _, p := range proxiesMap {
			proxies = append(proxies, p)
		}
		sub.SetNodes(proxies)
		for _, g := range proxyGroups {
			if !g.IsEnabled() || g.Subscription != sub.Name {
				continue
			}
			// Members 是按需计算的，不需要预构建
			util.LogModuleInfo("system", "group %s (sub=%s): loaded %d nodes from db, members %d", g.Name, sub.Name, len(sub.SubProxies), len(g.GetMembers()))
		}
	}
}

// Subscription peers reuse the node name: v2 route lookup and mesh link naming
// resolve peers by proxy.Name, so a synthetic name would never match the proxy
// the dialer selected. Ownership is tracked in memory instead of by name.
var (
	subscriptionPeerMu    sync.Mutex
	subscriptionPeerOwned = make(map[string]bool)
)

// proxyEndpointKey identifies a dial target so a subscription node already
// carried by a local proxy (or an earlier subscription) is not started twice.
func proxyEndpointKey(p *config.Proxy) string {
	if p == nil || p.Server == "" {
		return ""
	}
	return strings.ToLower(p.Type + "|" + p.Server + "|" + strconv.Itoa(p.Port) + "|" + p.Password + "|" + p.Sni)
}

// desiredSubscriptionPeers builds the peer set for every enabled subscription,
// keyed by the node name the matcher/dialer will use. localNames reports which
// names are already owned by an enabled P2P local proxy, so a subscription node
// can never steal that identity.
func desiredSubscriptionPeers() (desired map[string]*config.Proxy, localNames map[string]bool) {
	desired = make(map[string]*config.Proxy)
	localNames = make(map[string]bool)
	seen := make(map[string]bool)

	// Local proxies win an endpoint: their lifecycle belongs to the user and
	// the proxy watcher, so a subscription node to the same target must not
	// open a second P2P session.
	if locals, err := db.ListProxies(); err == nil {
		for _, p := range locals {
			if p == nil || !p.IsEnabled() || !p.IsP2P() {
				continue
			}
			if p.Name != "" {
				localNames[p.Name] = true
			}
			if k := proxyEndpointKey(p); k != "" {
				seen[k] = true
			}
		}
	}

	subs, err := db.ListSubscriptions()
	if err != nil {
		util.LogModuleWarn("system", "[P2P] list subscriptions for peers failed: %v", err)
		return desired, localNames
	}
	for _, sub := range subs {
		if sub == nil || !sub.IsEnabled() {
			continue
		}
		nodes, err := db.GetSubscriptionNodes(sub.Name)
		if err != nil || len(nodes) == 0 {
			continue
		}
		list := make([]*config.Proxy, 0, len(nodes))
		for _, p := range nodes {
			list = append(list, p)
		}
		// SetNodes applies local overrides (including a forced p2p switch) and
		// keeps the node name that the matcher/dialer resolves.
		sub.SetNodes(list)
		for name, p := range sub.SubProxies {
			if p == nil || name == "" || !p.IsEnabled() || !p.IsP2P() {
				continue
			}
			if localNames[name] {
				continue
			}
			key := proxyEndpointKey(p)
			if key != "" && seen[key] {
				continue
			}
			if key != "" {
				seen[key] = true
			}
			cp := *p
			desired[name] = &cp
		}
	}
	return desired, localNames
}

// reconcileSubscriptionPeers converges running peers to the desired set. It is
// serialized because startup, subscription writes and proxy writes can all
// trigger it.
func reconcileSubscriptionPeers() {
	mgr := p2p.GlobalP2PManager
	if mgr == nil {
		return
	}
	subscriptionPeerMu.Lock()
	defer subscriptionPeerMu.Unlock()

	desired, localNames := desiredSubscriptionPeers()
	active := mgr.ActivePeerProxyNames()

	for name := range active {
		if !subscriptionPeerOwned[name] {
			continue
		}
		_, wanted := desired[name]
		if wanted && !localNames[name] {
			continue
		}
		util.LogModuleInfo("main", "[P2P] stopping subscription peer %s (no longer desired)", name)
		mgr.StopPeerByProxyName(name)
		delete(subscriptionPeerOwned, name)
	}
	for name, proxy := range desired {
		if localNames[name] {
			continue
		}
		if !active[name] {
			util.LogModuleInfo("main", "[P2P] starting subscription peer %s", name)
			subscriptionPeerOwned[name] = true
			go mgr.StartPeer(proxy)
			continue
		}
		if !subscriptionPeerOwned[name] {
			// A local proxy already owns this name; local config wins.
			continue
		}
		if running := mgr.GetPeerProxy(name); running != nil && running.SameP2PSession(proxy) {
			continue
		}
		util.LogModuleInfo("main", "[P2P] restarting subscription peer %s due to config change", name)
		mgr.RestartPeer(proxy)
	}
}

// loadUDPPortRange loads UDP port range config and applies to dialer
func loadUDPPortRange() {
	udpPortRange, err := db.GetUDPPortRange()
	if err != nil {
		// 未配置 = 用 OS 默认端口分配（dialer 0 值语义），同 TCP 侧静默跳过
		if !errors.Is(err, db.ErrNotFound) {
			util.LogModuleWarn("system", "load UDP port range fail: %v", err)
		}
		return
	}
	if udpPortRange != "" {
		parts := strings.SplitN(udpPortRange, "-", 2)
		if len(parts) == 2 {
			min, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
			max, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
			dialer.SetUDPPortRange(min, max)
			util.LogModuleInfo("system", "UDP port range: %d-%d", min, max)
		}
	}
}

// loadInstanceReverseID returns the instance-level ReverseID (node-id),
// which lives in the mesh config. Mesh init guarantees it exists and is
// persisted before this is called.
func loadInstanceReverseID() string {
	id, err := reverse.GetReverseID()
	if err != nil {
		util.LogModuleError("system", "[REVERSE] load instance reverse-id fail: %v", err)
		return ""
	}
	util.LogModuleInfo("system", "[REVERSE] instance reverse-id loaded: %s (length=%d)", id, len(id))
	return id
}

// assignSeqToReverseConfigs assigns the next unused integer starting from start+1
// to any config with Seq <= 0, preserving already-used numbers.
func assignSeqToReverseConfigs(configs []*config.ReverseConfig, start int) {
	used := make(map[int]bool)
	for _, rc := range configs {
		if rc != nil && rc.Seq > 0 {
			used[rc.Seq] = true
		}
	}
	next := start + 1
	for _, rc := range configs {
		if rc == nil || rc.Seq > 0 {
			continue
		}
		for used[next] {
			next++
		}
		rc.Seq = next
		used[next] = true
		next++
	}
}

func main() {
	// `phaethon onboard` is a one-shot CLI action, not a service process: it
	// must not spawn a watchdog/worker while the node is not yet onboarded.
	if len(os.Args) > 1 && os.Args[1] == "onboard" {
		os.Exit(runOnboard(os.Args[2:]))
	}

	// Handle --version before anything else: a CLI version query must not
	// spawn a watchdog or worker process (also used by admin package probe).
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("version=%s platform=%s arch=%s\n", Version, Platform, Arch)
		return
	}

	// Dedicated swap helper launched by the previous watchdog on platforms
	// where the stable executable is mapped (Windows). It is a short-lived
	// file-swap + handoff process, not a service.
	if os.Getenv(updaterEnvFlag) == "1" {
		os.Exit(runUpgradeUpdaterMain())
	}

	// The matcher rebuilds subscription pools from the DB (bypassing
	// config.SetNodes), so the resolver factory must be wired before any
	// subscription is materialized.
	config.SetSubscriptionResolverFactory(func(d *config.ClashDNS) config.ProxyResolver {
		return dialer.NewProxyResolver(d.ProxyServerNameservers(), d.DefaultNameserver)
	})

	// Keep the node reachable: no-op outside Windows, suppresses idle sleep
	// (Modern Standby) on Windows while the process runs.
	releaseAwake := keepAwake()
	defer releaseAwake()

	// Adaptive cwnd BDP gain: the gVisor fork defaults to the conservative 4x
	// (lossy / reordering carriers regress at 16x). Nodes whose mesh carrier is
	// clean and low-reorder (e.g. the direct UDP leg) opt in explicitly.
	if v, err := strconv.ParseUint(os.Getenv("PHAETHON_CWND_BDP_GAIN"), 10, 64); err == nil && v > 0 {
		gvtcp.SetCwndBDPGain(v)
	}

	// If PHAETHON_WORKER is not set, this process is the watchdog.
	// The watchdog spawns the actual server as a child and monitors it.
	if os.Getenv("PHAETHON_WORKER") == "" {
		runWatchdogMode()
		os.Exit(0)
	}

	// 本进程是 worker：让 watchdog 意外死亡时自动收到 SIGTERM，
	// 避免留下抢端口/抢 DB 的孤儿进程（Linux 生效，其他平台空实现）。
	enableParentDeathSignal()

	// Start heartbeats now, not after ready. The stdout pipe is also the
	// parent-death detector: a watchdog that dies during this worker's long
	// initialization must not leave the worker running unsupervised and holding
	// the instance lock until it finishes starting.
	startWorkerHeartbeat()

	// Extract Java-style -Dkey=value arguments up front so they do not confuse
	// the standard flag parser, while remaining available via util.JavaProp().
	os.Args = util.SetJavaProps(os.Args)

	// Parse command-line flags early so they can override config values.
	// ADMIN_PORT environment variable is also supported for container/script
	// deployments where a flag is less convenient.
	var adminPortFlag string
	var takeoverFlag bool
	flag.StringVar(&adminPortFlag, "admin-port", "", "Override the admin panel port (e.g. 39999). Also reads ADMIN_PORT env var.")
	flag.BoolVar(&takeoverFlag, "takeover", false, "Terminate the live instance that owns this data directory (SIGTERM, wait for lock release) before starting. Linux/macOS only.")
	flag.BoolVar(&debugAPIEnabled, "enable-debug-api", false, "Enable the read-only /api/db browser and debug endpoints (pprof/stall dump). Also reads PHAETHON_DEBUG_API=1.")
	flag.Parse()
	if os.Getenv("PHAETHON_DEBUG_API") == "1" {
		debugAPIEnabled = true
	}

	// Honor ADMIN_PORT env var or -Dadmin.port=xxx when the command-line flag
	// is not provided.
	adminPort := adminPortFlag
	if adminPort == "" {
		adminPort = os.Getenv("ADMIN_PORT")
	}
	if adminPort == "" {
		adminPort = util.JavaProp("admin.port")
	}

	util.LogModuleInfo("system", "")
	util.LogModuleInfo("system", "service %s", Version)
	util.LogModuleInfo("system", "------------------------我是分隔符------------------------~~~")

	// Determine working directory for config loading.
	workDir, err := os.Getwd()
	if err != nil {
		workDir = "."
	}

	util.LogModuleInfo("system", "Working directory: %s", workDir)
	util.LogModuleInfo("system", "------------------------starting------------------------")

	// Load node identity（identity/ 三文件，证书 CN 即 nodeID 唯一来源）。
	// optional 阶段：缺失不阻断启动，回落旧流程；存在但无效仅告警。
	if id, err := identity.Load(identity.Dir(workDir)); err == nil {
		identity.SetCurrent(id)
		util.LogModuleInfo("system", "Node identity loaded: nodeID=%s (cert CN)", id.NodeID)
	} else if errors.Is(err, identity.ErrNotDeployed) {
		util.LogModuleInfo("system", "identity/ not deployed (optional mode); nodeID falls back to config/wizard")
	} else {
		util.LogModuleWarn("system", "identity/ invalid, ignoring: %v", err)
	}

	// Initialize database
	// Database should be in data/ directory alongside logs, certs, cache, etc.
	dataDir := filepath.Join(workDir, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		util.LogModuleError("system", " 创建 data 目录失败: %v", err)
		fmt.Fprintf(os.Stderr, "创建 data 目录失败: %v\n", err)
		os.Exit(1)
	}
	// Single-instance guard: only one worker may own a data directory. Taking
	// the lock before the database means a second instance exits cleanly with
	// instanceConflictExitCode instead of fighting over the bolt lock, the TUN
	// device or the system routes. Residual cleanup is only performed by the
	// lock holder, so nothing is ever deleted on behalf of a live instance.
	releaseInstanceLock, lockErr := acquireInstanceLock(dataDir)
	if lockErr != nil && takeoverFlag {
		util.LogModuleWarn("system", "--takeover: terminating the instance holding %s: %v", dataDir, lockErr)
		if terr := takeoverInstanceLock(dataDir); terr != nil {
			util.LogModuleError("system", "--takeover failed: %v", terr)
			fmt.Fprintf(os.Stderr, "--takeover failed: %v\n", terr)
			os.Exit(instanceConflictExitCode)
		}
		releaseInstanceLock, lockErr = acquireInstanceLock(dataDir)
	}
	if lockErr != nil {
		util.LogModuleError("system", "another service instance is already running: %v", lockErr)
		fmt.Fprintf(os.Stderr, "another service instance is already running: %v\n", lockErr)
		os.Exit(instanceConflictExitCode)
	}
	defer releaseInstanceLock()

	dbPath := filepath.Join(dataDir, util.AppFileBase()+".db")

	// Open database
	if err := db.Init(dbPath); err != nil {
		util.LogModuleError("system", " 初始化数据库失败: %v", err)
		fmt.Fprintf(os.Stderr, "初始化数据库失败: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// 首次携带数据库密钥启动：把存量明文敏感字段重写为密文并压缩清除
	// 旧明文页残留（docs/plans/db-field-encryption-design.md）。
	if err := db.EnsureEncryptedAtRest(); err != nil {
		util.LogModuleError("system", " 数据库字段加密迁移失败: %v", err)
		fmt.Fprintf(os.Stderr, "数据库字段加密迁移失败: %v\n", err)
		os.Exit(1)
	}

	// Sensitive-at-rest check: the DB and legacy config may contain proxy
	// private keys/passwords. The data directory is the boundary; do not leave
	// these files group/world readable on Unix. Windows ACLs are deployment-side.
	hardenPrivateFile(dbPath)
	for _, cfgPath := range []string{
		filepath.Join(workDir, "config.yaml"),
		filepath.Join(dataDir, "config.yaml"),
	} {
		if _, err := os.Stat(cfgPath); err == nil {
			hardenPrivateFile(cfgPath)
		}
	}

	// Initialize automatic version notification based on bucket changes
	db.InitVersionNotifier()

	// Setup rotating log file (10MB max) before init so first-run actions are persisted
	logPath := filepath.Join(dataDir, "logs", util.AppFileBase()+".log")
	_ = os.MkdirAll(filepath.Join(dataDir, "logs"), 0755)
	if err := util.SetupLogFile(logPath, 1024); err != nil {
		util.LogModuleError("system", "setup log file failed, logging to stderr only: %v", err)
		fmt.Fprintf(os.Stderr, "FATAL-ISH: cannot open %s: %v (logs will NOT be persisted)\n", logPath, err)
	} else {
		util.LogModuleInfo("system", "Log file: %s (max 1024MB, rotates to .old)", logPath)
	}

	// First run is defined by empty config buckets (not by db file existence),
	// so an interrupted init or a pre-created empty db file still enters init.
	empty, err := db.IsEmptyConfig()
	if err != nil {
		util.LogModuleError("system", "inspect db config fail: %v", err)
		fmt.Fprintf(os.Stderr, "FATAL: cannot inspect db config: %v\n", err)
		os.Exit(1)
	}
	if empty {
		// First-run setup is owned by the supervisor (prepareFirstRun): this
		// process's stdout is the watchdog's line-oriented protocol pipe, so a
		// prompt without a trailing newline would never reach the console.
		// Reaching this point with an empty config means the supervisor could
		// not run setup; fall back to secure defaults instead of pretending the
		// wizard was answered.
		util.LogModuleWarn("system", "首次启动：配置为空但启动期初始化未完成，使用默认配置初始化")
		if err := db.InitDefault(); err != nil {
			util.LogModuleError("system", " 默认初始化失败: %v", err)
			fmt.Fprintf(os.Stderr, "默认初始化失败: %v\n", err)
			os.Exit(1)
		}
		if err := ensureInitialAdminPassword(dataDir); err != nil {
			util.LogModuleError("system", "生成初始 admin 密码失败: %v", err)
		}
		util.LogModuleWarn("system", "默认初始化完成：Admin 监听 0.0.0.0:39999，认证已强制开启；初始凭据见 data/state/initial-admin-password，首次登录后请立即修改")
	} else {
		util.LogModuleInfo("system", "数据库已加载: %s", dbPath)
	}

	// Apply -admin-port / ADMIN_PORT override if provided
	if adminPort != "" {
		adminConfig, err := db.GetAdminConfig()
		if err != nil {
			util.LogModuleWarn("system", " load admin config fail: %v", err)
			adminConfig = nil
		}
		if adminConfig == nil {
			adminConfig = &config.AdminConfig{Enabled: true}
		}
		// Preserve host, replace port
		host := "127.0.0.1"
		if adminConfig.Addr != "" {
			if h, _, err := net.SplitHostPort(adminConfig.Addr); err == nil && h != "" {
				host = h
			}
		}
		adminConfig.Addr = net.JoinHostPort(host, adminPort)
		adminConfig.Enabled = true
		if err := db.PutAdminConfig(adminConfig); err != nil {
			util.LogModuleWarn("system", " save admin config fail: %v", err)
		}
		util.LogModuleInfo("system", "[STARTUP] admin port overridden to %s", adminConfig.Addr)
	}

	// First start: import the onboarding bundle's default subscriptions
	// (identity/subscription.json). Local subscriptions always win.
	if err := db.ImportBootstrapSubscriptions(identity.Dir(workDir)); err != nil {
		util.LogModuleWarn("system", "import default subscriptions from identity/ fail: %v", err)
	}

	// Load subscription caches and configure UDP port range
	loadSubscriptionCaches()
	loadUDPPortRange()

	// Start with loaded config
	var resources *activeResources
	startupStart := time.Now()
	util.LogModuleDebug("main", "Config load took %v", time.Since(startupStart))
	resources, err = run(resources)
	if err != nil {
		if strings.Contains(err.Error(), "admin server start fail") {
			adminAddr := "unknown"
			if adminConfig, err := db.GetAdminConfig(); err == nil && adminConfig != nil {
				adminAddr = adminConfig.Addr
			}
			fmt.Fprintf(os.Stderr, "\nAdmin server failed to start on %s\n", adminAddr)
			fmt.Fprintf(os.Stderr, "Working directory: %s\n", workDir)
			fmt.Fprintf(os.Stderr, "\n管理面板启动失败，地址: %s\n", adminAddr)
			fmt.Fprintf(os.Stderr, "工作目录: %s\n", workDir)
			fmt.Fprintf(os.Stderr, "\nPress Enter to exit... / 按回车键退出...")
			bufio.NewReader(os.Stdin).ReadString('\n')
			os.Exit(1)
		}
		_ = writeStartupError(err)
		util.Logger.Fatalf("startup failed: %v", err)
	}
	util.LogModuleDebug("main", "Total startup took %v", time.Since(startupStart))

	// Wire up admin callbacks
	util.LogModuleInfo("main", "[ADMIN] About to wire admin callbacks, resources=%v, adminServer=%v", resources != nil, resources != nil && resources.adminServer != nil)
	if resources != nil && resources.adminServer != nil {
		util.LogModuleInfo("main", "[ADMIN] Calling wireAdminCallbacks")
		wireAdminCallbacks(resources)
		resources.adminServer.OnTUNToggle = func(enable bool) error {
			return toggleTUN(enable, resources)
		}
		resources.adminServer.GetTUNStatus = func() map[string]interface{} {
			return buildTUNStatus(resources)
		}
		resources.adminServer.OnDHCPStaticBindingsUpdate = func(bindings []config.DHCPStaticBinding) {
			if resources.tunMgr != nil {
				resources.tunMgr.UpdateDHCPStaticBindings(bindings)
			}
		}
		resources.adminServer.OnRestart = func() {
			util.LogModuleInfo("main", "restart requested via admin API, exiting for watchdog restart...")
			os.Exit(0)
		}
	}

	// Signal the watchdog that the server is fully initialized. Heartbeats were
	// already started at worker startup (see startWorkerHeartbeat in main).
	if os.Getenv("PHAETHON_WORKER") != "" {
		emitProtocolMsg(map[string]interface{}{"ready": true, "version": Version})
	}
	watchAndRun(resources)
}

// openReverseWizardURL opens the admin reverse wizard page in the user's default browser.
func openReverseWizardURL(adminServer *admin.AdminServer) {
	addr := adminServer.ListenAddr()
	if addr == "" {
		addr = "127.0.0.1:39999"
	}

	// Parse host:port, replacing unspecified addresses with 127.0.0.1 so the
	// browser opens a usable URL instead of [::] or an IPv6 wildcard.
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// addr may already contain a scheme or be a bare port like ":39999"
		if strings.HasPrefix(addr, ":") {
			host, port = "127.0.0.1", addr[1:]
		} else if strings.Contains(addr, "://") {
			url := addr + "/reverse"
			util.LogModuleInfo("system", "[INTERACTIVE] opening reverse wizard: %s", url)
			if err := util.OpenBrowser(url); err != nil {
				util.LogModuleInfo("system", "[INTERACTIVE] open browser failed: %v", err)
			}
			return
		} else {
			host, port = addr, "39999"
		}
	}
	if host == "" || host == "[::]" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}

	url := fmt.Sprintf("http://%s:%s/reverse", host, port)
	util.LogModuleInfo("system", "[INTERACTIVE] opening reverse wizard: %s", url)
	if err := util.OpenBrowser(url); err != nil {
		util.LogModuleInfo("system", "[INTERACTIVE] open browser failed: %v", err)
	}
}

// watchAndRun waits for shutdown signals.
// Config changes are now applied immediately in-memory by the admin panel;
// file persistence is for next-start guarantee only.
func watchAndRun(resources *activeResources) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, os.Interrupt)

	util.LogModuleInfo("system", "Server running. Press Ctrl+C to stop.")
	for {
		select {
		case sig := <-sigCh:
			util.LogModuleInfo("system", "Received signal %v, shutting down...", sig)
			if resources != nil {
				resources.closeAll()
			}
			return
		case <-consoleCloseNotify():
			util.LogModuleInfo("system", "Received console close event, shutting down...")
			if resources != nil {
				resources.closeAll()
			}
			return
		}
	}
}

// childProtocolMsg is a JSON message sent by the worker child on stdout.
// Lines that do not match this schema are forwarded to the watchdog's stdout.
type childProtocolMsg struct {
	Ready     *bool  `json:"ready,omitempty"`
	Heartbeat *bool  `json:"heartbeat,omitempty"`
	Version   string `json:"version,omitempty"`
}

// childProcess wraps an os.Process with protocol state from the child's stdout.
type childProcess struct {
	proc    *os.Process
	stdout  io.ReadCloser
	ready   atomic.Bool
	lastHB  atomic.Int64  // unix nano of last heartbeat
	version atomic.Value  // build version reported in the ready message
	done    chan struct{} // closed when stdout reader exits
}

// childReadyTimeout is how long the watchdog waits for the child to signal
// ready before treating it as stuck and restarting.
const childReadyTimeout = 120 * time.Second

// childHeartbeatTimeout is how long the watchdog waits between heartbeats
// before treating the child as stuck.
const childHeartbeatTimeout = 30 * time.Second

// watchdogWorkerJob binds every worker this watchdog spawns to its own
// lifetime (Windows Job Object). Nil on other platforms and when the job could
// not be created.
var watchdogWorkerJob *workerJob

// spawnChildProcess starts the worker child with a stdout pipe for protocol
// messages. A goroutine reads lines, parses JSON protocol messages, and
// forwards non-JSON output to the watchdog's stdout.
func spawnChildProcess(exe string) (*childProcess, error) {
	env := buildWorkerEnv()

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}

	attr := &os.ProcAttr{
		Env: env,
		// Worker's stderr inherits from watchdog's stdout (which is redirected to log file).
		// This ensures worker logs are visible even if watchdog's stderr is /dev/null.
		Files: []*os.File{os.Stdin, stdoutW, os.Stdout},
	}
	// Forward the original arguments so flags like -admin-port also work when
	// the process is started in watchdog mode (the common case). The watchdog
	// itself never calls flag.Parse, so extra arguments are inert there; the
	// worker parses them at main() as usual.
	proc, err := os.StartProcess(exe, append([]string{exe}, os.Args[1:]...), attr)
	if err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return nil, fmt.Errorf("start worker: %w", err)
	}
	// Close the write end in the parent — only the child writes to it.
	stdoutW.Close()

	// Bind the worker to the watchdog's job so the OS kills it if this process
	// dies before it can clean up. Failure is a warning only; supervision still
	// works, just without the kernel-level orphan guarantee.
	if err := watchdogWorkerJob.assign(proc.Pid); err != nil {
		util.LogModuleWarn("main", "watchdog: bind worker %d to job failed: %v", proc.Pid, err)
	}

	cp := &childProcess{
		proc:   proc,
		stdout: stdoutR,
		done:   make(chan struct{}),
	}

	go cp.readProtocol()
	return cp, nil
}

// readProtocol reads lines from the child's stdout. JSON protocol messages
// update the ready/heartbeat state; everything else is forwarded to the
// watchdog's stdout so log output remains visible.
func (cp *childProcess) readProtocol() {
	defer close(cp.done)
	defer cp.stdout.Close()

	scanner := bufio.NewScanner(cp.stdout)
	// Allow up to 64KB per line — log lines can be long.
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) > 0 && line[0] == '{' {
			var msg childProtocolMsg
			if json.Unmarshal(line, &msg) == nil {
				if msg.Ready != nil && *msg.Ready {
					if msg.Version != "" {
						cp.version.Store(msg.Version)
					}
					cp.ready.Store(true)
					cp.lastHB.Store(time.Now().UnixNano())
					util.LogModuleInfo("main", "watchdog: child signaled ready (version=%s)", msg.Version)
					continue
				}
				if msg.Heartbeat != nil && *msg.Heartbeat {
					cp.lastHB.Store(time.Now().UnixNano())
					continue
				}
			}
		}
		// Not a protocol message — forward to stdout.
		fmt.Fprintln(os.Stdout, string(line))
	}
}

// kill sends SIGTERM to the child process.
func (cp *childProcess) kill(sig os.Signal) {
	_ = cp.proc.Signal(sig)
}

// wait blocks until the protocol reader finishes (child closed stdout).
func (cp *childProcess) wait() {
	<-cp.done
}

// workerVersion returns the version reported in the child's ready message.
func (cp *childProcess) workerVersion() string {
	if cp == nil {
		return ""
	}
	if v := cp.version.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// selectWorkerBinary always returns the watchdog's own executable.
//
// Unified upgrade path on every platform: replace the executable at its
// stable path and restart. Versioned data/worker/phaethon-<ver> binaries and
// worker pins are deliberately no longer selected — a new program path breaks
// Windows Firewall per-program rules, AV/EDR allowlists and the scheduled task
// that starts the supervisor. Package upload stays available for distribution,
// but packages are never auto-executed.
func selectWorkerBinary() string {
	exe, err := os.Executable()
	if err != nil {
		util.LogModuleError("main", "watchdog: cannot determine executable path: %v", err)
		return ""
	}
	return exe
}

// prepareFirstRun runs the first-run setup in the supervisor process.
//
// The wizard must not run in the worker: spawnChildProcess gives the worker a
// stdout pipe that the watchdog reads line by line (protocol messages + log
// forwarding), so a prompt without a trailing newline never reaches the
// console. The operator then answers invisible questions with empty input and
// silently accepts the defaults (random node-id, 127.0.0.1). The supervisor
// owns the real console, so it performs the setup before spawning anything.
//
// A live instance holding the data directory is left untouched: the worker will
// exit with instanceConflictExitCode, and db.Init would time out anyway.
func prepareFirstRun(workDir string) error {
	dir := filepath.Join(workDir, "data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建 data 目录失败: %w", err)
	}

	release, err := acquireInstanceLock(dir)
	if err != nil {
		util.LogModuleInfo("main", "watchdog: 跳过首次初始化（%v）", err)
		return nil
	}
	defer release()

	dbPath := filepath.Join(dir, util.AppFileBase()+".db")
	if err := db.Init(dbPath); err != nil {
		return fmt.Errorf("初始化数据库失败: %w", err)
	}
	defer db.Close()

	empty, err := db.IsEmptyConfig()
	if err != nil {
		return fmt.Errorf("检查配置失败: %w", err)
	}
	if !empty {
		return nil
	}

	// /dev/null and friends are char devices too, so use the terminal check
	// rather than the file mode: a redirected stdin must not trigger the
	// interactive setup (D2).
	if term.IsTerminal(int(os.Stdin.Fd())) {
		util.LogModuleInfo("main", "watchdog: 首次启动，进入初始化模式")
		if err := db.InteractiveInit(); err != nil {
			return err
		}
		return nil
	}

	util.LogModuleInfo("main", "watchdog: 首次启动（非交互模式），使用默认配置初始化")
	if err := db.InitDefault(); err != nil {
		return fmt.Errorf("默认初始化失败: %w", err)
	}
	if err := ensureInitialAdminPassword(dir); err != nil {
		util.LogModuleWarn("main", "生成初始 admin 密码失败: %v", err)
	}
	util.LogModuleWarn("main", "默认初始化完成：Admin 监听 0.0.0.0:39999，认证已强制开启；初始凭据见 data/state/initial-admin-password，首次登录后请立即修改")
	return nil
}

// runWatchdogMode is the watchdog entry point. Its job is deliberately small:
// spawn the server as a child (with PHAETHON_WORKER=1), read the ready and
// heartbeat messages from its stdout, restart it on crash or hang, forward
// shutdown signals, and pick/roll back the worker binary.
//
// It never touches system state (no /proc scanning, no killing of unrelated
// processes, no device or route cleanup). Single-instance ownership belongs to
// the worker's instance lock; residual TUN/route cleanup is only performed by
// the lock holder.
//
// Contract with the worker:
//   - JSON lines on stdout: {"ready":true}, {"heartbeat":true}
//   - exit code 0: operator-requested shutdown (watchdog exits)
//   - exit code 3 (instanceConflictExitCode): another instance owns the data
//     directory (watchdog exits, no restart)
//   - any other exit: crash, restart with backoff
func runWatchdogMode() {
	// Pin the watchdog to one OS thread. On Linux the worker's
	// PR_SET_PDEATHSIG is tied to the thread that forked it; letting the Go
	// runtime recycle that thread would deliver SIGTERM to a healthy worker.
	runtime.LockOSThread()

	// Silent by default like the worker: watchdog restart decisions live in
	// data/logs/upgrade.log (audit trail) and errors land at the global
	// Error default. Raise via PHAETHON_LOG_MODULES when debugging.
	if moduleConfig := os.Getenv("PHAETHON_LOG_MODULES"); moduleConfig != "" {
		util.ParseModuleLogLevels(moduleConfig)
	}

	// The watchdog never reaches the worker's log setup in main(), so without
	// this its logs go only to stderr — invisible on Windows where the process
	// is spawned detached (vbs/Start-Process). Persist them separately from
	// the worker's phaethon.log so kill/restart decisions stay auditable.
	workDir, err := os.Getwd()
	if err != nil {
		workDir = "."
	}
	logsDir := filepath.Join(workDir, "data", "logs")
	_ = os.MkdirAll(logsDir, 0755)
	watchdogLogPath := filepath.Join(logsDir, util.AppFileBase()+"-watchdog.log")
	if err := util.SetupLogFile(watchdogLogPath, 1024); err != nil {
		fmt.Fprintf(os.Stderr, "watchdog: setup log file failed, logging to stderr only: %v\n", err)
	} else {
		util.LogModuleInfo("main", "watchdog: log file: %s", watchdogLogPath)
	}

	util.LogModuleInfo("main", "watchdog: starting in watchdog mode")
	writeWatchdogVersion(Version)

	// Bind every worker this watchdog spawns to its lifetime. If the watchdog
	// dies while a worker is alive, the OS kills the worker, releasing the
	// instance lock so a rollback can proceed. Nil/failure degrades gracefully.
	watchdogWorkerJob = createWorkerJob()

	// First-run setup happens here, before the worker exists, because the
	// worker's stdout is a line-oriented protocol pipe (see prepareFirstRun).
	if err := prepareFirstRun(workDir); err != nil {
		util.LogModuleError("main", "watchdog: 首次初始化失败: %v", err)
		fmt.Fprintf(os.Stderr, "首次初始化失败: %v\n", err)
		// A double-clicked console closes as soon as the process exits; give
		// the operator a chance to read the error instead of flashing a window.
		if term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprintln(os.Stderr, "按回车键退出...")
			var buf [1]byte
			_, _ = os.Stdin.Read(buf[:])
		}
		return
	}

	// A handoff start is launched by the previous watchdog after it swapped in
	// this binary. It reports its lifecycle through the handoff result file so
	// the old process can either exit (new worker ready) or roll back.
	handoffToken := os.Getenv(handoffEnvToken)
	handoffTarget := os.Getenv(handoffEnvTarget)
	handoffMode := handoffToken != ""
	handoffReadySent := false
	if handoffMode {
		util.LogModuleInfo("main", "watchdog: handoff mode token=%s target=%s", shortToken(handoffToken), handoffTarget)
		publishHandoffResult(handoffToken, handoffResultAccepted, Version, "")
		// If this watchdog exits or panics before publishing ready, tell the old
		// watchdog immediately instead of leaving it to discover a dead process
		// after its own timeout. publishHandoffResult ignores an abort request, so
		// an operator-initiated abort is not misreported as a failure. A terminal
		// result written by an explicit path is also left untouched.
		defer func() {
			if handoffReadySent {
				return
			}
			if res := readHandoffResult(); res != nil && res.Token == handoffToken && res.Status != handoffResultAccepted {
				return
			}
			publishHandoffResult(handoffToken, handoffResultFailed, Version, "watchdog exited before handoff completed")
		}()
	}

	const (
		monitorInterval = 3 * time.Second
		restartCooldown = 10 * time.Second
	)

	// Pick worker binary: distributed pkg if newer than this build, else self
	exe := selectWorkerBinary()
	if exe == "" {
		if handoffMode {
			publishHandoffResult(handoffToken, handoffResultFailed, Version, "cannot determine worker binary")
		}
		return
	}
	// Close the crash window left by an interrupted self-replacement before
	// the first spawn (missing stable path, stale staging file, marker).
	repairInterruptedUpgrade(exe)
	// Remove the updater copy of a just-completed upgrade once it has exited
	// and released its image.
	go func() {
		time.Sleep(30 * time.Second)
		cleanupUpdaterResidue(exe)
	}()
	util.LogModuleInfo("main", "watchdog: using worker binary: %s", exe)

	lastRestart := time.Time{}

	// Crash-before-ready fallback. The stable path is always used; the previous
	// binary lives at <exe>.old. After a few consecutive failed starts, try the
	// backup once. (The old last-good-worker file mechanism was versioned-worker
	// specific and is no longer used.)
	notReadyStreak := 0
	fallbackUsed := false

	restartChild := func(cp *childProcess, pid int, reason string, alreadyExited bool, wasReady bool) *childProcess {
		util.LogModuleInfo("main", "watchdog: %s, restarting child %d", reason, pid)

		if !alreadyExited {
			cp.kill(gracefulExitSignal())
			// Wait up to 10 seconds for the child to exit. If it's stuck,
			// escalate to SIGKILL.
			select {
			case <-cp.done:
			case <-time.After(10 * time.Second):
				util.LogModuleWarn("main", "watchdog: child %d did not exit after graceful signal, sending SIGKILL", pid)
				cp.kill(syscall.SIGKILL)
				<-cp.done
			}
			reapChild(pid)
		}

		if elapsed := time.Since(lastRestart); elapsed < restartCooldown {
			remain := restartCooldown - elapsed
			util.LogModuleInfo("main", "watchdog: cooldown, waiting %v", remain.Round(time.Millisecond))
			time.Sleep(remain)
		}

		if !wasReady {
			notReadyStreak++
		} else {
			notReadyStreak = 0
			fallbackUsed = false
		}

		// A binary that repeatedly fails before ready is treated as broken;
		// try the previous version once. The fallback is bounded so a bad
		// config cannot bounce through the backup chain forever.
		if !wasReady && notReadyStreak >= 3 && !fallbackUsed && fileExists(stagedPath(exe, ".old")) {
			if err := restoreBackup(exe, ""); err == nil {
				fallbackUsed = true
				notReadyStreak = 0
				util.LogModuleWarn("main", "watchdog: 3 consecutive starts failed before ready; fell back to .old")
				upgradeLog("crash-loop: fell back to .old after 3 failed starts")
			} else {
				util.LogModuleWarn("main", "watchdog: crash-loop fallback to .old failed: %v", err)
			}
		}

		// Re-scan before restarting. selectWorkerBinary is stable-path-only now.
		newExe := selectWorkerBinary()

		// CRITICAL FIX: Never give up - keep trying to restart
		const maxRetries = 5
		const retryBackoff = 2 * time.Second

		for attempt := 1; attempt <= maxRetries; attempt++ {
			if newExe == "" {
				util.LogModuleError("main", "watchdog: no worker binary found (attempt %d/%d), using current executable", attempt, maxRetries)
				exe, err := os.Executable()
				if err != nil {
					util.LogModuleError("main", "watchdog: cannot determine executable path: %v", err)
					if attempt < maxRetries {
						time.Sleep(retryBackoff * time.Duration(attempt))
						continue
					}
					// Last resort: wait and return nil, but DON'T exit watchdog
					util.LogModuleError("main", "watchdog: all retries exhausted, will retry in monitor loop")
					time.Sleep(30 * time.Second)
					return cp // Return current cp to keep watchdog alive
				}
				newExe = exe
			}

			newCp, err := spawnChildProcess(newExe)
			if err != nil {
				util.LogModuleError("main", "watchdog: restart attempt %d/%d failed with %s: %v", attempt, maxRetries, newExe, err)

				// Retry with backoff
				if attempt < maxRetries {
					backoff := retryBackoff * time.Duration(attempt)
					util.LogModuleInfo("main", "watchdog: retrying in %v...", backoff)
					time.Sleep(backoff)

					// Re-select binary for next attempt
					newExe = selectWorkerBinary()
					continue
				}

				// All retries exhausted - but DON'T exit watchdog
				util.LogModuleError("main", "watchdog: all %d retries exhausted, will retry in monitor loop", maxRetries)
				time.Sleep(30 * time.Second)
				return cp // Return current cp to keep watchdog alive
			}

			// Success!
			util.LogModuleInfo("main", "watchdog: restarted child (old=%d, new=%d, binary=%s)", pid, newCp.proc.Pid, newExe)
			lastRestart = time.Now()
			return newCp
		}

		// Should never reach here, but just in case
		util.LogModuleError("main", "watchdog: restart loop exited unexpectedly")
		return cp
	}

	cp, err := spawnChildProcess(exe)
	if err != nil {
		util.LogModuleError("main", "watchdog: initial spawn failed: %v", err)
		if fileExists(stagedPath(exe, ".old")) {
			if rerr := restoreBackup(exe, ""); rerr == nil {
				util.LogModuleWarn("main", "watchdog: initial spawn failed; retrying with .old backup")
				upgradeLog("initial spawn failed; retrying with .old backup")
				cp, err = spawnChildProcess(exe)
			}
		}
		if err != nil {
			util.LogModuleError("main", "watchdog: initial spawn failed after .old fallback: %v", err)
			if handoffMode {
				publishHandoffResult(handoffToken, handoffResultFailed, Version, "initial worker spawn failed: "+err.Error())
			}
			return
		}
	}
	util.LogModuleInfo("main", "watchdog: worker started (pid=%d)", cp.proc.Pid)
	spawnTime := time.Now()

	// Forward signals to the child for graceful shutdown.
	// Use a pointer to track current child so signal handler always forwards to the right process.
	// stopping is set when the operator asks us to stop. It is the single source
	// of truth for "exit instead of restart" — no marker files involved.
	var stopping atomic.Bool
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, os.Interrupt)
	currentCp := &cp // pointer to the cp variable
	go func() {
		for sig := range sigCh {
			child := *currentCp
			util.LogModuleInfo("main", "watchdog: received %v, forwarding to child %d", sig, child.proc.Pid)
			// A shutdown signal from the operator is the only thing that makes
			// the watchdog exit instead of respawning; every other child exit
			// is treated as a crash. No marker files involved.
			stopping.Store(true)
			child.kill(sig)
		}
	}()

	monitorTicker := time.NewTicker(monitorInterval)
	defer monitorTicker.Stop()

	// Explicit upgrades are requested through data/state/upgrade-request by the
	// admin activate action; polling keeps the watchdog free of signals, which
	// Windows does not provide across processes reliably.
	upgradeTicker := time.NewTicker(2 * time.Second)
	defer upgradeTicker.Stop()

	var handoffCh <-chan time.Time
	var handoffTicker *time.Ticker
	handoffWatchDeadline := time.Time{}
	if handoffMode {
		handoffTicker = time.NewTicker(200 * time.Millisecond)
		defer handoffTicker.Stop()
		handoffCh = handoffTicker.C
		handoffWatchDeadline = time.Now().Add(2 * time.Minute)
	}

	pid := cp.proc.Pid

	util.LogModuleInfo("main", "watchdog: entering monitor loop for pid %d", pid)

	for {
		select {
		case <-cp.done:
			// Child process exited (stdout closed) - reap immediately
			exitCode, _ := reapChild(pid)
			if handoffMode && !handoffReadySent {
				publishHandoffResult(handoffToken, handoffResultFailed, Version, fmt.Sprintf("worker exited before ready (code=%d)", exitCode))
				signal.Stop(sigCh)
				return
			}
			if exitCode == instanceConflictExitCode {
				util.LogModuleError("main", "watchdog: another instance owns this data dir (worker %d exit=%d), watchdog stopping", pid, exitCode)
				signal.Stop(sigCh)
				return
			}
			wasReady := cp.ready.Load()
			if wasReady {
				notReadyStreak = 0
				fallbackUsed = false
			}
			if stopping.Load() {
				util.LogModuleInfo("main", "watchdog: child %d exited after shutdown signal, cleaning up", pid)
				signal.Stop(sigCh)
				return
			}
			// Child exited (hot swap or crash) — restart immediately
			// Pass alreadyExited=true, wasReady to restartChild
			oldPid := pid
			cp = restartChild(cp, pid, fmt.Sprintf("child %d exited (code=%d)", pid, exitCode), true, wasReady)
			if cp == nil {
				// CRITICAL FIX: Never exit watchdog - wait and retry
				util.LogModuleError("main", "watchdog: restart returned nil, waiting 30s before retry")
				time.Sleep(30 * time.Second)
				continue
			}
			// Check if restart actually succeeded (new pid) or failed (same pid)
			if cp.proc.Pid == oldPid {
				// Restart failed, cp is the old one - wait before retrying
				util.LogModuleWarn("main", "watchdog: restart failed (pid unchanged), waiting 30s before retry")
				time.Sleep(30 * time.Second)
				continue
			}
			pid = cp.proc.Pid
			spawnTime = time.Now()
			continue
		case <-monitorTicker.C:
			// Runtime self-heal: if the stable executable disappeared while this
			// watchdog is still alive (interrupted swap, AV quarantine), restore
			// it from the marker/backup chain instead of failing every restart.
			if !fileExists(exe) {
				util.LogModuleWarn("main", "watchdog: stable executable missing at runtime; attempting recovery")
				upgradeLog("runtime: stable executable missing; attempting recovery")
				repairInterruptedUpgrade(exe)
			}
			if cp.ready.Load() {
				notReadyStreak = 0
				fallbackUsed = false
			}

			if !processExists(pid) {
				// Child exited but cp.done not yet closed — reap and restart
				exitCode, _ := reapChild(pid)
				if handoffMode && !handoffReadySent {
					publishHandoffResult(handoffToken, handoffResultFailed, Version, fmt.Sprintf("worker exited before ready (code=%d)", exitCode))
					signal.Stop(sigCh)
					return
				}
				if exitCode == instanceConflictExitCode {
					util.LogModuleError("main", "watchdog: another instance owns this data dir (worker %d exit=%d), watchdog stopping", pid, exitCode)
					signal.Stop(sigCh)
					return
				}
				wasReady := cp.ready.Load()
				if wasReady {
					notReadyStreak = 0
					fallbackUsed = false
				}
				if stopping.Load() {
					util.LogModuleInfo("main", "watchdog: child %d exited after shutdown signal, cleaning up", pid)
					signal.Stop(sigCh)
					return
				}
				// Child crashed — restart immediately
				// Pass alreadyExited=true, wasReady to restartChild
				oldPid := pid
				cp = restartChild(cp, pid, fmt.Sprintf("child %d crashed", pid), true, wasReady)
				if cp == nil {
					// CRITICAL FIX: Never exit watchdog - wait and retry
					util.LogModuleError("main", "watchdog: restart returned nil, waiting 30s before retry")
					time.Sleep(30 * time.Second)
					continue
				}
				if cp.proc.Pid == oldPid {
					util.LogModuleWarn("main", "watchdog: restart failed (pid unchanged), waiting 30s before retry")
					time.Sleep(30 * time.Second)
					continue
				}
				pid = cp.proc.Pid
				spawnTime = time.Now()
				continue
			}
			// Check ready timeout: child has not signaled ready within the limit.
			if !cp.ready.Load() && time.Since(spawnTime) > childReadyTimeout {
				if handoffMode && !handoffReadySent {
					publishHandoffResult(handoffToken, handoffResultFailed, Version, fmt.Sprintf("worker not ready within %v", childReadyTimeout))
					stopChild(cp, pid)
					signal.Stop(sigCh)
					return
				}
				// Child still running but stuck — pass alreadyExited=false, wasReady=false
				oldPid := pid
				cp = restartChild(cp, pid, fmt.Sprintf("child %d not ready within %v", pid, childReadyTimeout), false, false)
				if cp == nil {
					// CRITICAL FIX: Never exit watchdog - wait and retry
					util.LogModuleError("main", "watchdog: restart returned nil, waiting 30s before retry")
					time.Sleep(30 * time.Second)
					continue
				}
				if cp.proc.Pid == oldPid {
					util.LogModuleWarn("main", "watchdog: restart failed (pid unchanged), waiting 30s before retry")
					time.Sleep(30 * time.Second)
					continue
				}
				pid = cp.proc.Pid
				spawnTime = time.Now()
				continue
			}
			// Check heartbeat timeout: child was ready but stopped sending heartbeats.
			if cp.ready.Load() {
				lastHB := time.Unix(0, cp.lastHB.Load())
				if time.Since(lastHB) > childHeartbeatTimeout {
					// Child still running but stuck — pass alreadyExited=false, wasReady=true
					oldPid := pid
					cp = restartChild(cp, pid, fmt.Sprintf("child %d heartbeat timeout (%v)", pid, childHeartbeatTimeout), false, true)
					if cp == nil {
						// CRITICAL FIX: Never exit watchdog - wait and retry
						util.LogModuleError("main", "watchdog: restart returned nil, waiting 30s before retry")
						time.Sleep(30 * time.Second)
						continue
					}
					if cp.proc.Pid == oldPid {
						util.LogModuleWarn("main", "watchdog: restart failed (pid unchanged), waiting 30s before retry")
						time.Sleep(30 * time.Second)
						continue
					}
					pid = cp.proc.Pid
					spawnTime = time.Now()
				}
			}
		case <-handoffCh:
			if !handoffReadySent {
				if cp.ready.Load() {
					// The watchdog's own Version is the target; make sure the
					// worker actually running is that same build (the initial
					// spawn may have fallen back to .old).
					if got := cp.workerVersion(); got != Version {
						publishHandoffResult(handoffToken, handoffResultFailed, Version, fmt.Sprintf("worker reported version %q, want %q", got, Version))
						stopChild(cp, pid)
						signal.Stop(sigCh)
						return
					}
					publishHandoffResult(handoffToken, handoffResultReady, Version, "")
					handoffReadySent = true
					upgradeLog("handoff: new watchdog ready pid=%d version=%s", os.Getpid(), Version)
				}
				if !handoffReadySent && handoffAbortRequested(handoffToken) {
					util.LogModuleWarn("main", "watchdog: handoff abort requested before worker ready")
					signal.Stop(sigCh)
					cp.kill(gracefulExitSignal())
					select {
					case <-cp.done:
					case <-time.After(10 * time.Second):
					}
					return
				}
				continue
			}
			// The old watchdog removes the request after a successful handoff.
			// Missing request or expired grace window ends abort polling.
			if readHandoffRequest() == nil || time.Now().After(handoffWatchDeadline) {
				handoffCh = nil
			} else if handoffAbortRequested(handoffToken) {
				util.LogModuleWarn("main", "watchdog: handoff abort requested after worker ready")
				signal.Stop(sigCh)
				cp.kill(gracefulExitSignal())
				select {
				case <-cp.done:
				case <-time.After(10 * time.Second):
				}
				return
			}
		case <-upgradeTicker.C:
			if stopping.Load() {
				continue
			}
			// Diagnostic (§3.7): rate-limited poll heartbeat. A handoff child
			// that stops consuming upgrade-request must be distinguishable
			// between "loop not ticking" and "request unreadable".
			if now := time.Now().UnixNano(); now-lastPollLogNano.Load() > int64(30*time.Second) {
				if lastPollLogNano.CompareAndSwap(lastPollLogNano.Load(), now) {
					upgradeLog("poll tick: handoffMode=%t handoffReadySent=%t workerReady=%t",
						handoffMode, handoffReadySent, cp != nil && cp.ready.Load())
				}
			}
			// The handoff request is owned by the old watchdog until this
			// process has published ready. Processing it here would clear the
			// request before the old watchdog can confirm the handoff.
			if handoffMode && !handoffReadySent {
				continue
			}
			// 一键入网安装完成后由 onboard 客户端写入 data/state/restart-request；
			// watchdog 消费后复用普通重启路径，让 worker 重新加载 identity/。
			if consumeRestartRequest() {
				util.LogModuleInfo("main", "watchdog: restart-request consumed, restarting worker %d", pid)
				oldPid := pid
				cp = restartChild(cp, pid, "restart-request", false, cp.ready.Load())
				if cp == nil || cp.proc.Pid == oldPid {
					util.LogModuleError("main", "watchdog: restart-request restart failed, waiting 30s before retry")
					time.Sleep(30 * time.Second)
					continue
				}
				pid = cp.proc.Pid
				spawnTime = time.Now()
				continue
			}
			// Apply a pending admin activation. handled=false means no request.
			newCp, newPid, handled, exitWatchdog := tryApplyUpgrade(exe, cp, pid, &stopping)
			if exitWatchdog {
				signal.Stop(sigCh)
				return
			}
			if handled && newCp != nil {
				cp = newCp
				pid = newPid
				spawnTime = time.Now()
			}
		}
	}
}

// buildWorkerEnv builds the environment for the server child process.
// It inherits the current environment, drops watchdog-handoff variables, and
// adds PHAETHON_WORKER=1.
func buildWorkerEnv() []string {
	src := os.Environ()
	env := make([]string, 0, len(src)+1)
	for _, kv := range src {
		if strings.HasPrefix(kv, "PHAETHON_WORKER=") ||
			strings.HasPrefix(kv, handoffEnvToken+"=") ||
			strings.HasPrefix(kv, handoffEnvTarget+"=") ||
			isUpdaterEnv(kv) {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "PHAETHON_WORKER=1")
}

// writeStartupError persists a fatal startup error to disk so the user can
// read it even if the console window closes immediately (e.g. double-click
// on Windows).
func writeStartupError(err error) error {
	path := filepath.Join(dataDir, "logs", "startup-error.log")
	_ = os.MkdirAll(filepath.Join(dataDir, "logs"), 0755)
	msg := fmt.Sprintf("%s startup failed: %v\n", time.Now().Format(time.RFC3339), err)
	return os.WriteFile(path, []byte(msg), 0644)
}

// hardenPrivateFile removes group/other permission bits on Unix. The DB and
// legacy config may contain proxy private keys and password hashes; the data
// directory is the boundary, but a permissive umask must not expose them.
// Windows ACLs are a deployment concern.
func hardenPrivateFile(path string) {
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return
	}
	if fi.Mode().Perm()&0077 == 0 {
		return
	}
	if err := os.Chmod(path, 0600); err != nil {
		util.LogModuleWarn("system", "cannot tighten permissions on %s: %v", path, err)
		return
	}
	util.LogModuleWarn("system", "tightened permissions on %s to 0600 (was %04o)", path, fi.Mode().Perm())
}

// ensureInitialAdminPassword is used only on the non-interactive first start.
// InitDefault enables auth but leaves the password empty; generate a random
// one, store its bcrypt hash, and write the plaintext once to
// data/state/initial-admin-password (0600) so a service deployment is neither
// locked out nor left unauthenticated.
func ensureInitialAdminPassword(dataDir string) error {
	cfg, err := db.GetAdminConfig()
	if err != nil {
		return err
	}
	if cfg == nil || !cfg.AuthEnabled || cfg.Password != "" {
		return nil
	}
	if cfg.Username == "" {
		cfg.Username = "admin"
	}

	raw := make([]byte, 18)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return err
	}
	password := base64.RawURLEncoding.EncodeToString(raw)
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	cfg.Password = string(hash)
	if err := db.PutAdminConfig(cfg); err != nil {
		return err
	}

	stateDir := filepath.Join(dataDir, "state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	path := filepath.Join(stateDir, "initial-admin-password")
	content := fmt.Sprintf("username=%s\npassword=%s\n", cfg.Username, password)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		// The hash is already saved; without the plaintext file the operator
		// cannot log in, so surface the password once in the log.
		util.LogModuleWarn("system", "initial admin password (file write %s failed): %s", path, password)
		return nil
	}
	_ = os.Chmod(path, 0600)
	util.LogModuleWarn("system", "initial admin credentials written to %s (username=%s); change the password after first login", path, cfg.Username)
	return nil
}

// startReverseClient starts a reverse client goroutine.
// Reuses server.ReverseServer for the data connection pool — no custom relay logic.
// The goroutine exits when stop is closed.
func startReverseClient(rc *config.ReverseConfig, configStop <-chan struct{}, globalStop <-chan struct{}) {
	interval := time.Duration(rc.ReconnectInterval) * time.Second
	if interval <= 0 {
		interval = 10 * time.Second
	}

	for {
		select {
		case <-configStop:
			util.LogModuleInfo("system", "[REVERSE-CLIENT] stopping reverse client name=%s addr=%s", rc.Name, rc.RegistryProxy)
			return
		case <-globalStop:
			util.LogModuleInfo("system", "[REVERSE-CLIENT] stopping reverse client name=%s addr=%s", rc.Name, rc.RegistryProxy)
			return
		default:
		}

		err := runReverseSession(rc, configStop, globalStop)
		if err != nil {
			util.LogModuleInfo("system", "[REVERSE-CLIENT] session error (name=%s addr=%s): %v, reconnecting in %v...", rc.Name, rc.RegistryProxy, err, interval)
		} else {
			util.LogModuleInfo("system", "[REVERSE-CLIENT] session ended (name=%s addr=%s): %v, reconnecting in %v...", rc.Name, rc.RegistryProxy, err, interval)
		}

		select {
		case <-configStop:
			util.LogModuleInfo("system", "[REVERSE-CLIENT] stopping reverse client name=%s addr=%s", rc.Name, rc.RegistryProxy)
			return
		case <-globalStop:
			util.LogModuleInfo("system", "[REVERSE-CLIENT] stopping reverse client name=%s addr=%s", rc.Name, rc.RegistryProxy)
			return
		case <-time.After(interval):
		}
	}
}

// publishReverseEvent bumps the reverse topic version so the admin UI knows to
// fetch the latest reverse-connection list via REST.

func runReverseSession(rc *config.ReverseConfig, configStop <-chan struct{}, globalStop <-chan struct{}) (err error) {
	// Update runtime state (last error) and notify admin UI whenever this
	// session function returns.
	defer func() {
		if err != nil {
			rc.LastError = err.Error()
		} else {
			rc.LastError = ""
		}
		_ = db.PutReverseRuntime(rc)
	}()

	if rc.RegistryProxy == "" {
		return fmt.Errorf("reverse client requires registry-proxy (must connect to registry through proxy chain)")
	}
	registryProxy, err := db.GetProxy(rc.RegistryProxy)
	if err != nil {
		return fmt.Errorf("load registry proxy %s fail: %w", rc.RegistryProxy, err)
	}
	if registryProxy == nil {
		return fmt.Errorf("registry proxy not found: %s", rc.RegistryProxy)
	}

	cc := dialer.NewControlClient(registryProxy)
	if err := cc.Connect(); err != nil {
		return fmt.Errorf("control connect fail: %w", err)
	}
	defer cc.Close()

	// If the runtime reloads or shuts down, close the control connection so
	// this session returns immediately instead of staying connected while a
	// new instance registers and gets a different port.
	stopDone := make(chan struct{})
	defer close(stopDone)
	go func() {
		select {
		case <-configStop:
			cc.Close()
		case <-globalStop:
			cc.Close()
		case <-stopDone:
		}
	}()

	// Use the instance-level ReverseID for stable port allocation.
	// All reverse configs from this instance share the same identity;
	// the Seq field differentiates them on the registry.
	clientID := loadInstanceReverseID()
	if clientID == "" {
		util.LogModuleWarn("system", "[REVERSE] clientID is empty, registration will fail or use empty reverse-id")
	} else {
		util.LogModuleInfo("system", "[REVERSE] using clientID for registration: %s", clientID)
	}

	// For direct listeners configured through the admin wizard, the target may
	// be stored as a single "target-address" string. Split it into host/port so
	// the register request carries the correct destination.
	if rc.DirectDstHost == "" && rc.TargetAddress != "" {
		host, portStr, err := net.SplitHostPort(rc.TargetAddress)
		if err == nil {
			if port, err := strconv.Atoi(portStr); err == nil && port > 0 {
				rc.DirectDstHost = host
				rc.DirectDstPort = port
			}
		}
	}

	req := reverse.ControlRequest{
		Cmd:              "register",
		Name:             rc.Name,
		Seq:              rc.Seq,
		Proto:            registryProxy.Type,
		PreferredPort:    rc.PreferredPort,
		ListenerProto:    rc.ListenerProto,
		ListenerUser:     rc.ListenerUser,
		ListenerPassword: rc.ListenerPassword,
		ListenerSNI:      rc.ListenerSNI,
		DirectDstHost:    rc.DirectDstHost,
		DirectDstPort:    rc.DirectDstPort,
		RegistryProxy:    rc.RegistryProxy,
		ReverseID:        clientID,
	}
	reply, err := cc.Register(req)
	if err != nil {
		return fmt.Errorf("register fail: %w", err)
	}
	if reply.Status != "ok" {
		return fmt.Errorf("register rejected: %s (%s)", reply.Status, reply.Error)
	}

	dynAddr := reply.Address
	actualPort := reply.Port

	// Store the actual port allocated by the registry in runtime state
	// so the admin UI can display the real listening endpoint.
	rc.AssignedPort = actualPort
	rc.LastError = ""
	_ = db.PutReverseRuntime(rc)

	listenerProto := req.ListenerProto
	if listenerProto == "" {
		listenerProto = "socks5"
	}

	// Highlight the actual listening address in the log.
	host := registryProxy.Server
	if host == "" {
		host = rc.RegistryProxy
	}
	util.LogModuleInfo("system", "══════════════════════════════════════════")
	util.LogModuleInfo("system", "  ✓ 反向客户端注册成功 [%s]", rc.Name)
	util.LogModuleInfo("system", "  实际监听地址: %s:%d", host, actualPort)
	util.LogModuleInfo("system", "  动态地址:     %s", dynAddr)
	util.LogModuleInfo("system", "  监听协议:     %s", listenerProto)
	util.LogModuleInfo("system", "══════════════════════════════════════════")
	util.LogModuleInfo("system", "[REVERSE-CLIENT] registered: name=%s addr=%s port=%d listener=%s",
		rc.Name, dynAddr, actualPort, listenerProto)

	// Build and output proxy config JSON for easy copy-paste into clients.
	if proxyJSON, err := buildProxyConfigJSON(host, actualPort, listenerProto,
		req.ListenerUser, req.ListenerPassword, req.ListenerSNI); err == nil {
		util.LogModuleInfo("system", "  ┌─ 代理配置 JSON ───────────────────────────")
		for _, line := range strings.Split(proxyJSON, "\n") {
			util.LogModuleInfo("system", "  │ %s", line)
		}
		util.LogModuleInfo("system", "  └───────────────────────────────────────────")
		// Save to file for easy copy-paste into clients. Use a per-config filename
		// so multiple reverse connections do not overwrite each other's JSON.
		proxyFile := filepath.Join(dataDir, "latest-proxy-"+safeFilename(rc.Name)+".json")
		if err := os.WriteFile(proxyFile, []byte(proxyJSON), 0644); err == nil {
			util.LogModuleInfo("system", "  代理配置已保存到: %s", proxyFile)
		}
	}

	go cc.Keepalive()
	go cc.StartMonitor()

	// The reverse-side handler must be a real proxy protocol so the registry
	// can carry the fixed destination through the proxy framing. For a direct
	// listener we run a SOCKS5 server on the reverse side; the data
	// connection still uses the original outbound proxy.
	reverseProto := listenerProto
	if listenerProto == "direct" {
		reverseProto = "socks5"
	}

	mapping := &config.Mapping{
		Name:                  "rev-map-" + dynAddr[:8],
		Type:                  reverseProto,
		ReverseAddress:        dynAddr,
		ReverseProxy:          rc.RegistryProxy,
		ReverseMaxConnections: 3,
		ReverseRetryInterval:  5000,
		Username:              req.ListenerUser,
		Password:              req.ListenerPassword,
		Sni:                   req.ListenerSNI,
	}

	// Inject dynamic mapping into RuleMatcher for architecture consistency
	if ruleMatcher, err := db.GetMatcher(); err == nil {
		ruleMatcher.AddMapping(mapping)
		defer ruleMatcher.RemoveMapping(mapping.Name)
	} else {
		util.LogModuleWarn("system", "[REVERSE-CLIENT] failed to get RuleMatcher for mapping injection: %v", err)
	}

	rvSrv, err := server.StartReverseMapping(mapping)
	if err != nil {
		return fmt.Errorf("start reverse mapping fail: %w", err)
	}
	defer rvSrv.CloseForce()

	util.LogModuleInfo("system", "[REVERSE-CLIENT] data pool running via ReverseServer for %s", dynAddr)

	select {
	case <-cc.Done():
		util.LogModuleInfo("system", "[REVERSE-CLIENT] control channel lost, closing session")
	}

	return nil
}

// safeFilename returns a filesystem-safe version of s by replacing anything
// that is not alphanumeric, '-', or '_' with '-'.
func safeFilename(s string) string {
	if s == "" {
		return "default"
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}

// buildProxyConfigJSON generates a Surge/Shadowrocket-style proxy config JSON.
func buildProxyConfigJSON(host string, port int, proto, user, password, sni string) (string, error) {
	cfg := map[string]interface{}{
		"host":   host,
		"port":   strconv.Itoa(port),
		"type":   strings.Title(proto),
		"udp":    1,
		"obfs":   "none",
		"plugin": "none",
	}

	switch proto {
	case "socks5":
		cfg["method"] = "auto"
		if user != "" {
			cfg["user"] = user
		}
		if password != "" {
			cfg["password"] = password
		}
	case "http":
		if user != "" {
			cfg["user"] = user
		}
		if password != "" {
			cfg["password"] = password
		}
	case "trojan":
		if password != "" {
			cfg["password"] = password
		}
		if sni != "" {
			cfg["peer"] = sni
		}
		cfg["allowInsecure"] = 1
	case "https":
		if user != "" {
			cfg["user"] = user
		}
		if password != "" {
			cfg["password"] = password
		}
		if sni != "" {
			cfg["peer"] = sni
		}
		cfg["allowInsecure"] = 1
	case "h_tunnel":
		if password != "" {
			cfg["password"] = password
		}
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// wireAdminCallbacks connects admin-server actions to the current runtime config.
func wireAdminCallbacks(resources *activeResources) {
	util.LogModuleInfo("main", "[ADMIN] wireAdminCallbacks called, resources=%v, adminServer=%v", resources != nil, resources != nil && resources.adminServer != nil)
	if resources == nil || resources.adminServer == nil {
		util.LogModuleWarn("main", "[ADMIN] wireAdminCallbacks: resources or adminServer is nil, returning early")
		return
	}
	adminSrv := resources.adminServer
	adminSrv.RefreshSubscription = func(subName string) error {
		sub, err := db.GetSubscription(subName)
		if err != nil {
			return fmt.Errorf("load subscription: %w", err)
		}
		if sub == nil {
			return fmt.Errorf("subscription not found: %s", subName)
		}
		return refreshSubscription(sub)
	}
	adminSrv.CheckGroupHealth = func(groupName string) error {
		g, err := db.GetProxyGroup(groupName)
		if err != nil {
			return fmt.Errorf("load group: %w", err)
		}
		if g == nil {
			return fmt.Errorf("group not found: %s", groupName)
		}
		checkGroupHealth(g)
		return nil
	}
	adminSrv.CheckGroupTest = func(groupName string) error {
		g, err := db.GetProxyGroup(groupName)
		if err != nil {
			return fmt.Errorf("load group: %w", err)
		}
		if g == nil {
			return fmt.Errorf("group not found: %s", groupName)
		}
		checkGroupTest(g)
		return nil
	}
	adminSrv.CheckGroupProxyHealth = func(groupName, proxyName string) (config.HealthInfo, error) {
		g, err := db.GetProxyGroup(groupName)
		if err != nil {
			return config.HealthInfo{}, fmt.Errorf("load group: %w", err)
		}
		if g == nil {
			return config.HealthInfo{}, fmt.Errorf("group not found: %s", groupName)
		}
		m := config.GroupMember{Name: proxyName, FromSubscription: true}
		// A subscription node can also appear in ManualProxies (the group's
		// selection list), so membership must be decided by whether the name
		// actually resolves as a manual proxy/group, not by list presence.
		if g.ResolveProxy != nil && g.ResolveProxy(proxyName) != nil {
			m.FromSubscription = false
		} else if g.ResolveGroup != nil && g.ResolveGroup(proxyName) != nil {
			m.FromSubscription = false
			m.IsGroup = true
		}
		key := m.HealthKey()
		if m.IsGroup {
			innerGroup, err := db.GetProxyGroup(proxyName)
			if err == nil && innerGroup != nil {
				alive, latency, checked := config.SummarizeHealth(innerGroup.HealthSnapshot())
				if !checked {
					// First test of a nested group: probe its members so the
					// result reflects inner quality instead of "has a member".
					checkGroupHealth(innerGroup)
					alive, latency, checked = config.SummarizeHealth(innerGroup.HealthSnapshot())
				}
				if !checked {
					return config.HealthInfo{}, nil
				}
				g.SetHealthImmediateObserved(key, alive, latency, "group")
				snap := g.HealthSnapshot()
				db.NotifyGroupHealth(g.Name, snap)
				_ = db.PutProxyGroup(g)
				return g.GetHealthInfo(key), nil
			}
		}
		p := g.ResolveMember(m)
		if p == nil {
			g.SetHealthImmediate(key, false, 0)
			snap := g.HealthSnapshot()
			db.NotifyGroupHealth(g.Name, snap)
			_ = db.PutProxyGroup(g)
			return g.GetHealthInfo(key), nil
		}
		if strings.EqualFold(p.Type, config.ProxyDIRECT) || strings.EqualFold(p.Type, config.ProxyREJECT) {
			g.SetHealthImmediate(key, true, 0)
			snap := g.HealthSnapshot()
			db.NotifyGroupHealth(g.Name, snap)
			_ = db.PutProxyGroup(g)
			return g.GetHealthInfo(key), nil
		}
		testURL := g.HealthCheckURL
		var alive bool
		var latency time.Duration
		var reason string
		mode := "http"
		if testURL == "" {
			mode = "tcp"
			alive, latency, reason = checkProxyTCPHealth(p)
		} else {
			host, port, useHTTP := parseTestURL(testURL)
			path := getTestPath(testURL)
			alive, latency, reason = checkProxyHealth(p, host, port, useHTTP, path)
		}
		g.SetHealthImmediateObserved(key, alive, latency, mode, reason)
		snap := g.HealthSnapshot()
		db.NotifyGroupHealth(g.Name, snap)
		_ = db.PutProxyGroup(g)
		return g.GetHealthInfo(key), nil
	}
	adminSrv.CheckSubscriptionHealth = func(subName, nodeName, url string) (config.HealthInfo, error) {
		// Get subscription nodes from database
		proxies, err := db.GetSubscriptionNodes(subName)
		if err != nil {
			return config.HealthInfo{}, fmt.Errorf("load subscription nodes: %w", err)
		}
		p := proxies[nodeName]
		if p == nil {
			return config.HealthInfo{}, fmt.Errorf("node not found: %s", nodeName)
		}
		if url == "" {
			url = "http://www.gstatic.com/generate_204"
		}
		host, port, useHTTP := parseTestURL(url)
		path := getTestPath(url)
		alive, latency, reason := checkProxyHealth(p, host, port, useHTTP, path)

		// Propagate the result to every group that references this subscription
		// so the proxy-group node popup can show latency without running its
		// own health check.
		key := config.GroupMember{Name: nodeName, FromSubscription: true}.HealthKey()
		groups, err := db.ListProxyGroupsBySubscription(subName)
		if err != nil {
			util.LogModuleWarn("main", "[HEALTH] list groups for sub %s fail: %v", subName, err)
		} else {
			for _, g := range groups {
				g.SetHealthImmediateObserved(key, alive, latency, "http", reason)
				// Save health state for this group
				snap := g.HealthSnapshot()
				db.NotifyGroupHealth(g.Name, snap)
				_ = db.PutProxyGroup(g)
			}
		}

		return config.HealthInfo{
			Alive:     alive,
			Latency:   latency,
			LastCheck: time.Now(),
			LastError: reason,
			CheckMode: "http",
		}, nil
	}
	adminSrv.CheckProxyHealth = func(proxyName string) (config.HealthInfo, error) {
		// 必须从 matcher 查：db.GetProxy 返回的副本 Next 恒为 nil，
		// 会绕过 via 链直连目标，QG 等直连出口被封的环境会误报不通。
		matcher, err := db.GetMatcher()
		if err != nil {
			return config.HealthInfo{}, fmt.Errorf("get matcher: %w", err)
		}
		p := matcher.LookupProxy(proxyName)
		if p == nil {
			return config.HealthInfo{}, fmt.Errorf("proxy not found: %s", proxyName)
		}
		if strings.EqualFold(p.Type, config.ProxyDIRECT) || strings.EqualFold(p.Type, config.ProxyREJECT) {
			return config.HealthInfo{Alive: true, LastCheck: time.Now()}, nil
		}

		// If health-check-url is configured, do a deep health check through the proxy
		if p.HealthCheckURL != "" {
			host, port, useHTTP := parseTestURL(p.HealthCheckURL)
			path := getTestPath(p.HealthCheckURL)
			alive, latency, reason := checkProxyHealth(p, host, port, useHTTP, path)
			return config.HealthInfo{
				Alive:     alive,
				Latency:   latency,
				LastCheck: time.Now(),
				LastError: reason,
				CheckMode: "http",
			}, nil
		}

		// Otherwise, just test TCP connectivity to the proxy server
		alive, latency, reason := checkProxyTCPHealth(p)
		return config.HealthInfo{
			Alive:     alive,
			Latency:   latency,
			LastCheck: time.Now(),
			LastError: reason,
			CheckMode: "tcp",
		}, nil
	}
	adminSrv.GetReverseBindings = func() []server.PortBinding {
		if server.GlobalControlManager == nil {
			return nil
		}
		return server.GlobalControlManager.GetBindings()
	}
	adminSrv.ForceRemoveBinding = func(reverseID string, seq int) error {
		if server.GlobalControlManager == nil {
			return fmt.Errorf("control manager not available")
		}
		return server.GlobalControlManager.ForceRemoveBinding(reverseID, seq)
	}
	// Push group health snapshots to the admin dashboard event-driven, so the
	// stats collector no longer needs periodic full-bucket scans of proxy-health.
	db.OnGroupHealthSaved = adminSrv.NotifyGroupHealth
	// P2P peer sync is driven by db change events instead of a manually-called
	// admin callback: each PutProxy/DeleteProxy emits a BucketProxies event
	// whose Key is the proxy name, so the sync is precise per proxy. Events are
	// debounced (200ms) so rapid saves collapse into a single sync against the
	// latest DB state. notify callbacks run on the writer's goroutine, so the
	// actual sync runs on a timer goroutine.
	var (
		peerSyncMu      sync.Mutex
		peerSyncPending = make(map[string]bool)
		peerSyncTimer   *time.Timer
	)
	syncProxyPeer := func(name string) {
		proxy, err := db.GetProxy(name)
		if err != nil || proxy == nil {
			// Deleted from DB: stop a running peer, if any.
			if p2p.GlobalP2PManager.ActivePeerProxyNames()[name] {
				util.LogModuleInfo("main", "[P2P] stopping peer for deleted proxy %s", name)
				p2p.GlobalP2PManager.StopPeerByProxyName(name)
			}
			return
		}
		isCompatible := config.IsP2PCompatibleType(proxy.Type)
		exists := p2p.GlobalP2PManager.ActivePeerProxyNames()[name]
		shouldRun := isCompatible && proxy.IsEnabled() && proxy.IsP2P()
		switch {
		case shouldRun && !exists:
			util.LogModuleInfo("main", "[P2P] starting peer for proxy %s", name)
			go p2p.GlobalP2PManager.StartPeer(proxy)
		case !shouldRun && exists:
			util.LogModuleInfo("main", "[P2P] stopping peer for proxy %s", name)
			p2p.GlobalP2PManager.StopPeerByProxyName(name)
		case shouldRun && exists:
			// A save that did not change anything the peer reads must not tear
			// the session down: a restart re-negotiates the UDP leg from scratch
			// and temporarily falls back to TCP.
			if running := p2p.GlobalP2PManager.GetPeerProxy(name); running != nil && running.SameP2PSession(proxy) {
				return
			}
			util.LogModuleInfo("main", "[P2P] restarting peer for proxy %s due to config save", name)
			p2p.GlobalP2PManager.RestartPeer(proxy)
		}
	}
	db.Subscribe(db.BucketProxies, func(ev db.ChangeEvent) {
		peerSyncMu.Lock()
		peerSyncPending[ev.Key] = true
		if peerSyncTimer != nil {
			peerSyncTimer.Stop()
		}
		peerSyncTimer = time.AfterFunc(200*time.Millisecond, func() {
			peerSyncMu.Lock()
			names := make([]string, 0, len(peerSyncPending))
			for n := range peerSyncPending {
				names = append(names, n)
			}
			peerSyncPending = make(map[string]bool)
			peerSyncTimer = nil
			peerSyncMu.Unlock()
			for _, n := range names {
				syncProxyPeer(n)
			}
			// A local proxy may have appeared or gone, which changes which
			// endpoints subscription peers may own.
			reconcileSubscriptionPeers()
		})
		peerSyncMu.Unlock()
	})
	// Subscription config and node-pool writes drive "sub:" peers. Both buckets
	// emit on save; debounce bursts (a refresh rewrites the whole pool) into one
	// reconcile against the latest DB state.
	var (
		subPeerSyncMu    sync.Mutex
		subPeerSyncTimer *time.Timer
	)
	scheduleSubscriptionPeerSync := func() {
		subPeerSyncMu.Lock()
		defer subPeerSyncMu.Unlock()
		if subPeerSyncTimer != nil {
			subPeerSyncTimer.Stop()
		}
		subPeerSyncTimer = time.AfterFunc(300*time.Millisecond, func() {
			subPeerSyncMu.Lock()
			subPeerSyncTimer = nil
			subPeerSyncMu.Unlock()
			reconcileSubscriptionPeers()
		})
	}
	db.Subscribe(db.BucketSubscriptions, func(db.ChangeEvent) { scheduleSubscriptionPeerSync() })
	db.Subscribe(db.BucketSubscriptionNodes, func(db.ChangeEvent) { scheduleSubscriptionPeerSync() })

	util.LogModuleInfo("main", "[MESH] About to register OnMeshConfigUpdate callback, adminSrv=%v", adminSrv != nil)
	adminSrv.OnMeshConfigUpdate = func() error {
		util.LogModuleInfo("main", "[MESH] OnMeshConfigUpdate called, updating mesh config")

		// Load updated mesh config from database
		meshConfig, err := db.GetMeshConfig()
		if err != nil {
			util.LogModuleError("main", "[MESH] failed to load updated config: %v", err)
			return fmt.Errorf("load mesh config: %w", err)
		}

		// Check if identity fields changed (node-id, subnet).
		// Identity never hot-applies: it is persisted by admin and only takes
		// effect after restart (design §3.3). Non-identity fields still hot-reload.
		var currentNodeID, currentSubnet string
		if mesh.GlobalMeshManager != nil {
			currentNodeID = mesh.GlobalMeshManager.GetNodeID()
			currentSubnet = mesh.GlobalMeshManager.GetSubnet()
		}
		if mesh.GlobalMeshManager != nil &&
			mesh.GlobalMeshManager.ChangeIdentity(meshConfig.NodeID, meshConfig.GetSubnet()) {
			util.LogModuleInfo("main", "[MESH] identity changed, takes effect after restart: nodeID=%s->%s subnet=%s->%s",
				currentNodeID, meshConfig.NodeID, currentSubnet, meshConfig.GetSubnet())
		}

		// Hot-reload non-identity config (domainSuffixes, advertise). Disabled
		// entries stay stored but must not be advertised or matched.
		if mesh.GlobalMeshManager != nil {
			util.LogModuleInfo("main", "[MESH] updating mesh manager config (domainSuffixes, advertise)")
			mesh.GlobalMeshManager.UpdateConfig(meshConfig.ActiveDomainSuffixes(), meshConfig.ActiveAdvertise())
		}
		// New h_tunnel mesh channels pick this up; live channels keep their snapshot.
		config.SetHTunnel(meshConfig.HTunnel)

		util.LogModuleInfo("main", "[MESH] config updated: nodeID=%s subnet=%s advertise=%v routesDisabled=%v",
			meshConfig.NodeID, meshConfig.GetSubnet(), meshConfig.ActiveAdvertise(), meshConfig.RoutesDisabled)

		return nil
	}
	util.LogModuleInfo("main", "[MESH] OnMeshConfigUpdate callback registered")

	// Identity-changing mesh config saves exit the process (exit 0) after a
	// short delay so the response reaches the client; the watchdog or
	// supervise-daemon restarts the node with the new identity (design §3.3).
	adminSrv.RequestRestart = func(reason string) {
		util.LogModuleWarn("main", "[ADMIN] scheduled restart: %s", reason)
		go func() {
			time.Sleep(2 * time.Second)
			util.LogModuleWarn("main", "[ADMIN] exiting for restart (identity change)")
			os.Exit(0)
		}()
	}

	adminSrv.OnMappingUpdate = func(old, newMapping *config.Mapping) error {
		// Mapping deleted
		if newMapping == nil && old != nil {
			if ln, ok := resources.mappingListeners[old.Name]; ok {
				ln.Close()
				delete(resources.mappingListeners, old.Name)
			}
			if rs, ok := resources.mappingReverse[old.Name]; ok {
				rs.Close()
				delete(resources.mappingReverse, old.Name)
			}
			return nil
		}
		// Mapping added or updated
		if newMapping != nil {
			// Close old listener if exists
			if old != nil {
				if ln, ok := resources.mappingListeners[old.Name]; ok {
					ln.Close()
					delete(resources.mappingListeners, old.Name)
				}
				if rs, ok := resources.mappingReverse[old.Name]; ok {
					rs.Close()
					delete(resources.mappingReverse, old.Name)
				}
			}
			// Start new listener
			if newMapping.IsEnabled() {
				if newMapping.ReverseAddress != "" {
					rs, err := startReverseBinding(newMapping)
					if err != nil {
						util.LogModuleError("system", " bind reverse fail for %s: %v", newMapping.Name, err)
					} else {
						resources.reverseServers = append(resources.reverseServers, rs)
						resources.mappingReverse[newMapping.Name] = rs
					}
				} else {
					ln, err := server.StartListener(newMapping)
					if err != nil {
						util.LogModuleError("system", " bind %s fail for %s: %v", newMapping.Type, newMapping.Name, err)
					} else {
						resources.listeners = append(resources.listeners, ln)
						resources.mappingListeners[newMapping.Name] = ln
					}
				}
			}
		}
		return nil
	}
	adminSrv.OnReverseConfigUpdate = func(old, newConfig *config.ReverseConfig) error {
		// Reverse config deleted
		if newConfig == nil && old != nil {
			// Close the per-config stop channel to stop the goroutine
			if stopCh, ok := resources.reverseClientStops[old.Name]; ok {
				close(stopCh)
				delete(resources.reverseClientStops, old.Name)
			}
			return nil
		}
		// Reverse config added or updated
		if newConfig != nil {
			// Stop old goroutine if exists
			if old != nil {
				if stopCh, ok := resources.reverseClientStops[old.Name]; ok {
					close(stopCh)
					delete(resources.reverseClientStops, old.Name)
				}
			}
			// Start new goroutine if enabled
			if newConfig.Enabled {
				stopCh := make(chan struct{})
				resources.reverseClientStops[newConfig.Name] = stopCh
				go startReverseClient(newConfig, stopCh, resources.reverseClientStop)
			}
		}
		return nil
	}

	// Mesh package distribution setup
	if resources.meshMgr != nil && resources.tunMgr != nil && resources.netstack != nil {
		// Set peer lister
		adminSrv.SetPeerLister(func() []admin.PeerBrief {
			peers := resources.meshMgr.GetPeers()
			result := make([]admin.PeerBrief, 0, len(peers))
			for _, p := range peers {
				result = append(result, admin.PeerBrief{
					NodeID: p.NodeID,
				})
			}
			return result
		})

		// 本机 node id：网络包清单的 self 标签
		adminSrv.SetSelfNodeID(resources.meshMgr.GetNodeID())

		// Set mesh dial function and DNS resolver
		adminSrv.SetMeshDialFn(
			func(network, addr string) (net.Conn, error) {
				return resources.netstack.NetDial(network, addr)
			},
			func(domain string) (net.IP, error) {
				return resources.netstack.ResolveDomain(domain)
			},
		)

		// Set admin port
		if adminAddr := adminSrv.ListenAddr(); adminAddr != "" {
			if _, portStr, err := net.SplitHostPort(adminAddr); err == nil {
				if port, err := strconv.Atoi(portStr); err == nil {
					adminSrv.SetAdminPort(port)
				}
			}
		}

		// Set current version getter for hot swap
		adminSrv.GetCurrentVersion = func() string {
			return Version
		}
		// Set platform/arch getters for hot swap (compile-time identifiers)
		adminSrv.GetPlatform = func() string {
			return Platform
		}
		adminSrv.GetArch = func() string {
			return Arch
		}
		// Startup storage hygiene now that current version/platform are known:
		// retention, orphan packages, stale temp files.
		adminSrv.CleanupPackageStorage()

		// 架构归位（2026-12-02）：批量操作改由节点任务编排承载，协调器侧旧
		// batch-job 记录只是展示缓存，启动一次性清空（顺带修复历史卡单，
		// 如 vm 自激活后永久卡在 activating 的记录）。
		if err := db.PurgeBatchJobs(); err != nil {
			util.LogModuleWarn("system", "purge legacy batch-job cache: %v", err)
		} else {
			util.LogModuleInfo("system", "legacy batch-job cache purged")
		}

		// 端口范围热生效：UDP 交给 dialer，TCP 交给 ControlManager。
		// 两者都只影响后续分配，已建立的连接/绑定不受影响。
		adminSrv.ApplyPortRange = func(udpMin, udpMax, tcpMin, tcpMax int) {
			dialer.SetUDPPortRange(udpMin, udpMax)
			if server.GlobalControlManager != nil {
				server.GlobalControlManager.SetPortRange(tcpMin, tcpMax)
			}
			util.LogModuleInfo("system", "port range hot-applied: udp=%d-%d tcp=%d-%d (0 = unrestricted)", udpMin, udpMax, tcpMin, tcpMax)
		}

		// Set peer registered callback for package sync
		resources.meshMgr.OnPeerRegistered = func(nodeID string) {
			adminSrv.SyncFromPeer(nodeID)
		}

		// On-demand stall dump (pprof endpoints are registered unconditionally
		// in registerRoutes; both sit behind the admin auth middleware).
		if resources.stallMonitor != nil {
			adminSrv.StallDump = func() (string, error) {
				return resources.stallMonitor.TriggerDump("admin-api")
			}
			adminSrv.StallProbe = func() ([]byte, error) {
				return resources.stallMonitor.RunDiagnostics()
			}
		}

		// Periodic sync as fallback (every 5 minutes)
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					for _, peer := range resources.meshMgr.GetPeers() {
						adminSrv.SyncFromPeer(peer.NodeID)
					}
				case <-resources.meshMgr.CloseCh():
					return
				}
			}
		}()
	}
}

// ========== Health Check for best groups ==========

func startHealthChecks() chan struct{} {
	stop := make(chan struct{})

	go func() {
		// Delay initial check to avoid blocking startup
		select {
		case <-time.After(5 * time.Second):
			runDueHealthChecks(make(map[string]time.Time))
		case <-stop:
			return
		}

		// 1s tick: groups are re-read from the matcher every tick (D14: no
		// startup snapshot), and each group is checked once its own interval
		// has elapsed. Added/removed groups are picked up automatically.
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		last := make(map[string]time.Time)
		for {
			select {
			case <-ticker.C:
				runDueHealthChecks(last)
			case <-stop:
				return
			}
		}
	}()

	return stop
}

// runDueHealthChecks checks every enabled group whose health-check interval has
// elapsed. Groups are read from the matcher each call so configuration changes
// apply without restart, and deleted groups stop being checked (and therefore
// stop being written back) immediately.
func runDueHealthChecks(last map[string]time.Time) {
	matcher, err := db.GetMatcher()
	if err != nil {
		util.LogModuleWarn("main", "health checks: get matcher fail: %v", err)
		return
	}
	now := time.Now()
	seen := make(map[string]bool, len(last))
	for _, g := range matcher.ListGroups() {
		if !g.IsEnabled() || g.HealthCheckInterval == nil || *g.HealthCheckInterval <= 0 {
			continue
		}
		seen[g.Name] = true
		if t, ok := last[g.Name]; ok && now.Sub(t) < time.Duration(*g.HealthCheckInterval)*time.Second {
			continue
		}
		last[g.Name] = now
		checkGroupHealth(g)
	}
	// Forget removed groups so the bookkeeping does not grow with churn.
	for name := range last {
		if !seen[name] {
			delete(last, name)
		}
	}
}

const (
	healthCheckConcurrency = 8
	healthCheckTimeout     = 5 * time.Second
)

func checkGroupHealth(g *config.ProxyGroup) {
	testURL := g.HealthCheckURL
	var host string
	var port int
	var useHTTP bool
	var path string
	if testURL != "" {
		host, port, useHTTP = parseTestURL(testURL)
		path = getTestPath(testURL)
	}

	var members []config.GroupMember
	members = g.GetMembers()

	type item struct {
		key string
		p   *config.Proxy
	}
	var items []item

	for _, m := range members {
		key := m.HealthKey()
		// Nested group references only come from manual members.
		if m.IsGroup {
			innerGroup, err := db.GetProxyGroup(m.Name)
			if err != nil || innerGroup == nil {
				g.SetHealth(key, false, 0)
				continue
			}
			// Select a member from the nested group to test
			selected := innerGroup.NextWithVisited(make(map[string]bool))
			if selected == nil {
				g.SetHealth(key, false, 0)
				continue
			}
			if strings.EqualFold(selected.Type, config.ProxyREJECT) {
				// REJECT is never a usable egress (D14): report it unhealthy so
				// best/load-balance never route traffic into it.
				g.SetHealth(key, false, 0)
				continue
			}
			if strings.EqualFold(selected.Type, config.ProxyDIRECT) && testURL == "" {
				// DIRECT needs a probe target; without a health-check URL there
				// is nothing to measure.
				g.SetHealth(key, true, 0)
				continue
			}
			// Add the selected proxy to items for actual health check
			items = append(items, item{key: key, p: selected})
			continue
		}

		p := g.ResolveMember(m)
		if p == nil {
			g.SetHealth(key, false, 0)
			continue
		}
		if strings.EqualFold(p.Type, config.ProxyREJECT) {
			g.SetHealth(key, false, 0)
			continue
		}
		if strings.EqualFold(p.Type, config.ProxyDIRECT) && testURL == "" {
			g.SetHealth(key, true, 0)
			continue
		}

		items = append(items, item{key: key, p: p})
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, healthCheckConcurrency)
	for _, it := range items {
		select {
		case sem <- struct{}{}:
		case <-time.After(healthCheckTimeout):
			// 槽位超时未释放（检查路径挂死）：标记不健康并继续派发，
			// 避免 sem 阻塞导致整组健康检查停摆。
			g.SetHealth(it.key, false, 0)
			continue
		}
		wg.Add(1)
		go func(it item) {
			defer wg.Done()
			defer func() { <-sem }()
			var alive bool
			var latency time.Duration
			var reason string
			mode := "http"
			if testURL == "" {
				// TCP-only check: dial through p.Next to reach p's server
				mode = "tcp"
				alive, latency, reason = checkProxyTCPHealth(it.p)
			} else {
				// Deep check: dial through proxy to test URL
				alive, latency, reason = checkProxyHealth(it.p, host, port, useHTTP, path)
			}
			g.SetHealthObserved(it.key, alive, latency, mode, reason)
		}(it)
	}
	wg.Wait()

	// Broadcast this group's health snapshot to in-memory consumers (D14:
	// health is runtime state and must NOT be written back to the group config —
	// persisting it resurrected deleted groups and dropped healthMap on reload).
	snap := g.HealthSnapshot()
	db.NotifyGroupHealth(g.Name, snap)
	db.BumpRuntimeVersion("stats")
}

// checkGroupTest runs an immediate one-off test for every member of a group.
// Unlike the periodic checkGroupHealth, this uses SetHealthImmediate so the
// result is visible right away.
func checkGroupTest(g *config.ProxyGroup) {
	testURL := g.HealthCheckURL
	var host string
	var port int
	var useHTTP bool
	var path string
	if testURL != "" {
		host, port, useHTTP = parseTestURL(testURL)
		path = getTestPath(testURL)
	}

	members := g.GetMembers()
	var wg sync.WaitGroup
	sem := make(chan struct{}, healthCheckConcurrency)
	for _, m := range members {
		key := m.HealthKey()
		var p *config.Proxy
		if m.IsGroup {
			innerGroup, err := db.GetProxyGroup(m.Name)
			if err != nil || innerGroup == nil {
				g.SetHealthImmediateObserved(key, false, 0, "group", "group not found")
				continue
			}
			alive, latency, checked := config.SummarizeHealth(innerGroup.HealthSnapshot())
			if !checked {
				checkGroupHealth(innerGroup)
				alive, latency, checked = config.SummarizeHealth(innerGroup.HealthSnapshot())
			}
			if !checked {
				// Nothing measured yet: leave the nested member unchecked instead
				// of falsely reporting it dead.
				continue
			}
			g.SetHealthImmediateObserved(key, alive, latency, "group")
			continue
		}
		p = g.ResolveMember(m)

		if p == nil {
			g.SetHealthImmediate(key, false, 0)
			continue
		}
		if strings.EqualFold(p.Type, config.ProxyREJECT) {
			// REJECT is never a usable egress (D14).
			g.SetHealthImmediate(key, false, 0)
			continue
		}
		if strings.EqualFold(p.Type, config.ProxyDIRECT) && testURL == "" {
			// DIRECT needs a probe target; without a health-check URL there is
			// nothing to measure.
			g.SetHealthImmediate(key, true, 0)
			continue
		}

		wg.Add(1)
		select {
		case sem <- struct{}{}:
		case <-time.After(healthCheckTimeout):
			// 槽位超时未释放（检查路径挂死）：标记不健康并继续派发，
			// 避免 sem 阻塞导致整组测试停摆。
			g.SetHealthImmediate(key, false, 0)
			wg.Done()
			continue
		}
		go func(key string, p *config.Proxy) {
			defer wg.Done()
			defer func() { <-sem }()
			var alive bool
			var latency time.Duration
			var reason string
			mode := "http"
			if testURL == "" {
				mode = "tcp"
				alive, latency, reason = checkProxyTCPHealth(p)
			} else {
				alive, latency, reason = checkProxyHealth(p, host, port, useHTTP, path)
			}
			g.SetHealthImmediateObserved(key, alive, latency, mode, reason)
		}(key, p)
	}
	wg.Wait()

	// Broadcast this group's health snapshot to in-memory consumers (D14:
	// runtime state only — never write it back to the group config).
	snap := g.HealthSnapshot()
	db.NotifyGroupHealth(g.Name, snap)
}

// healthCheckBudget 返回该代理的健康检查预算。
// dialer 可通过 DialTimeoutAware 声明自己最坏握手耗时（如 h_tunnel 需要
// 3 次串行 HTTP HEAD），避免"慢但健康"的协议被统一的短超时误判为故障。
func healthCheckBudget(p *config.Proxy) time.Duration {
	budget := healthCheckTimeout
	if d, ok := dialer.NewDialer(p).(dialer.DialTimeoutAware); ok {
		if t := d.MaxDialTimeout(); t > budget {
			budget = t
		}
	}
	return budget
}

// checkProxyTCPHealth tests TCP connectivity to the proxy's own server.
func checkProxyTCPHealth(p *config.Proxy) (bool, time.Duration, string) {
	budget := healthCheckBudget(p)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	conn, err := dialer.DialToProxyContext(ctx, p)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			util.LogModuleWarn("main", "[HEALTH] %s: TCP check timed out after %s (dial cancelled)", p.Name, budget)
		}
		return false, 0, err.Error()
	}
	conn.Close()
	return true, time.Since(start), ""
}

func checkProxyHealth(p *config.Proxy, host string, port int, useHTTP bool, path string) (bool, time.Duration, string) {
	budget := healthCheckBudget(p)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	conn, err := dialer.ChainDialContext(ctx, p, host, port)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			util.LogModuleWarn("main", "[HEALTH] %s: deep check timed out after %s (dial cancelled)", p.Name, budget)
		}
		return false, 0, err.Error()
	}
	latency := time.Since(start)
	alive := true
	reason := ""

	// If HTTP URL, verify with a small GET (url-test style; some endpoints reject
	// HEAD). Any 2xx/3xx counts as reachable, matching Clash/Mihomo.
	if useHTTP {
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: phaethon-health\r\nConnection: close\r\n\r\n", path, host)

		buf := make([]byte, 512)
		n, err := conn.Read(buf)
		if (err != nil && err != io.EOF) || n < 12 {
			alive = false
			if err != nil && err != io.EOF {
				reason = err.Error()
			} else {
				reason = "short response"
			}
		} else if code := parseHTTPStatusCode(buf[:n]); code < 200 || code >= 400 {
			alive = false
			reason = fmt.Sprintf("HTTP status %d", code)
		}
	}

	conn.Close()
	if alive {
		return true, latency, ""
	}
	return false, latency, reason
}

// parseHTTPStatusCode extracts the numeric status from an HTTP/1.x status line.
func parseHTTPStatusCode(b []byte) int {
	line := string(b)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil || code < 100 || code > 599 {
		return 0
	}
	return code
}

func parseTestURL(url string) (host string, port int, useHTTP bool) {
	if strings.HasPrefix(url, "http://") {
		useHTTP = true
		url = strings.TrimPrefix(url, "http://")
	} else if strings.HasPrefix(url, "https://") {
		useHTTP = true
		port = 443
		url = strings.TrimPrefix(url, "https://")
	}

	// Remove path
	if idx := strings.Index(url, "/"); idx != -1 {
		url = url[:idx]
	}

	// Parse host:port using net.SplitHostPort for proper IPv6 support
	if h, p, err := net.SplitHostPort(url); err == nil {
		host = h
		port, _ = strconv.Atoi(p)
		return host, port, useHTTP
	}
	host = url
	if port == 0 {
		port = 80
	}
	return host, port, useHTTP
}

func getTestPath(url string) string {
	if idx := strings.Index(url, "://"); idx != -1 {
		url = url[idx+3:]
	}
	if idx := strings.Index(url, "/"); idx != -1 {
		return url[idx:]
	}
	return "/"
}

// ========== Subscription Refresh ==========

func startSubscriptionRefresh(subscriptions []*config.Subscription) chan struct{} {
	stop := make(chan struct{})

	var allSubs []*config.Subscription
	var refreshSubs []*config.Subscription
	for _, sub := range subscriptions {
		if !sub.IsEnabled() {
			continue
		}
		if sub.URL != "" {
			allSubs = append(allSubs, sub)
			if sub.Interval != nil && *sub.Interval > 0 {
				refreshSubs = append(refreshSubs, sub)
			}
		}
	}
	if len(allSubs) == 0 {
		return stop
	}

	// Find minimum interval for periodic refresh.
	var minInterval int
	if len(refreshSubs) > 0 {
		minInterval = *refreshSubs[0].Interval
		for _, sub := range refreshSubs[1:] {
			if *sub.Interval < minInterval {
				minInterval = *sub.Interval
			}
		}
	}

	go func() {
		// Initial refresh from network now that listeners are up. This replaces
		// any stale cached nodes loaded during startup without blocking it.
		// A startup fetch can lose the race against the data plane coming up
		// (rules/TUN/proxy groups). The DB fallback keeps stale nodes, but it
		// has no `dns:` section, so retry failed subscriptions quickly instead
		// of leaving proxy-server resolution on OS DNS until the next interval.
		var wg sync.WaitGroup
		var mu sync.Mutex
		var failed []*config.Subscription
		for _, sub := range allSubs {
			wg.Add(1)
			go func(sub *config.Subscription) {
				defer wg.Done()
				if err := refreshSubscription(sub); err != nil {
					mu.Lock()
					failed = append(failed, sub)
					mu.Unlock()
				}
			}(sub)
		}
		wg.Wait()
		for attempt := 1; attempt <= 5 && len(failed) > 0; attempt++ {
			select {
			case <-stop:
				return
			case <-time.After(30 * time.Second):
			}
			remaining := failed[:0]
			for _, sub := range failed {
				if err := refreshSubscription(sub); err != nil {
					remaining = append(remaining, sub)
				}
			}
			failed = remaining
		}
		if len(failed) > 0 {
			util.LogModuleWarn("system", "%d subscription(s) still failing after startup retries", len(failed))
		}

		if len(refreshSubs) == 0 {
			return
		}
		ticker := time.NewTicker(time.Duration(minInterval) * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				for _, sub := range refreshSubs {
					refreshSubscription(sub)
				}
			case <-stop:
				return
			}
		}
	}()

	return stop
}

// applySubscriptionResolvers installs the proxy-server nameservers declared by
// persisted subscriptions so node domains resolve correctly from the first dial.
func applySubscriptionResolvers(subs []*config.Subscription) {
	for _, s := range subs {
		if s == nil || s.DNS == nil {
			continue
		}
		if ns := s.DNS.ProxyServerNameservers(); len(ns) > 0 && s.Resolver == nil {
			s.Resolver = dialer.NewProxyResolver(ns, s.DNS.DefaultNameserver)
		}
	}
}

func refreshSubscription(sub *config.Subscription) error {
	// Pick up consumer-side overrides edited since startup so the runtime pool
	// keeps honoring them.
	if fresh, ferr := db.GetSubscription(sub.Name); ferr == nil && fresh != nil {
		sub.Overrides = fresh.Overrides
	}
	// Resolve proxy for subscription URL via rules
	subHost, subPort, _ := parseTestURL(sub.URL)
	req := config.NewConnectRequest("tcp", subHost, subPort)
	_, proxy, _, _ := db.ResolveMatch(req, "")

	var content string
	var err error
	var fromDB bool
	// Subscription endpoints are frequently mesh nodes serving certs from the
	// mesh CA, which the OS trust store does not contain.
	roots := identity.Current().RootCAs()
	if proxy != nil && proxy.Type != config.ProxyDIRECT && proxy.Type != config.ProxyREJECT {
		dialFunc := func(network, addr string) (net.Conn, error) {
			host, portStr, _ := net.SplitHostPort(addr)
			port, _ := strconv.Atoi(portStr)
			return dialer.ChainDial(proxy, host, port)
		}
		content, err = config.FetchSubscriptionWithUA(sub.URL, sub.UserAgent, dialFunc, roots)
	} else {
		content, err = config.FetchSubscriptionWithUA(sub.URL, sub.UserAgent, nil, roots)
	}

	var proxies []*config.Proxy
	if err != nil {
		// Network fetch failed, try database fallback
		util.LogModuleInfo("system", "subscription %s network fetch failed: %v, trying database fallback", sub.Name, err)
		proxiesMap, dbErr := db.GetSubscriptionNodes(sub.Name)
		if dbErr != nil || proxiesMap == nil {
			util.LogModuleInfo("system", "subscription %s database fallback failed: %v", sub.Name, dbErr)
			return fmt.Errorf("fetch subscription fail: %w", err)
		}
		proxies = make([]*config.Proxy, 0, len(proxiesMap))
		for _, p := range proxiesMap {
			proxies = append(proxies, p)
		}
		fromDB = true
		util.LogModuleInfo("system", "subscription %s refresh: using %d nodes from database", sub.Name, len(proxies))
	} else {
		p, clashDNS, parseErr := config.ParseSubscriptionWithDNS(content)
		if parseErr != nil {
			util.LogModuleInfo("system", "subscription %s parse failed: %v", sub.Name, parseErr)
			return fmt.Errorf("parse subscription fail: %w", parseErr)
		}
		if ns := clashDNS.ProxyServerNameservers(); len(ns) > 0 {
			// Provider node domains are frequently sinkholed for public resolvers.
			// The nameservers stay scoped to this subscription so one provider can
			// never answer for another provider's node hostnames.
			sub.Resolver = dialer.NewProxyResolver(ns, clashDNS.DefaultNameserver)
			sub.DNS = clashDNS
			if perr := db.PutSubscription(sub); perr != nil {
				util.LogModuleWarn("system", "persist subscription dns %s failed: %v", sub.Name, perr)
			}
		} else if sub.DNS != nil || sub.Resolver != nil {
			// The provider stopped declaring dns (or switched to a URI-only
			// subscription): drop the stale resolver so this subscription falls
			// back to system DNS instead of keeping a previous provider's DoH.
			sub.Resolver = nil
			sub.DNS = nil
			if perr := db.PutSubscription(sub); perr != nil {
				util.LogModuleWarn("system", "clear subscription dns %s failed: %v", sub.Name, perr)
			}
		}
		proxies = p
	}

	// Snapshot old active members per referencing group so they can be restored
	// when the node still exists in the refreshed pool. Runs for both the
	// network and the DB-fallback paths (D16: identical convergence).
	type groupActive struct {
		g      *config.ProxyGroup
		active string
	}
	var groups []groupActive
	refGroups, listErr := db.ListProxyGroupsBySubscription(sub.Name)
	if listErr != nil {
		util.LogModuleWarn("system", "list groups for sub %s failed: %v", sub.Name, listErr)
	} else {
		for _, g := range refGroups {
			groups = append(groups, groupActive{g: g, active: g.GetActiveMember()})
		}
	}

	if sub.Resolver == nil && sub.DNS != nil {
		if ns := sub.DNS.ProxyServerNameservers(); len(ns) > 0 {
			sub.Resolver = dialer.NewProxyResolver(ns, sub.DNS.DefaultNameserver)
		}
	}
	sub.SetNodes(proxies)
	if sub.SyncOverrides() {
		if perr := db.PutSubscription(sub); perr != nil {
			util.LogModuleWarn("system", "prune subscription overrides %s failed: %v", sub.Name, perr)
		}
	}
	if !fromDB {
		// Persist the freshly fetched pool; the DB fallback path is already there.
		sub.SubMu.RLock()
		if putErr := db.PutSubscriptionNodes(sub.Name, sub.SubProxies); putErr != nil {
			util.LogModuleWarn("system", "persist subscription nodes failed: %v", putErr)
		}
		sub.SubMu.RUnlock()
	}

	// Rebuild each group referencing this subscription. The active member is
	// preserved when the node still exists in the refreshed pool.
	// Members 是按需计算的，不需要预构建
	for _, ga := range groups {
		g := ga.g
		if ga.active != "" {
			found := false
			for _, m := range g.GetMembers() {
				if m.Name == ga.active {
					found = true
					break
				}
			}
			if !found {
				// All ActiveMember writes go through the locked setter (D16).
				_ = g.SetActiveMember("")
			}
		}
		if putErr := db.PutProxyGroup(g); putErr != nil {
			util.LogModuleWarn("system", "persist group %s failed: %v", g.Name, putErr)
		}
		util.LogModuleInfo("system", "group %s refreshed from sub %s: %d nodes, %d members", g.Name, sub.Name, len(sub.SubProxies), len(g.GetMembers()))
	}
	return nil
}
