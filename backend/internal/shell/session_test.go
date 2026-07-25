package shell

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The session lifecycle is where every hard bug in this service now lives: the pump, the one
// attached client, takeover, detach and kill all race each other. These tests drive it end to
// end over a real WebSocket against a real PTY — `cat` stands in for the login shell (the
// tty echoes what we type, and cat sends it back), so the whole thing runs unprivileged.
// Run them with -race; that is the point of them.

// testManager builds a manager whose sessions are `cat` on a PTY instead of sudo + a shell.
func testManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(t.TempDir())
	m.launch = func(_, _ string) (*Proc, error) { return startOn(exec.Command("cat")) }
	t.Cleanup(m.Shutdown)
	return m
}

// ptyServer exposes the manager over a WebSocket, the way api.pty does.
func ptyServer(t *testing.T, m *Manager, s *Session) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.Serve(s, conn, r.RemoteAddr)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// readUntil collects output frames until want shows up, or the deadline passes.
func readUntil(t *testing.T, conn *websocket.Conn, want string) {
	t.Helper()
	var got bytes.Buffer
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %q: %v (got %q)", want, err, got.String())
		}
		if mt != websocket.BinaryMessage {
			continue
		}
		got.Write(data)
		if bytes.Contains(got.Bytes(), []byte(want)) {
			return
		}
	}
}

// closeCode drains the connection until it closes and reports the close code the server sent.
func closeCode(t *testing.T, conn *websocket.Conn) int {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if ce, ok := err.(*websocket.CloseError); ok {
				return ce.Code
			}
			t.Fatalf("expected a close frame, got %v", err)
		}
	}
}

// The headline feature: the shell survives its WebSocket going away (the dashboard unmounting
// the plugin), and a re-attaching terminal is replayed the screen it left behind.
func TestSessionSurvivesDetachAndReplaysScrollback(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	srv := ptyServer(t, m, sess)

	conn := dial(t, srv)
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("marker-one\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, conn, "marker-one")

	// The user switches to another service: the browser closes the socket.
	_ = conn.Close()
	waitFor(t, func() bool { return !sess.Attached() }, "session to register the detach")

	// The shell is still there…
	if got := m.List("alice"); len(got) != 1 || got[0].ID != sess.ID {
		t.Fatalf("session did not survive the detach: %v", got)
	}
	// …and coming back replays what was on screen.
	back := dial(t, srv)
	readUntil(t, back, "marker-one")
}

// A second connection takes the session over; the first is told so (and is not left half-alive).
func TestAttachTakesOverPreviousConnection(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	srv := ptyServer(t, m, sess)

	first := dial(t, srv)
	if err := first.WriteMessage(websocket.BinaryMessage, []byte("hello\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, first, "hello")

	second := dial(t, srv)
	readUntil(t, second, "hello") // the newcomer gets the replay

	if code := closeCode(t, first); code != CloseReplaced {
		t.Fatalf("old connection got close code %d, want %d (replaced)", code, CloseReplaced)
	}
	// The takeover must not have unhooked the live connection (a late detach from the loser).
	waitFor(t, sess.Attached, "the new connection to stay attached")
	if err := second.WriteMessage(websocket.BinaryMessage, []byte("still-here\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, second, "still-here")
}

// Closing a tab kills the shell, and the attached terminal is told why.
func TestKillEndsSessionAndClosesClient(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	srv := ptyServer(t, m, sess)
	conn := dial(t, srv)
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("bye\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, conn, "bye")

	if !m.Kill("alice", sess.ID) {
		t.Fatal("Kill reported no such session")
	}
	if code := closeCode(t, conn); code != CloseTerminated {
		t.Fatalf("close code %d, want %d (terminated)", code, CloseTerminated)
	}
	if got := m.List("alice"); len(got) != 0 {
		t.Fatalf("session still listed after kill: %v", got)
	}
	if m.Kill("alice", sess.ID) { // idempotent: a second kill simply finds nothing there
		t.Fatal("second Kill should report nothing to kill")
	}
}

// A provider's session (DevLab) keeps the old semantics exactly: it is invisible to the tab
// list, cannot be attached to by id, and dies with its connection.
func TestEphemeralSessionIsPrivateAndDiesOnDetach(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", true)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := m.List("alice"); len(got) != 0 {
		t.Fatalf("ephemeral session must not be listed: %v", got)
	}
	if m.Get("alice", sess.ID) != nil {
		t.Fatal("ephemeral session must not be attachable by id")
	}

	srv := ptyServer(t, m, sess)
	conn := dial(t, srv)
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("provider\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, conn, "provider")
	_ = conn.Close()

	waitFor(t, func() bool { return sess.proc.Exited() }, "the ephemeral shell to die with its connection")
}

// …and it dies even when its connection was dropped by the SERVER (a stuck client the writer gave
// up on), not by the browser. That path leaves s.client already nil, so a detach-scoped cleanup
// would miss it and leave an unreachable shell running until the idle reaper noticed.
func TestEphemeralSessionDiesWhenItsClientIsEvicted(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", true)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	srv := ptyServer(t, m, sess)
	dial(t, srv)
	waitFor(t, sess.Attached, "the provider connection to attach")

	// Exactly what the pump does to a client it has given up on.
	sess.mu.Lock()
	c := sess.client
	sess.client, sess.detachedAt = nil, time.Now()
	sess.mu.Unlock()
	c.evict(CloseResync, "connection too slow")

	waitFor(t, func() bool { return sess.proc.Exited() }, "the evicted provider shell to be killed")
}

// The pump must keep draining the PTY with nobody attached — otherwise the kernel buffer fills
// and the shell blocks mid-command, which is exactly what a user switching services would hit.
func TestDetachedSessionKeepsDrainingThePty(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Far more than the ~64 KiB kernel PTY buffer, written with no client attached at all.
	big := bytes.Repeat([]byte("x"), 256*1024)
	done := make(chan error, 1)
	go func() {
		_, err := sess.proc.Ptmx.Write(append(big, []byte("\ntail-marker\n")...))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write to a detached session blocked or failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("writing to a detached session blocked: the pump is not draining the PTY")
	}

	srv := ptyServer(t, m, sess)
	readUntil(t, dial(t, srv), "tail-marker") // and the tail is still in the replay buffer
}

// Ensure is the UI's bootstrap. Concurrent calls (StrictMode, two windows, a retry) must never
// mint more than one shell for a user with an empty tab bar.
func TestEnsureIsIdempotentUnderConcurrency(t *testing.T) {
	m := testManager(t)
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := m.Ensure("alice", "/bin/bash")
			if err != nil {
				t.Errorf("ensure: %v", err)
				return
			}
			ids[i] = s.ID
		}(i)
	}
	wg.Wait()
	if got := m.List("alice"); len(got) != 1 {
		t.Fatalf("Ensure created %d sessions, want 1", len(got))
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("Ensure handed out different sessions: %v", ids)
		}
	}
}

// The per-user cap holds even when the clicks arrive all at once (the slot is reserved before
// the slow process start, so a burst cannot race extra PTYs past it).
func TestSessionCapHoldsUnderConcurrentCreates(t *testing.T) {
	m := testManager(t)
	m.maxPersistent = 3
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = m.Create("alice", "/bin/bash", "", "", false)
		}()
	}
	wg.Wait()
	if got := m.List("alice"); len(got) != 3 {
		t.Fatalf("%d sessions survived the cap of 3", len(got))
	}
}

// Revoking shell access (privleg flips the login shell to nologin) must kill the shell the user
// already has — not merely block the next connection.
func TestReaperKillsSessionsOfRevokedUsers(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// privleg has flipped the login shell to nologin: a definitive "no shell".
	m.entitled = func(string) (string, bool, error) { return "/usr/sbin/nologin", false, nil }

	m.sweep() // one strike is not enough — a single blip must never destroy someone's work
	if len(m.List("alice")) != 1 {
		t.Fatal("a session was killed on the first revocation verdict")
	}
	m.sweep()
	if got := m.List("alice"); len(got) != 0 {
		t.Fatalf("revoked user's session survived two sweeps: %v", got)
	}
	waitFor(t, func() bool { return sess.proc.Exited() }, "the revoked shell to be killed")
}

// The reaper must never confuse "this user has no shell" with "I could not ask". A getent that
// cannot fork (the daemon is out of memory or fds — plausibly BECAUSE of the very shells it is
// about to kill) once mass-killed every live session. Refusing a request in that state is free;
// destroying a running build is not.
func TestReaperKeepsSessionsWhenTheLookupFails(t *testing.T) {
	m := testManager(t)
	sess, err := m.Create("alice", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	m.entitled = func(string) (string, bool, error) {
		return "", false, errors.New("fork/exec getent: cannot allocate memory")
	}

	m.sweep()
	m.sweep() // …and it must not add up over time, either

	if got := m.List("alice"); len(got) != 1 {
		t.Fatalf("a failed entitlement LOOKUP was treated as a revocation: %v", got)
	}
	if sess.proc.Exited() {
		t.Fatal("the shell was killed because the OS could not be asked about its owner")
	}

	// Once the OS answers again, a real revocation still takes effect.
	m.entitled = func(string) (string, bool, error) { return "/usr/sbin/nologin", false, nil }
	m.sweep()
	m.sweep()
	if got := m.List("alice"); len(got) != 0 {
		t.Fatalf("revocation did not take effect once the lookup recovered: %v", got)
	}
}

// A user who is entitled again resets the count: two non-consecutive "no" answers must not add up.
func TestRevocationStrikesResetOnAPositiveAnswer(t *testing.T) {
	m := testManager(t)
	if _, err := m.Create("alice", "/bin/bash", "", "", false); err != nil {
		t.Fatalf("create: %v", err)
	}
	m.entitled = func(string) (string, bool, error) { return "/usr/sbin/nologin", false, nil }
	m.sweep() // strike 1
	m.entitled = func(string) (string, bool, error) { return "/bin/bash", true, nil }
	m.sweep() // entitled again — the count resets
	m.entitled = func(string) (string, bool, error) { return "/usr/sbin/nologin", false, nil }
	m.sweep() // strike 1 again, not 2

	if got := m.List("alice"); len(got) != 1 {
		t.Fatalf("two non-consecutive revocation verdicts added up and killed the session: %v", got)
	}
}

// Idle sessions are collected; attached ones are not — no matter how long the connection sits
// there quietly.
func TestReaperCollectsOnlyIdleSessions(t *testing.T) {
	m := testManager(t)
	m.ttl = time.Hour
	live, err := m.Create("root", "/bin/bash", "", "", false) // root exists ⇒ entitled
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	idle, err := m.Create("root", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	srv := ptyServer(t, m, live)
	dial(t, srv)
	waitFor(t, live.Attached, "the connection to attach")

	m.sweep() // nothing has been idle for an hour: both survive
	if len(m.List("root")) != 2 {
		t.Fatal("the reaper collected a session that is not idle")
	}

	// Now make one genuinely idle: attach, then leave.
	idleSrv := ptyServer(t, m, idle)
	c := dial(t, idleSrv)
	waitFor(t, idle.Attached, "the second connection to attach")
	_ = c.Close()
	waitFor(t, func() bool { return !idle.Attached() }, "the detach")

	m.ttl = 20 * time.Millisecond
	time.Sleep(40 * time.Millisecond)
	m.sweep()

	if got := m.List("root"); len(got) != 1 || got[0].ID != live.ID {
		t.Fatalf("reaper did not collect exactly the idle session: %v", got)
	}
	if !live.Attached() {
		t.Fatal("reaper killed the attached session — an open terminal is never idle")
	}
}

// A session whose terminal never arrives (the POST landed, then the browser died) must not hold
// a shell forever: with nobody ever attached it is idle from birth.
func TestReaperCollectsSessionNobodyEverAttachedTo(t *testing.T) {
	m := testManager(t)
	m.ttl = 20 * time.Millisecond
	sess, err := m.Create("root", "/bin/bash", "", "", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	m.sweep()

	if got := m.List("root"); len(got) != 0 {
		t.Fatalf("a session nobody ever connected to survived the reaper: %v", got)
	}
	waitFor(t, func() bool { return sess.proc.Exited() }, "the abandoned shell to be killed")
}

// The two caps are independent: a user with a full tab bar can still get a DevLab terminal, and
// in-flight creates of one kind never eat the other kind's quota.
func TestCapsAreIndependentPerKind(t *testing.T) {
	m := testManager(t)
	m.maxPersistent, m.maxEphemeral = 2, 1
	for i := 0; i < 2; i++ {
		if _, err := m.Create("alice", "/bin/bash", "", "", false); err != nil {
			t.Fatalf("create tab %d: %v", i, err)
		}
	}
	if _, err := m.Create("alice", "/bin/bash", "", "", false); !errors.Is(err, ErrTooMany) {
		t.Fatalf("third tab: err = %v, want ErrTooMany", err)
	}
	// The tab cap is full — DevLab must still work.
	if _, err := m.Create("alice", "/bin/bash", "", "", true); err != nil {
		t.Fatalf("provider session refused although its own cap is free: %v", err)
	}
	if _, err := m.Create("alice", "/bin/bash", "", "", true); !errors.Is(err, ErrTooMany) {
		t.Fatalf("second provider session: err = %v, want ErrTooMany", err)
	}
}

func TestRingKeepsTheTail(t *testing.T) {
	r := newRing(4096) // the floor: newRing never goes below 4 KiB
	r.write([]byte("first"))
	if got := string(r.snapshot()); got != "first" {
		t.Fatalf("snapshot = %q", got)
	}
	r.write(bytes.Repeat([]byte("a"), 4090))
	r.write([]byte("-tail"))
	snap := r.snapshot()
	if len(snap) != 4096 {
		t.Fatalf("ring grew to %d bytes, want 4096", len(snap))
	}
	if !bytes.HasSuffix(snap, []byte("-tail")) {
		t.Fatalf("ring lost the newest bytes: %q", snap[len(snap)-16:])
	}
	if bytes.Contains(snap, []byte("first")) {
		t.Fatal("ring kept the oldest bytes instead of dropping them")
	}
	// A single chunk larger than the whole ring keeps only its tail.
	r.write(append(bytes.Repeat([]byte("b"), 5000), []byte("-end")...))
	if snap = r.snapshot(); len(snap) != 4096 || !bytes.HasSuffix(snap, []byte("-end")) {
		t.Fatalf("oversized chunk mishandled: len=%d", len(snap))
	}
}

func TestSanitizeTitle(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"  Build  ", "Build"},
		{"a\nb", "ab"},   // a newline would forge a transcript line
		{"x\x00y", "xy"}, // control characters go
		{strings.Repeat("ä", 60), strings.Repeat("ä", 40)}, // capped in RUNES, not bytes
		{"", ""},
	} {
		if got := sanitizeTitle(tc.in); got != tc.want {
			t.Errorf("sanitizeTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
