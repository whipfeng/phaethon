package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"phaethon/db"
	"phaethon/util"
)

// Keepalive probes detect clients that vanished without a TCP FIN/RST (laptop
// sleep, network change, NAT idle timeout). Without a probe the SSH mux never
// notices the dead peer: `for ch := range chans` blocks forever and the shell /
// tmux attach started for that client is never reaped, so every silent
// disconnect leaks a live process tree.
//
// Interval and reply timeout are variables so tests can shorten them.
var (
	sshKeepaliveInterval = 30 * time.Second
	sshKeepaliveTimeout  = 90 * time.Second
)

// SSHServer 是内建于每个节点的 SSH 服务。连接由 mesh 连接处理层直接移交
// （nodeID.phn:22 经 netstack 终止，不经 OS 监听端口），与 AdminServer.ServeConn
// 同一模式。仅公钥认证；shell/exec 拉起系统默认 shell。
type SSHServer struct {
	mu     sync.Mutex
	signer ssh.Signer
}

// NewSSHServer 创建 SSH 服务；host key 从 db 加载，不存在则生成 ed25519 并持久化。
func NewSSHServer() (*SSHServer, error) {
	signer, err := loadOrGenerateSSHHostKey()
	if err != nil {
		return nil, err
	}
	return &SSHServer{signer: signer}, nil
}

// HostKeyFingerprint 返回 host key 的 SHA256 指纹（供 admin 页面展示比对）。
func (s *SSHServer) HostKeyFingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signer == nil {
		return ""
	}
	return ssh.FingerprintSHA256(s.signer.PublicKey())
}

func loadOrGenerateSSHHostKey() (ssh.Signer, error) {
	pemBytes, err := db.GetSSHHostKey()
	if err == nil && len(pemBytes) > 0 {
		if signer, err := ssh.ParsePrivateKey(pemBytes); err == nil {
			util.LogModuleInfo("ssh", "loaded ed25519 host key from database")
			return signer, nil
		} else {
			util.LogModuleWarn("ssh", "stored host key unreadable, regenerating: %v", err)
		}
	} else if err != nil && err != db.ErrNotFound {
		return nil, err
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "phaethon-host-key")
	if err != nil {
		return nil, err
	}
	encoded := pem.EncodeToMemory(block)
	if err := db.PutSSHHostKey(encoded); err != nil {
		util.LogModuleWarn("ssh", "failed to persist host key: %v", err)
	}
	util.LogModuleInfo("ssh", "generated new ed25519 host key")
	return ssh.NewSignerFromKey(priv)
}

// ServeConn 处理一条移交过来的 SSH 连接（阻塞至连接结束）。
func (s *SSHServer) ServeConn(conn net.Conn) {
	cfg, err := db.GetSSHConfig()
	if err != nil {
		util.LogModuleWarn("ssh", "read config fail, closing conn: %v", err)
		conn.Close()
		return
	}
	if !cfg.Enabled {
		util.LogModuleDebug("ssh", "ssh disabled, closing conn")
		conn.Close()
		return
	}

	s.mu.Lock()
	signer := s.signer
	s.mu.Unlock()

	serverConf := &ssh.ServerConfig{
		PublicKeyCallback: s.publicKeyCallback,
	}
	serverConf.AddHostKey(signer)

	sshConn, chans, reqs, err := ssh.NewServerConn(conn, serverConf)
	if err != nil {
		util.LogModuleDebug("ssh", "handshake fail from %s: %v", conn.RemoteAddr(), err)
		conn.Close()
		return
	}
	util.LogModuleInfo("ssh", "session opened user=%s client=%s remote=%s",
		sshConn.User(), sshConn.ClientVersion(), sshConn.RemoteAddr())
	defer sshConn.Close()

	// connDone is the single "this SSH connection is dead" signal. It fires both
	// on a clean disconnect (client sends FIN/DISCONNECT, Wait returns) and on a
	// silent one detected by the keepalive probe below. Active sessions watch it
	// and terminate their process tree; without that a graceful disconnect still
	// leaves the shell (and tmux attach) running forever, because closing the
	// SSH channel never signals the PTY.
	connDone := make(chan struct{})
	go func() {
		_ = sshConn.Wait()
		close(connDone)
	}()
	stopKeepalive := startSSHKeepalive(sshConn)
	defer stopKeepalive()

	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		go s.handleSession(ch, connDone)
	}
	util.LogModuleInfo("ssh", "session closed user=%s remote=%s", sshConn.User(), sshConn.RemoteAddr())
}

// sshKeepaliveConn is the slice of ssh.Conn the keepalive probe needs. It is an
// interface so tests can drive the probe without a real handshake.
type sshKeepaliveConn interface {
	SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error)
	Close() error
	RemoteAddr() net.Addr
}

// startSSHKeepalive probes the client on a fixed interval. A global request with
// wantReply=true makes the mux wait for a response; when the peer is unreachable
// the write/reply stalls, so the reply timeout fires and the connection is
// closed. Closing wakes sshConn.Wait(), which signals every active session to
// terminate its process. A live but idle client answers the probes, so genuine
// idle sessions are never killed.
func startSSHKeepalive(sshConn sshKeepaliveConn) func() {
	// Snapshot the tunables synchronously; the goroutine must not read the
	// package vars after start (tests shorten them, and a concurrent read
	// would race with the restore).
	interval, timeout := sshKeepaliveInterval, sshKeepaliveTimeout
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}

			// Run the probe off-loop: SendRequest blocks until the peer replies
			// or the transport fails, which can be far longer than the timeout.
			replied := make(chan error, 1)
			go func() {
				_, _, err := sshConn.SendRequest("keepalive@openssh.com", true, nil)
				replied <- err
			}()

			select {
			case err := <-replied:
				if err != nil {
					util.LogModuleInfo("ssh", "keepalive failed, closing dead connection remote=%s: %v",
						sshConn.RemoteAddr(), err)
					_ = sshConn.Close()
					return
				}
			case <-time.After(timeout):
				util.LogModuleWarn("ssh", "keepalive timeout after %s, closing dead connection remote=%s",
					timeout, sshConn.RemoteAddr())
				_ = sshConn.Close()
				return
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

// publicKeyCallback 每次认证从 db 实时读取公钥列表——节点规模下 bbolt 读代价
// 可忽略，天然免除缓存一致性风险；删除公钥立即生效。
func (s *SSHServer) publicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	fp := ssh.FingerprintSHA256(key)
	stored, err := db.GetSSHKey(fp)
	if err != nil || stored == nil {
		util.LogModuleInfo("ssh", "auth rejected user=%s fp=%s (unknown key)", conn.User(), fp)
		return nil, errAuthDenied
	}
	util.LogModuleInfo("ssh", "auth accepted user=%s key=%s fp=%s", conn.User(), stored.Name, fp)
	return nil, nil
}

type sshAuthError string

func (e sshAuthError) Error() string { return string(e) }

const errAuthDenied = sshAuthError("public key not authorized")

// handleSession 处理 session channel：pty-req / env 先行，shell 或 exec 触发执行。
func (s *SSHServer) handleSession(ch ssh.NewChannel, connDone <-chan struct{}) {
	channel, reqs, err := ch.Accept()
	if err != nil {
		util.LogModuleDebug("ssh", "session channel accept fail: %v", err)
		return
	}

	var (
		usePty       bool
		ptyRequested bool
		cols         uint32 = 80
		rows         uint32 = 24
		started      bool
		proc         sessionProc
	)

	defer func() {
		if proc != nil {
			proc.Kill()
		}
		channel.Close()
	}()

	for req := range reqs {
		switch req.Type {
		case "pty-req":
			ptyRequested = true
			var p struct {
				Term string
				Cols uint32
				Rows uint32
				Wpx  uint32
				Hpx  uint32
				Mode string
			}
			if err := ssh.Unmarshal(req.Payload, &p); err != nil || !ptyAvailable() {
				req.Reply(false, nil)
				continue
			}
			// Some clients (ssh -tt with redirected stdin, programmatic SSH
			// libraries) send a pty-req with 0x0. The PTY is still usable; only
			// the window size is unknown, so keep the 80x24 default instead of
			// rejecting an otherwise valid request.
			usePty = true
			if p.Cols > 0 && p.Rows > 0 {
				cols, rows = p.Cols, p.Rows
			}
			req.Reply(true, nil)

		case "env":
			req.Reply(true, nil)

		case "window-change":
			var p struct {
				Cols uint32
				Rows uint32
				Wpx  uint32
				Hpx  uint32
			}
			if err := ssh.Unmarshal(req.Payload, &p); err == nil && p.Cols > 0 && p.Rows > 0 {
				cols, rows = p.Cols, p.Rows
				if proc != nil {
					proc.Resize(cols, rows)
				}
			}

		case "shell", "exec":
			if started {
				req.Reply(false, nil)
				continue
			}
			isShell := req.Type == "shell"
			cmdline := ""
			if !isShell {
				var p struct{ Command string }
				if err := ssh.Unmarshal(req.Payload, &p); err != nil || p.Command == "" {
					req.Reply(false, nil)
					continue
				}
				cmdline = p.Command
			}
			shell, userSpecified := resolveShellChoice()

			if isShell {
				// Interactive shell is PTY-only. A user-specified shell is
				// never substituted: no PTY -> explicit error. An unspecified
				// shell always has a fallback: the built-in Bubble Tea shell.
				if !usePty {
					if userSpecified {
						util.LogModuleWarn("ssh", "interactive shell %q requires a PTY but none was granted", shell)
						// Accept the request so the client displays the reason:
						// OpenSSH only prints "shell request failed" when the
						// request itself is rejected, discarding stderr.
						req.Reply(true, nil)
						channel.Stderr().Write([]byte("interactive shell requires a PTY; PTY was not granted. Refusing to start " + shell + "\n"))
						sendExitStatus(channel, 1)
						return
					}
					req.Reply(true, nil)
					runBuiltinShellWithResize(channel, reqs, cols, rows, "PTY unavailable; using the built-in shell")
					return
				}
				proc, err = startSessionProc(shell, "", true, true, cols, rows)
				if err != nil {
					if userSpecified {
						util.LogModuleWarn("ssh", "start specified shell %q failed: %v", shell, err)
						req.Reply(true, nil)
						channel.Stderr().Write([]byte("failed to start configured shell " + shell + " with a PTY: " + err.Error() + "\n"))
						sendExitStatus(channel, 1)
						return
					}
					util.LogModuleWarn("ssh", "start auto shell %q failed, using built-in: %v", shell, err)
					req.Reply(true, nil)
					runBuiltinShellWithResize(channel, reqs, cols, rows, "failed to start the system shell; using the built-in shell")
					return
				}
				started = true
				req.Reply(true, nil)
				stopResize := watchSessionResize(reqs, proc.Resize)
				runSession(channel, proc, true, connDone)
				stopResize()
				return
			}

			// exec: a requested PTY must be honored. Never silently fall back
			// to pipe execution when the client explicitly asked for a TTY.
			if ptyRequested && !usePty {
				util.LogModuleWarn("ssh", "exec requested a PTY but none was granted; refusing to run")
				req.Reply(true, nil)
				channel.Stderr().Write([]byte("PTY requested but unavailable; refusing to run the command without a PTY\n"))
				sendExitStatus(channel, 1)
				return
			}
			proc, err = startSessionProc(shell, cmdline, false, usePty, cols, rows)
			if err != nil {
				util.LogModuleWarn("ssh", "start proc fail: %v", err)
				req.Reply(true, nil)
				channel.Stderr().Write([]byte("failed to start process: " + err.Error() + "\n"))
				sendExitStatus(channel, 255)
				return
			}
			started = true
			req.Reply(true, nil)
			// exec sessions must drain their output pipe even when a pty was
			// requested, otherwise the last 32KB pipe buffer is truncated.
			stopResize := watchSessionResize(reqs, proc.Resize)
			runSession(channel, proc, false, connDone)
			stopResize()
			return

		default:
			req.Reply(false, nil)
		}
	}
}

// serveSessionRequests keeps consuming the channel's request stream for the
// lifetime of a running session.
//
// The client sends pty-req and then shell/exec, but the request stream stays
// open afterwards: every terminal resize arrives later as a "window-change"
// request on the same stream (RFC 4254 §6.7). Returning from the request loop
// as soon as the process starts orphans that stream — the PTY keeps the size
// it was given in pty-req and the remote side never adapts to the local
// terminal window. Consume requests until the session ends.
func serveSessionRequests(reqs <-chan *ssh.Request, resize func(cols, rows uint32), stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case req, ok := <-reqs:
			if !ok {
				return
			}
			switch req.Type {
			case "window-change":
				var p struct {
					Cols uint32
					Rows uint32
					Wpx  uint32
					Hpx  uint32
				}
				if err := ssh.Unmarshal(req.Payload, &p); err == nil && p.Cols > 0 && p.Rows > 0 {
					resize(p.Cols, p.Rows)
				}
				// window-change never asks for a reply.
			default:
				req.Reply(false, nil)
			}
		}
	}
}

// watchSessionResize starts serving window-change requests for a session and
// returns a stop function. The stop function does not return until the watcher
// has exited, so callers may safely tear the process down (or close the size
// channel) right after calling it — a late window-change can never reach a
// released PTY handle or a closed channel.
func watchSessionResize(reqs <-chan *ssh.Request, resize func(cols, rows uint32)) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveSessionRequests(reqs, resize, stop)
	}()
	return func() {
		close(stop)
		<-done
	}
}

// runBuiltinShellWithResize runs the built-in shell fallback while forwarding
// later window-change requests into Bubble Tea; the fallback must follow the
// terminal size just like a real PTY session.
func runBuiltinShellWithResize(channel ssh.Channel, reqs <-chan *ssh.Request, cols, rows uint32, reason string) {
	// Buffer of one: only the freshest size matters, Bubble Tea may be slower
	// than the client. Draining before sending keeps the callback non-blocking.
	sizes := make(chan [2]uint32, 1)
	stop := watchSessionResize(reqs, func(c, r uint32) {
		select {
		case <-sizes:
		default:
		}
		sizes <- [2]uint32{c, r}
	})
	runBuiltinShell(channel, cols, rows, reason, sizes)
	stop() // no send can happen after this returns
	close(sizes)
}

// runSession 在 shell/exec 应答成功后双向搬运数据，进程结束后上报 exit-status。
//
// connDone 关闭表示 SSH 连接已失效（正常断开或 keepalive 判定死链）。此时必须
// 主动终止进程树：关闭 SSH channel 并不会给 PTY 的 shell 送去 EOF/SIGHUP，
// proc.Wait() 会一直阻塞，bash 与它拉起的 tmux attach 就被永久保留——这正是
// 之前 12 个僵尸会话的来源。
//
// 退出时会卡住的两个原因（都真实存在）：
//   - Windows ConPTY：shell 进程退出后伪控制台仍然持有输出管道，Read 不会返回
//     EOF，只有 Close 才会解除阻塞；
//   - Unix pty：若后台子进程还持有 slave 端，master 的 Read 同样不会 EOF。
//
// 所以 pty/shell 会话在 Wait 返回后要给输出一个很短的 flush 窗口，然后强制关闭
// 读端，再有限等待搬运协程结束——否则客户端会在 shell 退出后一直挂着。
//
// 非 pty 的 exec（如 ssh host cat bigfile）没有这个句柄问题：进程退出后管道会
// 正常 EOF。此时必须等 io.Copy 把已读出的数据全部写完再关闭 channel，
// 否则最后一批（实测约 26KB）会被截断。
func runSession(channel ssh.Channel, proc sessionProc, needFastClose bool, connDone <-chan struct{}) {
	util.LogModuleInfo("ssh", "session start needFastClose=%v", needFastClose)
	done := make(chan struct{})
	var copied atomic.Int64
	go func() {
		_, _ = io.Copy(proc, channel)
		proc.CloseStdin()
	}()
	go func() {
		n, err := io.Copy(channel, proc)
		util.LogModuleInfo("ssh", "output copy done: bytes=%d err=%v", n, err)
		copied.Store(n)
		close(done)
	}()

	// Reap the process as soon as the SSH connection dies, otherwise Wait blocks
	// forever and the shell/tmux tree leaks (see the comment above).
	procDone := make(chan struct{})
	go func() {
		select {
		case <-connDone:
			util.LogModuleInfo("ssh", "connection closed while session running, terminating process")
			proc.Kill()
		case <-procDone:
		}
	}()

	err := proc.Wait()
	close(procDone)

	if needFastClose {
		// Grace window for the last chunk (e.g. shell's logout message), then
		// force the read side closed so the output copy cannot block on a
		// lingering pty/ConPTY handle.
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			proc.CloseIO()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				util.LogModuleWarn("ssh", "session output did not drain after exit, closing channel")
			}
		}
	} else {
		// Plain exec: wait for the output copy to drain. The timeout only
		// guards against a child that leaks the stdout pipe after exiting.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			proc.CloseIO()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				util.LogModuleWarn("ssh", "exec output did not drain after exit, closing channel")
			}
		}
	}

	// Drain window for plain exec: the output pipe is fully copied above, but
	// the client may still have the tail of the stream buffered when it sees
	// CHANNEL_CLOSE and exits. Sending EOF first and pausing briefly lets the
	// client consume it (observed as a ~26KB short read on 8 concurrent flows).
	if !needFastClose && copied.Load() > 256<<10 {
		_ = channel.CloseWrite()
		time.Sleep(150 * time.Millisecond)
	}

	sendExitStatus(channel, exitCodeOf(err))
}

func sendExitStatus(channel ssh.Channel, code uint32) {
	channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
}

func exitCodeOf(err error) uint32 {
	if err == nil {
		return 0
	}
	if exitErr, ok := err.(interface{ ExitCode() int }); ok {
		return uint32(exitErr.ExitCode())
	}
	return 255
}
