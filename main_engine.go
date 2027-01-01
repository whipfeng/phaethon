package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"phaethon/admin"
	"phaethon/config"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/handler"
	"phaethon/identity"
	"phaethon/mesh"
	"phaethon/p2p"
	"phaethon/tun"
	"phaethon/util"
)

// startEngine creates and starts the engine.
// The gVisor netstack (with DNS hijacker) is always started when there is a config,
// so that proxy servers (Mode B) can use netstack sockets for DNS and connections.
// When TUN is enabled, the TUN device and OS routes are also set up.
// If meshMgr is non-nil, it is wired to the engine immediately after start.
// If adminHandler is non-nil, it is set for direct connection handling (bypasses OS network stack).
// Returns: (*tun.Manager, *mesh.Netstack, *handler.ConnectionHandler, error).
// A non-nil error means a required data-plane component failed to initialize;
// the caller must exit so the watchdog retries instead of running a
// half-initialized worker (the QG 2026-11-15 17:27 failure mode: mesh/P2P up,
// TUN/DNS dead, no egress for LAN clients).
func startEngine(meshMgr *mesh.MeshManager, meshConfig *config.MeshConfig, adminHandler *admin.AdminServer) (*tun.Manager, *mesh.Netstack, *handler.ConnectionHandler, error) {
	// Load TUN config directly from database
	tunConfig, err := db.GetTUNConfig()
	if err != nil {
		util.LogModuleWarn("engine", "failed to load TUN config: %v, defaulting to disabled", err)
		tunConfig = nil
	}

	tunEnabled := tunConfig != nil && tunConfig.IsEnabled()
	bypassSupported := tun.BypassGatewaySupported()
	bypassRequested := tunConfig != nil && tunConfig.IsBypassGateway()
	util.LogModuleInfo("system", "[STARTUP] startEngine: tunConfig=%v tun.enabled=%v bypass=%v bypassSupported=%v dhcp=%v meshMgr=%v", tunConfig != nil, tunEnabled, bypassRequested && bypassSupported, bypassSupported, tunConfig != nil && tunConfig.IsDHCPEnabled(), meshMgr != nil)
	if bypassRequested && !bypassSupported {
		util.LogModuleWarn("engine", "bypass-gateway requested but not supported on %s; ignoring (Linux only)", runtime.GOOS)
	}

	// Always attempt residual cleanup: a previous crash can leave routes, DNS
	// or a persisted Windows adapter even when TUN is now disabled. Cleanup
	// only touches artifacts that belong to this deployment (D19).
	// Safe because the worker holds the instance lock here: no other instance
	// can be alive for this data directory.
	tun.CleanupResidual()

	// TUN device availability check (only needed when TUN is enabled)
	if tunEnabled && !tun.Available() {
		util.LogModuleWarn("engine", "TUN enabled but not available on this platform, falling back to TUN-disabled mode for mesh")
		tunEnabled = false
	}

	if tunEnabled {
		util.LogModuleInfo("engine", "TUN enabled, initializing engine...")
	} else {
		util.LogModuleInfo("engine", "TUN disabled, starting gVisor netstack for mesh...")
	}

	engine := tun.NewManager()
	engine.SetDataDir(dataDir)

	// Create and set the netstack before starting the engine
	ns := mesh.NewNetstack()
	engine.SetNetstack(ns)

	// TUN source table: readLoop registers pre-SNAT source IPs so accepted
	// flows can display the original client address (Input-chain SNAT rewrites
	// them to the VIP inside the netstack).
	tunSrcTable := mesh.NewTUNSrcTable()
	ns.SetTUNSrcTable(tunSrcTable)
	engine.SetTUNSrcTable(tunSrcTable)

	// Configure mesh addresses before Start()
	if meshMgr.GetSubnet() != "" {
		if _, subnet, err := net.ParseCIDR(meshMgr.GetSubnet()); err == nil {
			if err := engine.ConfigureMeshAddresses(subnet); err != nil {
				util.LogModuleWarn("engine", "failed to configure mesh addresses: %v", err)
			}
		}
	}

	// Start the gVisor netstack (always runs, regardless of TUN switch)
	// This sets up WriteLoopDevice and starts the netstack core.
	if err := engine.StartStack(); err != nil {
		util.LogModuleError("engine", "Netstack start failed: %v", err)
		engine.Stop()
		return nil, nil, nil, fmt.Errorf("netstack start: %w", err)
	}
	util.LogModuleInfo("engine", "gVisor netstack started")

	// Start TUN device if enabled (optional, can be hot-reloaded later).
	// TUN failure must not take the mesh down: P2P/mesh transit, the in-stack
	// DNS hijacker and the admin API all work without the host TUN device.
	// Keep the worker alive in a *visible* degraded mesh-only state and retry
	// StartTUN in the background. A hard worker restart adds nothing here: the
	// retry re-runs the same TUN init in-process after CleanupResidual, while a
	// restart would only flap every mesh session. Core netstack/DNS failures
	// (StartStack/BindNetstack/DNS) remain fail-fast above because mesh itself
	// cannot work without them.
	if tunEnabled {
		util.LogModuleInfo("system", "[STARTUP] TUN start begin")
		if err := engine.StartTUN(); err != nil {
			util.LogModuleWarn("system", "[STARTUP] TUN failed: %v; mesh stays up, health loop will retry", err)
		} else {
			util.LogModuleInfo("system", "[STARTUP] TUN start ok running=%v", engine.IsTUNRunning())
		}
	} else {
		util.LogModuleInfo("system", "[STARTUP] TUN disabled by config")
	}

	// Wire mesh to engine immediately after start.
	// This must happen here (not in run()) because engine.StartStack() may block
	// on Windows in later steps, preventing run() from reaching the wiring code.
	var connHandler *handler.ConnectionHandler
	{
		// Create Mode B connection tracking table early (needed by dialer functions)
		modeBTable := mesh.NewModeBTable()

		// Bind mesh's DNS hijacker to the netstack.
		// This must happen after engine.StartStack() (netstack is ready) and before
		// any DNS queries are made.
		util.LogModuleInfo("engine", "[DNS-INIT] About to bind DNS hijacker, dnsHijacker=%v, fakeIPPool=%v", meshMgr.GetDNSHijacker() != nil, meshMgr.GetFakeIPPool() != nil)
		ns.SetDNSHijacker(meshMgr.GetDNSHijacker(), meshMgr.GetFakeIPPool())
		if err := ns.BindNetstack(); err != nil {
			util.LogModuleError("engine", "Failed to bind DNS hijacker to netstack: %v", err)
			engine.Stop()
			return nil, nil, nil, fmt.Errorf("bind DNS hijacker: %w", err)
		}
		util.LogModuleInfo("system", "[STARTUP] DNS bind ok")
		// Retry the listener bind: a worker restart can race the previous
		// netstack/port release. A failed start here used to leave DNS dead
		// until the next manual restart (QG 2026-11-15 17:27).
		var dnsErr error
		for attempt := 1; attempt <= 3; attempt++ {
			if dnsErr = ns.StartDNSHijacker(); dnsErr == nil {
				break
			}
			util.LogModuleError("engine", "Failed to start DNS hijacker (attempt %d/3): %v", attempt, dnsErr)
			time.Sleep(time.Second)
		}
		if dnsErr != nil {
			util.LogModuleError("system", "[STARTUP] DNS start failed after 3 attempts: %v; exiting for watchdog retry", dnsErr)
			engine.Stop()
			return nil, nil, nil, fmt.Errorf("start DNS hijacker: %w", dnsErr)
		}
		util.LogModuleInfo("system", "[STARTUP] DNS start ok")
		util.LogModuleInfo("engine", "[DNS-INIT] DNS hijacker bound and started")

		// Register the domain resolver callback for mesh DNS resolution
		ns.SetDNSDomainResolver(meshMgr.ResolveDomainSubnet)

		// Wire Mode B (SOCKS5) netstack callbacks: DNS resolution and connection
		// dialing go through the netstack, which routes via loopback to the
		// hijacker/forwarder.
		dialer.GlobalNetstackDialWithModeBFunc = func(network, addr string, clientAddr string, inbound string, mapping *config.Mapping) (net.Conn, error) {
			return ns.NetDialWithModeB(network, addr, clientAddr, inbound, mapping, modeBTable)
		}
		dialer.GlobalNetstackDialWithModeBContextFunc = func(ctx context.Context, network, addr string, clientAddr string, inbound string, mapping *config.Mapping) (net.Conn, error) {
			return ns.NetDialWithModeBContext(ctx, network, addr, clientAddr, inbound, mapping, modeBTable)
		}
		dialer.GlobalNetstackDialV2Func = ns.NetDialV2
		dialer.GlobalDNSResolverFunc = ns.ResolveDomain
		dialer.GlobalRemoteDNSResolverFunc = ns.ResolveDomainViaDNS
		dialer.GlobalMeshEgressFunc = ns.MeshEgressNode

		// Set netstack reference FIRST to close the race where P2P receives mesh
		// frames before meshMgr.Start() is called below.
		meshMgr.SetNetstack(ns)

		meshVIP := meshMgr.GetVIP()
		allVIPs := meshMgr.GetAllVIPs()

		// Phase 2: Mesh interceptor retired - all traffic goes through netstack routing
		// Tunnel NICs handle IPIP encapsulation, route table directs traffic appropriately
		ns.SetMeshConfig(allVIPs)

		// Share Mode B table globally and with netstack
		ns.SetModeBTable(modeBTable)
		dialer.GlobalModeBTable = modeBTable

		ns.SetLocalMeshNodeID(meshMgr.GetNodeID())

		// Create and set connection handler for TCP/UDP connection processing
		// Convert allVIPs slice to map for ConnectionHandler
		localMeshVIPsMap := make(map[string]bool)
		for _, vip := range allVIPs {
			localMeshVIPsMap[vip.String()] = true
		}

		nodeSubnet := meshMgr.GetNodeSubnet()
		connHandler = handler.NewConnectionHandler(handler.ConnectionHandlerConfig{
			FakeIP:            meshMgr.GetFakeIPPool(),
			LocalMeshNodeID:   meshMgr.GetNodeID(),
			LocalMeshVIPs:     localMeshVIPsMap,
			AdminHandler:      adminHandler,
			ModeBTable:        modeBTable,
			TUNConfig:         tunConfig,
			MeshNetwork:       meshMgr.GetNetwork(),
			IsMeshIP:          ns.IsMeshIP,
			IsMeshUnreachable: ns.IsMeshUnreachable,
			// Local console/SSH services accept only this node's own subnet.
			IsLocalSubnetIP:  func(ip net.IP) bool { return nodeSubnet != nil && nodeSubnet.Contains(ip) },
			ResolveForDirect: engine.ResolveForDirect,
			LocalConsoleAddr: mesh.ConsoleAddrForSubnet(meshMgr.GetNodeSubnet()),
		})

		// E2E mode is a first-class MeshConfig field (e2e-mode, DB). The legacy
		// env/marker switches are read only when the DB value is absent and are
		// migrated once; after that the DB is authoritative.
		legacyMode := legacyE2EMode()
		e2eMode, e2eSource := meshConfig.ResolveE2EMode(legacyMode, identity.Current() != nil)
		// Persist legacy intent and the identity-deployed secure default. The
		// no-identity off default is deliberately not persisted: a node enrolled
		// later must still resolve to required.
		shouldPersist := e2eSource == "legacy" || (e2eSource == "default" && e2eMode == config.E2EModeRequired)
		if shouldPersist {
			meshConfig.E2EMode = e2eMode
			if err := db.PutMeshConfig(meshConfig); err != nil {
				util.LogModuleWarn("e2e", "persist e2e-mode=%s (source=%s) failed: %v", e2eMode, e2eSource, err)
			} else {
				util.LogModuleInfo("e2e", "[E2E] persisted e2e-mode=%s (source=%s)", e2eMode, e2eSource)
			}
		} else if e2eSource == "db" && legacyMode != "" {
			util.LogModuleWarn("e2e", "[E2E] ignoring legacy switch %q; config e2e-mode=%s is authoritative", legacyMode, e2eMode)
		}
		util.LogModuleInfo("e2e", "[E2E] mode=%s source=%s", e2eMode, e2eSource)
		if e2eMode != config.E2EModeOff {
			if err := meshMgr.EnableE2E(e2eMode == config.E2EModeRequired); err != nil {
				util.LogModuleWarn("e2e", "E2E enable failed: %v", err)
			} else if connHandler != nil {
				connHandler.SetE2EHandler(meshMgr)
			}
		}

		// Set up forwarder callbacks directly on netstack
		ns.SetCallbacks(&mesh.ForwarderCallbacks{
			HandleTCPConn: func(conn net.Conn, srcAddr string, srcPort int, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping) {
				if connHandler != nil {
					connHandler.HandleTCPConn(conn, srcAddr, srcPort, dstAddr, dstPort, inbound, modeBMapping)
				}
			},
			HandleUDPConn: func(conn net.Conn, srcAddr, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping) {
				if connHandler != nil {
					connHandler.HandleUDPConn(conn, srcAddr, dstAddr, dstPort, inbound, modeBMapping)
				}
			},
			LookupModeB: func(proto int, dstIP net.IP, dstPort, srcPort uint16) (string, string, *config.Mapping) {
				if modeBTable != nil {
					return modeBTable.LookupByDst(byte(proto), dstIP, dstPort, srcPort)
				}
				return "", "", nil
			},
			IsMeshIP: ns.IsMeshIP,
			StatsNotify: func() {
				// Stats notification handled by netstack internally
			},
		})
		util.LogModuleInfo("engine", "Connection handler and callbacks set on netstack")

		// Set up mesh DNS allocator (gateway allocates fakeIPs from local pool)
		meshMgr.DNSAllocator = func(domain string) (net.IP, error) {
			return meshMgr.GetFakeIPPool().Lookup(domain), nil
		}

		meshMgr.Start(ns, p2p.GlobalP2PManager)

		// Configure netstack with mesh manager (Link NICs + RouteSelector).
		// Mesh-internal classification is ownership-based (assigned node
		// subnets from the LSDB), not a configured pool: node subnets may be
		// planned as arbitrary, non-contiguous CIDRs.
		ns.SetMeshManager(meshMgr)
		util.LogModuleInfo("engine", "Mesh manager configured on netstack (Link NICs + RouteSelector)")

		util.LogModuleInfo("engine", "Mesh wired to engine (vip=%s allVIPs=%v tunEnabled=%v)", meshVIP, allVIPs, tunEnabled)
	}

	go tunHealthLoop(engine)

	return engine, ns, connHandler, nil
}

// legacyE2EMode reads the pre-config E2E switches (env first, then the marker
// files) for a one-time migration into MeshConfig.e2e-mode. It returns "" when
// none is present.
func legacyE2EMode() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PHAETHON_E2E"))); v != "" {
		switch v {
		case "0", config.E2EModeOff:
			return config.E2EModeOff
		case config.E2EModeRequired:
			return config.E2EModeRequired
		}
		if os.Getenv("PHAETHON_E2E_REQUIRED") == "1" {
			return config.E2EModeRequired
		}
		return config.E2EModeOptional
	}
	if _, err := os.Stat("e2e.required"); err == nil {
		return config.E2EModeRequired
	}
	if _, err := os.Stat("e2e.enable"); err == nil {
		return config.E2EModeOptional
	}
	return ""
}

// tunHealthLoop keeps the host TUN healthy for the lifetime of the worker:
//
//   - operator intent is disabled: stop any running TUN and idle (the loop
//     stays alive so a later admin enable is monitored again);
//   - TUN claimed running but the interface disappeared at runtime (external
//     delete, driver reset): mark degraded, StopTUN/StartTUN to recreate it;
//   - TUN not running and intent enabled: recover a stopped netstack first,
//     then retry StartTUN with backoff.
//
// Mesh/P2P/DNS keep running throughout; the loop never restarts the worker,
// so a TUN problem cannot flap the mesh.
func tunHealthLoop(engine *tun.Manager) {
	backoff := 2 * time.Second
	for {
		time.Sleep(5 * time.Second)
		if !engine.DesiredTUNEnabled() {
			if engine.IsTUNRunning() {
				_ = engine.StopTUN()
			}
			backoff = 2 * time.Second
			continue
		}
		if engine.IsTUNRunning() {
			name := engine.TUNDeviceName()
			reason := ""
			switch {
			case engine.TUNReadLoopDead():
				reason = "TUN read loop exited at runtime"
			case name == "":
				reason = "TUN device handle lost at runtime"
			default:
				exists, err := tun.InterfaceExists(name)
				if err != nil {
					// Enumeration failure is NOT absence. At RLIMIT_NOFILE the
					// netlink socket cannot be created; treating that as
					// "interface gone" made the loop destroy a healthy TUN
					// (QG 2026-11-20). Keep the device and re-check next tick.
					util.LogModuleWarn("tun", "[TUN] interface check failed, keeping TUN: %v", err)
					continue
				}
				if exists {
					issue, detail := engine.VerifyTUNState()
					switch issue {
					case tun.TUNStateOK:
						backoff = 2 * time.Second
						continue
					case tun.TUNStateAddrMissing, tun.TUNStateRouteMissing:
						// The adapter is still ours but the OS dropped the IP or
						// split routes (PnP reset, netsh flush, another VPN).
						// Re-apply in place so a transient flush does not flap
						// every mesh session.
						if rerr := engine.RepairTUNState(); rerr == nil {
							util.LogModuleWarn("tun", "[TUN] %s; re-applied address/routes in place", detail)
							backoff = 2 * time.Second
							continue
						} else {
							reason = fmt.Sprintf("%s; in-place repair failed: %v", detail, rerr)
						}
					case tun.TUNStateIdentityChanged:
						reason = detail
					case tun.TUNStateInterfaceGone:
						reason = "TUN interface disappeared at runtime"
					default:
						reason = fmt.Sprintf("TUN runtime state check returned %s", issue)
					}
				} else {
					reason = "TUN interface disappeared at runtime"
				}
			}
			engine.MarkTUNDegraded(reason)
			util.LogModuleError("tun", "[TUN] %s; recreating", reason)
			if err := engine.StopTUN(); err != nil {
				util.LogModuleError("tun", "[TUN] stop after disappearance failed: %v", err)
			}
		}
		err := ensureTUNStack(engine)
		if err == nil {
			err = engine.StartTUN()
		}
		if err == nil {
			util.LogModuleWarn("tun", "[TUN] recovered; LAN egress restored")
			backoff = 2 * time.Second
			continue
		}
		if backoff == 2*time.Second {
			util.LogModuleError("tun", "[TUN] retry failed (mesh still up): %v", err)
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func ensureTUNStack(engine *tun.Manager) error {
	if engine.IsEnabled() {
		return nil
	}
	if err := engine.StartStack(); err != nil {
		return fmt.Errorf("start stack before TUN: %w", err)
	}
	util.LogModuleWarn("tun", "[TUN] netstack recovered")
	return nil
}

// emitProtocolMsg writes a JSON line to stdout for the watchdog to read.
// Only used when running as a worker child (PHAETHON_WORKER=1).
// Returns false when the write fails, which means the watchdog is gone and the
// read end of this pipe has been closed — the worker's parent-death signal.
func emitProtocolMsg(msg interface{}) bool {
	data, err := json.Marshal(msg)
	if err != nil {
		return true
	}
	if _, err := fmt.Fprintln(os.Stdout, string(data)); err != nil {
		return false
	}
	return true
}

// startWorkerHeartbeat sends periodic heartbeat messages to the watchdog.
// Called at worker startup (before ready) so the pipe doubles as an early
// parent-death detector during long initialization.
//
// The same pipe doubles as the parent-death detector: the watchdog holds the
// read end, so a dead watchdog makes this write fail (EPIPE on Unix, broken
// pipe on Windows). That is event-driven and thread-independent, unlike
// PR_SET_PDEATHSIG which is bound to the forking thread and can fire while the
// watchdog is still alive (observed on jf: worker SIGTERMed ~12s after start).
func startWorkerHeartbeat() {
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if !emitProtocolMsg(map[string]bool{"heartbeat": true}) {
				util.LogModuleWarn("main", "worker: watchdog pipe closed, shutting down")
				os.Exit(0)
			}
		}
	}()
}
