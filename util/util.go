package util

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
)

// Sha224Hex computes SHA-224 hex string (56 chars)
func Sha224Hex(input string) string {
	h := sha256.New224()
	h.Write([]byte(input))
	return hex.EncodeToString(h.Sum(nil))
}

// CloseWriteOrClose signals end-of-stream to the peer of dst: CloseWrite when
// supported (preserves the reverse direction, keeps half-close semantics),
// plain Close as a fallback for connections without half-close support.
func CloseWriteOrClose(dst net.Conn) {
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	} else {
		dst.Close()
	}
}

// Relay bidirectionally copies data between two connections.
// A clean EOF on one side propagates via CloseWrite (half-close semantics);
// any real read/write error hard-closes both sides so the blocked reverse
// direction unblocks and the caller's deferred cleanup runs.
func Relay(left, right net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	laddr, raddr := connPairAddrs(left, right)

	copy := func(dir string, dst, src net.Conn) {
		defer wg.Done()
		n, err := io.Copy(dst, src)
		if err == nil {
			LogModuleDebug("relay", "[%s<->%s] %s io.Copy done bytes=%d (EOF), half-closing dst",
				laddr, raddr, dir, n)
			CloseWriteOrClose(dst)
		} else {
			LogModuleInfo("relay", "[%s<->%s] %s io.Copy fail bytes=%d err=%v, closing both",
				laddr, raddr, dir, n, err)
			left.Close()
			right.Close()
		}
	}

	go copy("right->left", left, right)
	go copy("left->right", right, left)

	wg.Wait()
}

// connPairAddrs 返回两端描述串：local<->remote 摘要，用于 relay 日志关联。
func connPairAddrs(left, right net.Conn) (string, string) {
	l := connAddrSummary(left)
	r := connAddrSummary(right)
	return l, r
}

func connAddrSummary(c net.Conn) string {
	if c == nil {
		return "<nil>"
	}
	la, ra := "", ""
	if a := c.LocalAddr(); a != nil {
		la = a.String()
	}
	if a := c.RemoteAddr(); a != nil {
		ra = a.String()
	}
	return la + "|" + ra
}

// RelayWithRateLimit relays with rate limiting. Same direction policy as Relay.
func RelayWithRateLimit(left, right net.Conn, upLimiter, downLimiter *config.RateLimiter) {
	if upLimiter == nil && downLimiter == nil {
		Relay(left, right)
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	laddr, raddr := connPairAddrs(left, right)

	rateCopy := func(dir string, dst, src net.Conn, limiter *config.RateLimiter) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		var total int64
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if limiter != nil {
					delay := limiter.Schedule(n)
					if delay > 0 {
						time.Sleep(delay)
					}
				}
				_, werr := dst.Write(buf[:n])
				total += int64(n)
				if werr != nil {
					LogModuleInfo("relay", "[%s<->%s] %s write fail bytes=%d err=%v, closing both",
						laddr, raddr, dir, total, werr)
					left.Close()
					right.Close()
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					LogModuleDebug("relay", "[%s<->%s] %s EOF bytes=%d, half-closing dst",
						laddr, raddr, dir, total)
					CloseWriteOrClose(dst)
				} else {
					LogModuleInfo("relay", "[%s<->%s] %s read fail bytes=%d err=%v, closing both",
						laddr, raddr, dir, total, err)
					left.Close()
					right.Close()
				}
				return
			}
		}
	}

	go rateCopy("left->right", right, left, upLimiter)   // left→right = upstream
	go rateCopy("right->left", left, right, downLimiter) // right→left = downstream

	wg.Wait()
}

// GenerateSelfSignedCert generates a self-signed TLS certificate.
func GenerateSelfSignedCert() (tls.Certificate, error) {
	return GenerateSelfSignedCertForHosts()
}

// GenerateSelfSignedCertForHosts generates a self-signed certificate that
// carries the given DNS names / IPs as SAN (and the first one as CN), so
// clients that check the certificate hostname against their SNI still pass.
func GenerateSelfSignedCertForHosts(hosts ...string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"Phaethon"},
		},
		NotBefore: time.Now().Add(-time.Hour),
		NotAfter:  time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:  x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
	}

	for _, h := range hosts {
		h = strings.TrimSuffix(strings.TrimSpace(h), ".")
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, strings.ToLower(h))
		}
	}
	switch {
	case len(template.DNSNames) > 0:
		template.Subject.CommonName = template.DNSNames[0]
	case len(template.IPAddresses) > 0:
		template.Subject.CommonName = template.IPAddresses[0].String()
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}

	return tls.Certificate{
		Certificate: [][]byte{certDER},
		PrivateKey:  key,
	}, nil
}

func Min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ReadLine reads a single line (up to '\n') from r and returns the line content
// without the trailing newline or carriage return. Returns io.EOF on empty read.
func ReadLine(r io.Reader) (string, error) {
	var buf [4096]byte
	var line []byte
	for {
		n, err := r.Read(buf[:])
		if n == 0 {
			if err != nil {
				if len(line) == 0 {
					return "", err
				}
				return string(line), nil // return partial line on EOF
			}
			continue
		}
		for i := 0; i < n; i++ {
			if buf[i] == '\n' {
				line = append(line, buf[:i]...)
				// Strip trailing \r if present
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				return string(line), nil
			}
		}
		line = append(line, buf[:n]...)
		if len(line) > 65536 {
			return "", fmt.Errorf("readline: line too long")
		}
	}
}

// Logger helper
type LogLevel int

const (
	LogLevelDebug LogLevel = iota
	LogLevelInfo
	LogLevelWarn
	LogLevelError
)

var currentLogLevel atomic.Int32

// Module-level log control
var (
	moduleLogLevels   = make(map[string]LogLevel)
	moduleLogLevelsMu sync.RWMutex
)

func init() {
	// Silent by default: every module inherits the global Error level, so a
	// stock deployment writes (almost) nothing — sensitive environments do
	// not leak topology/behavior through logs. Raise selectively when
	// debugging via PHAETHON_LOG_MODULES (env) or the console's per-module
	// log-level page (/api/log/modules); the upgrade audit trail
	// (data/logs/upgrade.log) is level-independent and always written.
	currentLogLevel.Store(int32(LogLevelError))
}

// AppFileBase returns the running binary's base name without the .exe
// suffix. On-disk artifact names (data/log/cache namespaces) derive from it,
// so a renamed deployment (sensitive environment) leaves no product-name
// trace. Falls back to the historical name when the path is unavailable.
func AppFileBase() string {
	exe, err := os.Executable()
	if err != nil {
		return "phaethon"
	}
	return strings.TrimSuffix(filepath.Base(exe), ".exe")
}

// SetModuleLogLevel sets the log level for a specific module.
// Modules: "tun", "mesh", "route", "ipip", "p2p", "nat", etc.
func SetModuleLogLevel(module string, level LogLevel) {
	moduleLogLevelsMu.Lock()
	defer moduleLogLevelsMu.Unlock()
	moduleLogLevels[module] = level
}

// GetModuleLogLevel gets the log level for a specific module.
// Returns the module level if set, otherwise the global level.
func GetModuleLogLevel(module string) LogLevel {
	moduleLogLevelsMu.RLock()
	defer moduleLogLevelsMu.RUnlock()
	if level, ok := moduleLogLevels[module]; ok {
		return level
	}
	return LogLevel(currentLogLevel.Load())
}

// ParseModuleLogLevels parses a comma-separated list of module=level pairs.
// Example: "tun=debug,mesh=info,route=debug"
func ParseModuleLogLevels(config string) {
	moduleLogLevelsMu.Lock()
	defer moduleLogLevelsMu.Unlock()
	for _, pair := range strings.Split(config, ",") {
		parts := strings.SplitN(strings.TrimSpace(pair), "=", 2)
		if len(parts) != 2 {
			continue
		}
		module := strings.TrimSpace(parts[0])
		levelStr := strings.TrimSpace(strings.ToLower(parts[1]))
		var level LogLevel
		switch levelStr {
		case "debug":
			level = LogLevelDebug
		case "info":
			level = LogLevelInfo
		case "warn":
			level = LogLevelWarn
		case "error":
			level = LogLevelError
		default:
			continue
		}
		moduleLogLevels[module] = level
	}
}

// ListModuleLogLevels returns a snapshot of all configured module log levels.
func ListModuleLogLevels() map[string]LogLevel {
	moduleLogLevelsMu.RLock()
	defer moduleLogLevelsMu.RUnlock()
	result := make(map[string]LogLevel, len(moduleLogLevels))
	for k, v := range moduleLogLevels {
		result[k] = v
	}
	return result
}

// LogLevelString returns the string representation of a LogLevel.
func LogLevelString(level LogLevel) string {
	switch level {
	case LogLevelDebug:
		return "debug"
	case LogLevelInfo:
		return "info"
	case LogLevelWarn:
		return "warn"
	case LogLevelError:
		return "error"
	default:
		return "unknown"
	}
}

// ParseLogLevel parses a string into a LogLevel.
func ParseLogLevel(s string) (LogLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LogLevelDebug, true
	case "info":
		return LogLevelInfo, true
	case "warn":
		return LogLevelWarn, true
	case "error":
		return LogLevelError, true
	default:
		return LogLevelInfo, false
	}
}

// GlobalLogLevel returns the current global log level.
func GlobalLogLevel() LogLevel {
	return LogLevel(currentLogLevel.Load())
}

// RotatingFileWriter implements io.Writer with size-based log rotation.
// When the file exceeds maxSize, it renames to .old and starts fresh.
type RotatingFileWriter struct {
	mu      sync.Mutex
	file    *os.File
	path    string
	maxSize int64
	curSize int64
}

// NewRotatingFileWriter creates a rotating file writer.
// maxSize is in bytes (e.g., 10*1024*1024 for 10MB).
func NewRotatingFileWriter(path string, maxSize int64) (*RotatingFileWriter, error) {
	w := &RotatingFileWriter{
		path:    path,
		maxSize: maxSize,
	}
	if err := w.openFile(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RotatingFileWriter) openFile() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.file = f
	w.curSize = info.Size()
	return nil
}

func (w *RotatingFileWriter) Write(p []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	// Check if rotation needed
	if w.curSize+int64(len(p)) > w.maxSize {
		w.rotate()
	}

	// If file is nil (rotation failed), write to stderr as fallback
	if w.file == nil {
		return fmt.Fprintf(os.Stderr, "[LOG-FALLBACK] %s", string(p))
	}

	n, err = w.file.Write(p)
	if err != nil {
		// Write failed, try to reopen
		fmt.Fprintf(os.Stderr, "[LOG] write failed: %v, attempting reopen\n", err)
		w.file.Close()
		w.file = nil
		if openErr := w.openFile(); openErr != nil {
			fmt.Fprintf(os.Stderr, "[LOG] reopen after write failure: %v\n", openErr)
			return 0, openErr
		}
		// Retry write
		n, err = w.file.Write(p)
	}
	w.curSize += int64(n)
	return n, err
}

func (w *RotatingFileWriter) rotate() {
	if w.file != nil {
		w.file.Close()
	}
	// Remove old backup and rename current to .old
	oldPath := w.path + ".old"
	if err := os.Remove(oldPath); err != nil && !os.IsNotExist(err) {
		// Log error but continue - old file might not exist
		fmt.Fprintf(os.Stderr, "[LOG] remove old log failed: %v\n", err)
	}
	if err := os.Rename(w.path, oldPath); err != nil {
		// Critical error - log to stderr
		fmt.Fprintf(os.Stderr, "[LOG] rotate log failed: %v\n", err)
		// Try to reopen the original file
		if err := w.openFile(); err != nil {
			fmt.Fprintf(os.Stderr, "[LOG] reopen log failed: %v\n", err)
			w.file = nil
		}
		return
	}
	// Open new file
	if err := w.openFile(); err != nil {
		fmt.Fprintf(os.Stderr, "[LOG] open new log failed: %v\n", err)
		w.file = nil
	}
}

func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		return w.file.Close()
	}
	return nil
}

var Logger = log.New(log.Writer(), "[phaethon] ", log.LstdFlags)

// SetupLogFile configures logging to a rotating file.
// Call this early in main() if file logging is desired.
// logFileWriter 单例：主日志写入器（LogFileHealth 读取其健康状态）。
var (
	logFileWriter *RotatingFileWriter
	logFileMu     sync.RWMutex
)

func SetupLogFile(path string, maxSizeMB int64) error {
	maxSize := maxSizeMB * 1024 * 1024
	w, err := NewRotatingFileWriter(path, maxSize)
	if err != nil {
		return err
	}
	logFileMu.Lock()
	logFileWriter = w
	logFileMu.Unlock()
	Logger.SetOutput(w)
	return nil
}

func SetLogLevel(level LogLevel) {
	currentLogLevel.Store(int32(level))
}

func LogInfo(format string, v ...interface{}) {
	if LogLevel(currentLogLevel.Load()) <= LogLevelInfo {
		Logger.Printf("[INFO] "+format, v...)
	}
}

func LogWarn(format string, v ...interface{}) {
	if LogLevel(currentLogLevel.Load()) <= LogLevelWarn {
		Logger.Printf("[WARN] "+format, v...)
	}
}

// Module-level logging functions
func LogModuleDebug(module string, format string, v ...interface{}) {
	if GetModuleLogLevel(module) <= LogLevelDebug {
		Logger.Printf("[DEBUG] [%s] "+format, append([]interface{}{module}, v...)...)
	}
}

func LogModuleInfo(module string, format string, v ...interface{}) {
	if GetModuleLogLevel(module) <= LogLevelInfo {
		Logger.Printf("[INFO] [%s] "+format, append([]interface{}{module}, v...)...)
	}
}

func LogModuleWarn(module string, format string, v ...interface{}) {
	if GetModuleLogLevel(module) <= LogLevelWarn {
		Logger.Printf("[WARN] [%s] "+format, append([]interface{}{module}, v...)...)
	}
}

func LogModuleError(module string, format string, v ...interface{}) {
	if GetModuleLogLevel(module) <= LogLevelError {
		Logger.Printf("[ERROR] [%s] "+format, append([]interface{}{module}, v...)...)
	}
}

var connIDCounter uint64

// NextConnID generates a unique connection identifier for correlating
// logs across the inbound accept, outbound dial, and relay phases.
func NextConnID() string {
	return fmt.Sprintf("conn-%d", atomic.AddUint64(&connIDCounter, 1))
}

// SetTCPNoDelay disables Nagle's algorithm on a TCP connection (including
// those wrapped in TLS) so small interactive packets are sent immediately
// without being buffered for an ACK, avoiding ~40ms stalls.
func SetTCPNoDelay(conn net.Conn) {
	switch c := conn.(type) {
	case *net.TCPConn:
		c.SetNoDelay(true)
	case *tls.Conn:
		if nc := c.NetConn(); nc != nil {
			if tc, ok := nc.(*net.TCPConn); ok {
				tc.SetNoDelay(true)
			}
		}
	}
}

// FIFOSet is a fixed-capacity FIFO set with TTL: Put returns true if the key
// was unseen or its previous entry has expired. When full, evicts the oldest.
type FIFOSet struct {
	keys  []string
	index map[string]int
	times []time.Time
	pos   int
	ttl   time.Duration
}

// NewFIFOSet creates a new FIFOSet with given capacity and default 5-minute TTL.
func NewFIFOSet(cap int) *FIFOSet {
	return &FIFOSet{
		keys:  make([]string, cap),
		index: make(map[string]int, cap),
		times: make([]time.Time, cap),
		ttl:   5 * time.Minute,
	}
}

// SetTTL overrides the default TTL.
func (s *FIFOSet) SetTTL(d time.Duration) { s.ttl = d }

// Put adds a key. Returns true if the key was unseen or expired (first time since TTL).
func (s *FIFOSet) Put(key string) bool {
	now := time.Now()
	if i, ok := s.index[key]; ok {
		if now.Sub(s.times[i]) < s.ttl {
			return false // still fresh
		}
		// expired — delete old slot so we can re-insert below
		delete(s.index, key)
	}
	if len(s.index) >= cap(s.keys) {
		old := s.keys[s.pos]
		delete(s.index, old)
	}
	s.keys[s.pos] = key
	s.times[s.pos] = now
	s.index[key] = s.pos
	s.pos = (s.pos + 1) % cap(s.keys)
	return true
}

// IsClosedErr returns true if err is a "use of closed network connection" error.
// These occur during normal shutdown and should not be logged as warnings.
func IsClosedErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

// LogFileHealth 日志文件健康快照（2026-12-02 edge-a 事故口子：主日志膨胀至
// 1GB 阈值前需监控告警——日志静默曾吞掉 U-TURN 关键告警）。
func LogFileHealth() (path string, size int64, maxSize int64) {
	logFileMu.RLock()
	defer logFileMu.RUnlock()
	if logFileWriter == nil {
		return "", 0, 0
	}
	return logFileWriter.path, logFileWriter.curSize, logFileWriter.maxSize
}

// LogLevelName 级别数值转名称。
func LogLevelName(l LogLevel) string {
	switch l {
	case LogLevelDebug:
		return "debug"
	case LogLevelInfo:
		return "info"
	case LogLevelWarn:
		return "warn"
	case LogLevelError:
		return "error"
	}
	return fmt.Sprintf("level%d", int(l))
}

// CurrentLogLevelName 当前全局级别名（诊断 API 用）。
func CurrentLogLevelName() string {
	return LogLevelName(LogLevel(currentLogLevel.Load()))
}

// ModuleLogLevels 当前模块级别表（含全局缺省说明）。
func ModuleLogLevels() map[string]string {
	out := map[string]string{"__global_default": LogLevelName(LogLevel(currentLogLevel.Load()))}
	moduleLogLevelsMu.RLock()
	for m, l := range moduleLogLevels {
		out[m] = LogLevelName(l)
	}
	moduleLogLevelsMu.RUnlock()
	return out
}

// SetGlobalLogLevelByName 按名设置全局级别。
func SetGlobalLogLevelByName(name string) error {
	l, err := parseLevelName(name)
	if err != nil {
		return err
	}
	SetLogLevel(l)
	return nil
}

// SetModuleLogLevelByName 按名设置模块级别（运行时，免重启——诊断口子）。
func SetModuleLogLevelByName(module, name string) error {
	l, err := parseLevelName(name)
	if err != nil {
		return err
	}
	moduleLogLevelsMu.Lock()
	moduleLogLevels[module] = l
	moduleLogLevelsMu.Unlock()
	return nil
}

func parseLevelName(name string) (LogLevel, error) {
	switch name {
	case "debug":
		return LogLevelDebug, nil
	case "info":
		return LogLevelInfo, nil
	case "warn", "warning":
		return LogLevelWarn, nil
	case "error":
		return LogLevelError, nil
	}
	return 0, fmt.Errorf("未知级别 %q (debug/info/warn/error)", name)
}
