package server

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"phaethon/db"
	"phaethon/util"
)

// sessionEnv returns the environment for a user session, with worker-only and
// terminal-multiplexer variables removed.
//
// The built-in SSH server runs INSIDE the worker process, so every session
// inherits the worker's environment — including PHAETHON_WORKER=1. If a user
// then runs ./phaethon from that shell, it starts in worker mode directly:
// no watchdog, own parent pid 1, and its stdout is a file instead of the
// watchdog pipe. That produced an orphaned worker on jf and silently disabled
// restart supervision. Never leak this variable into user sessions.
//
// The worker itself may have been launched from a psmux/tmux session (deploy
// scripts keep long-running processes in one). Leaking PSMUX_SESSION/TMUX into
// the user's shell makes `tmux attach` inside a built-in SSH session fail with
// "sessions should be nested with care" — a user session is never nested in the
// worker's session manager.
func sessionEnv() []string {
	src := os.Environ()
	out := make([]string, 0, len(src))
	for _, kv := range src {
		if strings.HasPrefix(kv, "PHAETHON_WORKER=") ||
			strings.HasPrefix(kv, "PSMUX_") ||
			strings.HasPrefix(kv, "TMUX=") ||
			strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		out = append(out, kv)
	}
	// Windows processes normally carry no locale variables. A POSIX shell and
	// every tmux server started from it then fall back to the C locale, where
	// UTF-8 is treated as individual bytes (mojibake) and CJK is one column
	// wide (cursor and layout drift). Supply a UTF-8 locale when the worker
	// has none.
	if !hasUTF8Locale(out) {
		out = append(out, "LANG=C.UTF-8", "LC_ALL=C.UTF-8")
	}
	return out
}

// hasUTF8Locale reports whether the environment already selects a UTF-8
// locale. LC_ALL wins over LANG, but either one being UTF-8 is enough here.
func hasUTF8Locale(env []string) bool {
	for _, kv := range env {
		if !strings.HasPrefix(kv, "LANG=") &&
			!strings.HasPrefix(kv, "LC_ALL=") &&
			!strings.HasPrefix(kv, "LC_CTYPE=") {
			continue
		}
		v := strings.ToUpper(kv[strings.IndexByte(kv, '=')+1:])
		if strings.Contains(v, "UTF-8") || strings.Contains(v, "UTF8") {
			return true
		}
	}
	return false
}

// sessionProc 抽象被拉起进程的双向管道与生命周期。
// 具体实现在 ssh_session_unix.go（pty/管道）与 ssh_session_windows.go（管道）。
type sessionProc interface {
	io.Reader
	io.Writer
	Wait() error
	Kill()
	CloseStdin()
	// CloseIO closes the read side (pty master / ConPTY / stdout pipe) without
	// signalling the process. Used after Wait() to release a reader that would
	// otherwise block forever once the shell exits.
	CloseIO()
	Resize(cols, rows uint32)
}

// resolveShell 优先取 db 配置的 shell；未配置时走各平台 autoDetectShell。
// db 读失败且非 ErrNotFound 时打 WARN，便于排查"我配的 shell 为啥没生效"。
func resolveShell() string {
	shell, _ := resolveShellChoice()
	return shell
}

// resolveShellChoice returns the shell plus whether it came from the user's
// explicit admin setting. The user-specified shell is never substituted or
// auto-detected over; only an unspecified shell may fall back to autoDetect.
func resolveShellChoice() (shell string, userSpecified bool) {
	cfg, err := db.GetSSHConfig()
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		util.LogModuleWarn("ssh", "GetSSHConfig fail, fallback to autoDetect: %v", err)
	}
	if err == nil && cfg != nil {
		if s := strings.TrimSpace(cfg.Shell); s != "" {
			return s, true
		}
	}
	return autoDetectShell(), false
}

// Interactive shells require a real PTY. These sentinels let handleSession
// distinguish "client did not request a PTY" from "PTY could not be created".
var (
	errPTYRequired    = errors.New("interactive shell requires a PTY")
	errPTYUnavailable = errors.New("PTY is unavailable")
)

// shellKind 对 shell 路径分类：posix(bash/sh/zsh)、powershell、cmd。
// 判定按 basename 不含扩展名做，含大小写不敏感匹配。
type shellKind int

const (
	shellKindCmd shellKind = iota
	shellKindPowerShell
	shellKindPosix
)

func classifyShell(shell string) shellKind {
	base := strings.ToLower(filepath.Base(shell))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".bat")
	base = strings.TrimSuffix(base, ".com")
	if strings.Contains(base, "powershell") || base == "pwsh" {
		return shellKindPowerShell
	}
	if strings.Contains(base, "bash") || strings.Contains(base, "zsh") ||
		strings.Contains(base, "fish") || strings.Contains(base, "ksh") ||
		base == "sh" || strings.HasSuffix(base, "sh") {
		return shellKindPosix
	}
	return shellKindCmd
}

// execArgs 返回 shell 执行外部命令行的参数：cmd 用 /s /c，PowerShell 用 -Command，
// POSIX 系（bash/sh/zsh）用 -c。
func execArgs(shell, cmdline string) []string {
	switch classifyShell(shell) {
	case shellKindPowerShell:
		return []string{"-Command", cmdline}
	case shellKindPosix:
		return []string{"-c", cmdline}
	default:
		return []string{"/s", "/c", cmdline}
	}
}

// quoteArgs 给含空格的参数加引号，拼 ConPTY 命令行用。
func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			out[i] = "\"" + strings.ReplaceAll(a, "\"", "\\\"") + "\""
		} else {
			out[i] = a
		}
	}
	return out
}

// defaultWorkDir 返回新会话的工作目录：优先用户 home，失败回退到根目录。
func defaultWorkDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	if os.PathSeparator == '\\' {
		if sd := os.Getenv("SystemDrive"); sd != "" {
			return sd + "\\"
		}
	}
	return string(os.PathSeparator)
}

// ValidateShellPath 校验 shell 可执行：绝对路径看文件是否存在；相对名走 LookPath。
// 返回错误仅作 admin UI 警告，不阻止保存（用户可能配未来要装的路径）。
func ValidateShellPath(shell string) error {
	if shell == "" {
		return nil
	}
	if filepath.IsAbs(shell) || strings.ContainsRune(shell, os.PathSeparator) || strings.Contains(shell, "/") || strings.Contains(shell, "\\") {
		if _, err := os.Stat(shell); err != nil {
			return err
		}
		return nil
	}
	_, err := exec.LookPath(shell)
	return err
}
