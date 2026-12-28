package connlog

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/db"
)

const maxLogs = 500
const notifyDebounce = 3 * time.Second

// StatusActive marks an in-flight connection event: emitted as soon as the
// destination and rule match are known, updated in place at the terminal
// state (ok/fail/reject).
const StatusActive = "active"

type Event struct {
	Seq             uint64    `json:"seq"` // stable identity and creation order
	Rev             uint64    `json:"rev"` // global mutation revision; changes on create and every in-place update
	Time            time.Time `json:"time"`
	Inbound         string    `json:"inbound"`
	Protocol        string    `json:"protocol"`
	SrcAddr         string    `json:"srcAddr,omitempty"`
	SrcPort         int       `json:"srcPort,omitempty"`         // client source port (when known)
	OriginalDstAddr string    `json:"originalDstAddr,omitempty"` // Original destination before resolver redirection
	DstAddr         string    `json:"dstAddr"`                   // Rule-matched target (domain or IP)
	DstPort         int       `json:"dstPort"`
	DialAddr        string    `json:"dialAddr,omitempty"` // Actual dial target when it differs from DstAddr (DIRECT resolution, local serving)
	Proxy           string    `json:"proxy"`
	ActualProxy     string    `json:"actualProxy,omitempty"` // Actual proxy used (after group resolution)
	Mapping         string    `json:"mapping,omitempty"`
	Rule            string    `json:"rule,omitempty"`
	Status          string    `json:"status"`
	Error           string    `json:"error,omitempty"`
	TimeRange       string    `json:"timeRange,omitempty"`
	ConnID          string    `json:"connId,omitempty"` // links the event to an active-conn entry
	Via             string    `json:"via,omitempty"`    // mesh egress node ID when egress is the mesh network
	FwdKey          string    `json:"fwdKey,omitempty"` // forwarding 5-tuple key, stable across mesh hops (D-group correlation)
}

// FwdKey builds the cross-node correlation key for a forwarded flow. It must
// use the POST-SNAT forwarding view (VIP source) so every mesh hop computes
// the identical key for the same flow.
func FwdKey(srcAddr string, srcPort int, dstAddr string, dstPort int) string {
	return fmt.Sprintf("%s:%d>%s:%d", srcAddr, srcPort, dstAddr, dstPort)
}

// LogOption annotates an Event with fields the plain Log signature cannot
// carry without breaking every direct caller.
type LogOption func(*Event)

func WithConnID(id string) LogOption {
	return func(e *Event) { e.ConnID = id }
}

func WithSrcPort(p int) LogOption {
	return func(e *Event) { e.SrcPort = p }
}

// WithDialAddr records the address actually dialed, which differs from the
// rule-matched destination when DIRECT resolves a host or a local service is
// served in-process.
func WithDialAddr(addr string) LogOption {
	return func(e *Event) { e.DialAddr = addr }
}

func WithVia(v string) LogOption {
	return func(e *Event) { e.Via = v }
}

// WithFwdKey sets the cross-node correlation key explicitly. MeshDial
// supplies the inner 5-tuple (VIP source, fakeIP target) — identical on
// every hop — overriding the default display-view key built in Log.
func WithFwdKey(key string) LogOption {
	return func(e *Event) { e.FwdKey = key }
}

var (
	mu               sync.RWMutex
	logs             []Event
	nextSeq          uint64 = 1
	version          atomic.Uint64
	totalConnections uint64
	notifyTimer      *time.Timer
	notifyMu         sync.Mutex
)

func Log(inbound, protocol, srcAddr, originalDstAddr, dstAddr string, dstPort int, matchResult *config.MatchResult, status string, err error, opts ...LogOption) {
	e := Event{
		Time:            time.Now(),
		Inbound:         inbound,
		Protocol:        protocol,
		SrcAddr:         srcAddr,
		OriginalDstAddr: originalDstAddr,
		DstAddr:         dstAddr,
		DstPort:         dstPort,
		Status:          status,
	}
	if matchResult != nil {
		e.Proxy = matchResult.ProxyName
		e.ActualProxy = matchResult.ActualProxy
		e.Mapping = matchResult.Mapping
		e.TimeRange = matchResult.TimeRange
		e.Rule = matchResult.Rule
	}
	if err != nil {
		e.Error = err.Error()
	}
	for _, opt := range opts {
		opt(&e)
	}
	// FwdKey defaults to the recorded 5-tuple (display view); WithFwdSrc
	// replaces it with the post-SNAT forwarding view. Skipped when no source
	// port is known (e.g. TUN SYSTEM events) — the key would be meaningless.
	if e.FwdKey == "" && e.SrcPort > 0 {
		e.FwdKey = FwdKey(srcAddr, e.SrcPort, dstAddr, dstPort)
	}

	appendEvent(e)
}

// appendEvent stores a new event in the ring, assigns its identity (Seq) and
// the current mutation revision (Rev), and schedules a UI notification.
func appendEvent(e Event) uint64 {
	mu.Lock()
	e.Seq = nextSeq
	nextSeq++
	e.Rev = version.Add(1)
	logs = append(logs, e)
	if len(logs) > maxLogs {
		logs = logs[len(logs)-maxLogs:]
	}
	totalConnections++
	mu.Unlock()

	scheduleNotify()
	return e.Seq
}

// UpdateEvent mutates the stored event with the given Seq in place, keeping
// its identity and start time and bumping Rev so incremental clients receive
// the new version. Returns false when the event has already been evicted.
func UpdateEvent(seq uint64, mutate func(*Event)) bool {
	mu.Lock()
	found := false
	for i := len(logs) - 1; i >= 0; i-- {
		if logs[i].Seq == seq {
			mutate(&logs[i])
			logs[i].Seq = seq
			logs[i].Rev = version.Add(1)
			found = true
			break
		}
	}
	mu.Unlock()
	if found {
		scheduleNotify()
	}
	return found
}

func GetTotalConnections() uint64 {
	mu.RLock()
	defer mu.RUnlock()
	return totalConnections
}

func scheduleNotify() {
	notifyMu.Lock()
	defer notifyMu.Unlock()

	if notifyTimer != nil {
		return
	}

	notifyTimer = time.AfterFunc(notifyDebounce, func() {
		notifyMu.Lock()
		notifyTimer = nil
		notifyMu.Unlock()

		db.BumpRuntimeVersion("logs")
	})
}

func GetLogs() []Event {
	mu.RLock()
	defer mu.RUnlock()
	result := make([]Event, len(logs))
	copy(result, logs)
	return result
}

// GetLogsSince returns every event created or updated after the given global
// revision, in ascending Seq order, together with the current revision (the
// cursor the caller should use next). A revision newer than the live counter
// means the caller's cursor predates a process restart: a full snapshot is
// returned with stale=true so the client can resync.
func GetLogsSince(rev uint64) (result []Event, current uint64, stale bool) {
	mu.RLock()
	defer mu.RUnlock()
	current = version.Load()
	if rev > current {
		out := make([]Event, len(logs))
		copy(out, logs)
		return out, current, true
	}
	for _, e := range logs {
		if e.Rev > rev {
			result = append(result, e)
		}
	}
	return result, current, false
}

func GetVersion() uint64 {
	return version.Load()
}
