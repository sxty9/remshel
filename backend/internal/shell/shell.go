// Package shell launches per-user login shells on PTYs, keeps them alive as named
// sessions and bridges an attached browser terminal to them, recording everything.
// Three invariants make this safe:
//
//  1. The shell ALWAYS runs as the requesting user via `sudo -u <user>` through the
//     narrow remshel-login wrapper. remshel (the daemon) never runs a shell itself
//     and never passes a shell path — sudoers pins the command to the wrapper and the
//     run-as set to %smbusers, so the worst a bug could do is open a holistic user's
//     own shell. The shell therefore has exactly that user's OS rights, nothing more.
//  2. The username comes only from the validated session (never request input), so a
//     caller can only ever reach their own account.
//  3. Every session is fully recorded for its whole life — across every attach and
//     detach. A session that cannot be recorded is refused; one whose recording fails
//     mid-flight is killed (see Recorder.Err).
//
// The login shell in /etc/passwd is the single source of truth for "is this user
// shell-entitled" — the same field privleg toggles. A nologin/false shell => no access.
// Because a session now OUTLIVES its WebSocket (see session.go), that truth is re-read on
// every attach and swept periodically by the reaper, so revoking shell access still kills
// the running shell rather than merely blocking the next connection.
//
// This file owns the process end: starting a shell on a PTY, resizing it, hanging it up.
// session.go owns the session end: the pump, the attached client, and the manager.
package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/creack/pty"
)

// loginWrapper is the only command remshel is allowed (by sudoers) to run as another
// user. It execs that user's own login shell as a login shell, refusing nologin.
const loginWrapper = "/usr/local/sbin/remshel-login"

// isDisabledShell reports whether a login shell means "no interactive access".
func isDisabledShell(sh string) bool {
	if strings.TrimSpace(sh) == "" {
		return true
	}
	switch filepath.Base(sh) {
	case "nologin", "false":
		return true
	}
	return false
}

// LoginShell returns the user's configured login shell (passwd field 7), read live from the OS
// via getent (honours all NSS sources), and whether the account exists.
//
// The three outcomes are kept apart on purpose. err != nil means the LOOKUP itself failed — a
// fork that hit EAGAIN, an NSS backend that is momentarily away — which is NOT the same as "this
// user has no shell". At the door that distinction is cosmetic (both refuse the request), but the
// reaper acts on this answer by KILLING running shells, and it must never do that because a
// getent could not be spawned. getent exits 2 for "key not found": that, and only that, is a
// definitive no.
func LoginShell(username string) (shell string, found bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "getent", "passwd", username).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 2 && ctx.Err() == nil {
			return "", false, nil // no such account — a real answer
		}
		return "", false, fmt.Errorf("getent passwd %s: %w", username, err) // no answer at all
	}
	fields := strings.Split(strings.TrimRight(string(out), "\n"), ":")
	if len(fields) < 7 {
		return "", false, fmt.Errorf("getent passwd %s: malformed entry", username)
	}
	return fields[6], true, nil
}

// Enabled reports whether the user is shell-entitled: the account exists and its login shell is a
// real shell (not nologin/false). Returns the resolved shell either way, and an error when the OS
// could not be asked (see LoginShell) — in which case ok is meaningless, not "no".
func Enabled(username string) (shell string, ok bool, err error) {
	sh, found, err := LoginShell(username)
	if err != nil {
		return "", false, err
	}
	return sh, found && !isDisabledShell(sh), nil
}

// Proc is a login shell running on a PTY. Exactly one goroutine calls cmd.Wait (started
// here), so a shell that exits on its own — with nobody in Close() — is still reaped.
type Proc struct {
	cmd    *exec.Cmd
	Ptmx   *os.File
	waited chan struct{} // closed once the process has been reaped
	once   sync.Once
}

// Start launches username's login shell on a fresh PTY, as that user, via
// `sudo -n -u <user> -- /usr/local/sbin/remshel-login [cwd]`. No shell path is passed, so
// remshel cannot be coerced into running anything but the wrapper. username MUST come from
// the authenticated session. cwd, when non-empty, asks the wrapper to start the shell in
// that directory; the wrapper independently re-checks it is a directory owned by the user,
// so a bad cwd only ever falls back to $HOME. Pass "" for the standalone $HOME behaviour.
func Start(username, cwd string) (*Proc, error) {
	args := []string{"-n", "-u", username, "--", loginWrapper}
	if cwd != "" {
		args = append(args, cwd)
	}
	cmd := exec.Command("sudo", args...)
	// sudo resets the environment (env_reset); the wrapper sets the real login env for
	// the target user. We only seed sudo's own minimal env.
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"TERM=xterm-256color",
	}
	return startOn(cmd)
}

// startOn puts cmd on a fresh PTY and starts the one goroutine that reaps it. Split out of
// Start so the session tests can drive the whole lifecycle against a harmless process on a
// real PTY — the privileged sudo+wrapper line above stays the only way in from production.
func startOn(cmd *exec.Cmd) (*Proc, error) {
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return nil, err
	}
	p := &Proc{cmd: cmd, Ptmx: ptmx, waited: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // the ONLY Wait on this cmd
		close(p.waited)
	}()
	return p, nil
}

// allowedCwdRoots is the daemon-side policy allowlist: directory prefixes under which a
// provider may request the shell start, read from REMSHEL_ALLOWED_CWD_ROOTS (colon-list).
// Empty ⇒ no external cwd is permitted, so standalone remshel only ever opens $HOME.
func allowedCwdRoots() []string {
	raw := os.Getenv("REMSHEL_ALLOWED_CWD_ROOTS")
	if raw == "" {
		return nil
	}
	var roots []string
	for _, p := range strings.Split(raw, ":") {
		if p = strings.TrimSpace(p); p != "" {
			roots = append(roots, filepath.Clean(p))
		}
	}
	return roots
}

// CwdAllowed reports whether cwd is an absolute, clean path under one of the configured
// allowlist roots. This is the daemon-side policy gate; the remshel-login wrapper adds an
// independent per-user ownership check at the privilege boundary — both must pass.
func CwdAllowed(cwd string) bool {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return false
	}
	clean := filepath.Clean(cwd)
	for _, root := range allowedCwdRoots() {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// Resize sets the PTY window size.
//
// It deliberately does NOT use pty.Setsize: that calls (*os.File).Fd(), which puts the
// PTY master into blocking mode and drops it from the runtime netpoller for good. The
// browser sends a resize within milliseconds of every attach, so we would hit this on
// every session — and after it, closing the master no longer interrupts a Read already in
// flight, leaking the session's pump goroutine forever whenever a stray grandchild still
// holds the slave open. SyscallConn keeps the file poller-managed.
func (p *Proc) Resize(rows, cols uint16) error {
	if rows == 0 || cols == 0 {
		return nil
	}
	ws := struct{ Rows, Cols, X, Y uint16 }{rows, cols, 0, 0}
	return p.ioctl(syscall.TIOCSWINSZ, unsafe.Pointer(&ws))
}

// Exited reports whether the shell process has already been reaped.
func (p *Proc) Exited() bool {
	select {
	case <-p.waited:
		return true
	default:
		return false
	}
}

// Close hangs the shell up and reaps it. Idempotent.
//
// Killing cmd.Process alone is not enough: that is `sudo`, while an interactive bash puts
// ITSELF in its own process group (job control), so it would survive. We therefore hang up
// the terminal the way a real terminal emulator does — SIGHUP to the PTY's foreground
// process group, then close the master (which SIGHUPs the session) — and only then signal
// and, as a last resort, SIGKILL sudo.
//
// Residual, honestly: a process the user deliberately detached from the terminal (tmux,
// setsid, nohup) survives, exactly as it would across an SSH logout. Containing that would
// need a per-session cgroup, which is out of scope here.
func (p *Proc) Close() {
	p.once.Do(func() {
		if !p.Exited() {
			// Read the foreground process group BEFORE closing the master (afterwards the
			// ioctl fails). Best-effort: an already-dead session simply has none.
			if pgrp, err := p.foregroundPgrp(); err == nil && pgrp > 1 {
				_ = syscall.Kill(-pgrp, syscall.SIGHUP)
			}
		}
		_ = p.Ptmx.Close()
		if p.cmd.Process != nil && !p.Exited() {
			_ = p.cmd.Process.Signal(syscall.SIGHUP)
		}
		select {
		case <-p.waited:
			return
		case <-time.After(2 * time.Second):
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill() // sudo ignored the hangup; take it down hard
		}
		select {
		case <-p.waited:
		case <-time.After(3 * time.Second): // reaped by the waiter goroutine eventually
		}
	})
}

// foregroundPgrp returns the PTY's foreground process group (the job at the prompt).
func (p *Proc) foregroundPgrp() (int, error) {
	var pgrp int32
	if err := p.ioctl(syscall.TIOCGPGRP, unsafe.Pointer(&pgrp)); err != nil {
		return 0, err
	}
	return int(pgrp), nil
}

// ioctl runs one ioctl on the PTY master without taking it out of the netpoller.
func (p *Proc) ioctl(req uintptr, arg unsafe.Pointer) error {
	rc, err := p.Ptmx.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, ioctlErr = syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	}); err != nil {
		return err
	}
	if ioctlErr != 0 {
		return ioctlErr
	}
	return nil
}
