package shell

// Sessions: a shell that outlives its WebSocket.
//
// Until now the WebSocket OWNED the shell — it died with the connection, so remshel could
// offer neither several terminals side by side nor a session that survives the user
// switching to another dashboard service (the host unmounts the plugin, which closes the
// socket). A Session moves that ownership into the daemon: the PTY, its recorder and its
// scrollback live in the Manager, and a browser connection merely ATTACHES to one.
//
// The three rules that keep this safe under concurrency:
//
//  1. One owner per transition. Exactly one goroutine drains the PTY (pump), exactly one
//     goroutine writes to any given WebSocket (the client's writer), and exactly one
//     goroutine tears a session down (whoever wins beginKill, or the pump on shell exit).
//     Everyone else only ever SIGNALS — via client.evict — and never touches a conn.
//  2. Lock order is Manager.mu → Session.mu, never the reverse, and no blocking work
//     (process teardown, disk I/O, a send that could block) happens under either.
//  3. The pump never stalls on a DETACHED session, and never blocks while holding a lock.
//     With nobody attached it simply drains the PTY into the ring — otherwise the kernel's
//     PTY buffer (~64 KiB) would fill and block the shell mid-command the moment the user
//     switched to another service. A client that is merely BEHIND does get waited for
//     (backpressure, exactly as a terminal behaves, and as the old code behaved), but only
//     outside the lock and only until the writer's deadline evicts a stuck connection.
//
// Sessions are in-memory: a daemon restart ends them all. That is deliberate — a shell must
// never outlive the recorder that is auditing it.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// WebSocket close codes the browser sees. They are a HINT for the UI's wording — the
// authoritative answer to "does this session still exist" is always GET sessions, because
// an abrupt drop delivers no code at all (1006) and the client's own close delivers 1005.
const (
	CloseExited     = 4001 // the shell itself ended (exit, Ctrl-D) — the session is gone
	CloseReplaced   = 4002 // another connection took this session over
	CloseTerminated = 4003 // the session was ended: by the user, the idle TTL, a revocation, shutdown
	CloseResync     = 4004 // only THIS connection was dropped; the session lives — re-attach
)

const (
	writeWait = 10 * time.Second // deadline for a single frame
	pongWait  = 60 * time.Second // no pong within this ⇒ the peer is gone
	// A third of pongWait, so two pings in a row may be lost before the peer counts as gone.
	// Spacing them just under pongWait instead leaves no margin at all: one stalled pong — a
	// Wi-Fi power-save nap, a CDN edge hiccup — expires the read deadline before the next ping
	// is even due, and a live session drops for a single late packet.
	pingPeriod    = 20 * time.Second
	maxInputFrame = 1 << 20 // a keystroke frame; generous enough for a paste
	outBuffer     = 64      // output frames a client may fall behind before the pump waits for it
)

// replayPreamble precedes the scrollback we send to a re-attaching terminal: soft reset,
// leave the alternate screen, reset colours, home and clear. The buffer is a byte ring, so
// its head may start mid-escape-sequence; this puts the fresh xterm into a known state
// first so a truncated sequence cannot leave it in one.
const replayPreamble = "\x1b[!p\x1b[?1049l\x1b[0m\x1b[H\x1b[2J"

var (
	// ErrGone means the session ended while the caller was reaching for it.
	ErrGone = errors.New("session is gone")
	// ErrTooMany means the user already holds the maximum number of sessions.
	ErrTooMany = errors.New("too many sessions")
	// ErrClosed means the daemon is shutting down.
	ErrClosed = errors.New("service is shutting down")
)

// client is one attached WebSocket. Its writer goroutine is the ONLY goroutine that ever
// writes to conn (frames, pings and finally the close frame) — gorilla panics on concurrent
// writes, which would take the daemon and every other user's shell down with it. Anyone who
// wants the connection gone calls evict and moves on.
type client struct {
	conn *websocket.Conn
	out  chan []byte // never closed: the pump may still hold a reference to it
	// ctrl carries JSON control frames (the {"type":"error"} the SDK terminal understands).
	// It is a separate queue rather than a tagged one so a message ABOUT the session — "you
	// may watch but not write" — is never stuck behind a backlog of session output.
	ctrl   chan []byte
	quit   chan struct{}
	once   sync.Once
	code   atomic.Int32
	reason atomic.Value // string

	// resized is touched only by this client's reader goroutine.
	resized bool
}

func newClient(conn *websocket.Conn) *client {
	return &client{
		conn: conn,
		out:  make(chan []byte, outBuffer),
		ctrl: make(chan []byte, 8),
		quit: make(chan struct{}),
	}
}

// evict asks the writer goroutine to shut this connection down with a close code. Safe to
// call from any goroutine, any number of times; the first call wins.
func (c *client) evict(code int, reason string) {
	c.once.Do(func() {
		c.code.Store(int32(code))
		c.reason.Store(reason)
		close(c.quit)
	})
}

// writeLoop is the connection's sole writer. It ends by draining whatever output is already
// queued (so the last words of a dying shell still reach the screen), then sending the close
// frame and closing the conn — which unblocks the reader goroutine.
func (c *client) writeLoop() {
	ping := time.NewTicker(pingPeriod)
	defer ping.Stop()
	defer c.conn.Close()

	send := func(mt int, b []byte) bool {
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
		return c.conn.WriteMessage(mt, b) == nil
	}
	for {
		select {
		case b := <-c.out:
			if !send(websocket.BinaryMessage, b) {
				c.evict(CloseResync, "write failed")
				return
			}
		case b := <-c.ctrl:
			if !send(websocket.TextMessage, b) {
				c.evict(CloseResync, "write failed")
				return
			}
		case <-ping.C:
			// Keepalive. Without it a half-open connection (closed laptop, NAT timeout) would
			// never fail a read, so the session would never count as detached and the idle
			// reaper could never collect it.
			if !send(websocket.PingMessage, nil) {
				c.evict(CloseResync, "ping failed")
				return
			}
		case <-c.quit:
			for drained := false; !drained; {
				select {
				case b := <-c.out:
					if !send(websocket.BinaryMessage, b) {
						drained = true
					}
				default:
					drained = true
				}
			}
			code, reason := int(c.code.Load()), ""
			if s, ok := c.reason.Load().(string); ok {
				reason = s
			}
			_ = c.conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(code, truncateReason(reason)),
				time.Now().Add(writeWait),
			)
			return
		}
	}
}

// A close reason must fit, with the code, in a 125-byte control frame.
func truncateReason(s string) string {
	if len(s) > 100 {
		return s[:100]
	}
	return s
}

// Session is a login shell the daemon keeps alive, with at most one attached connection.
type Session struct {
	ID        string
	User      string
	Shell     string
	Ephemeral bool // a provider's one-shot shell (DevLab): dies on detach, never listed
	CreatedAt time.Time

	proc     *Proc
	rec      *Recorder
	pumpDone chan struct{} // closed when the pump has left the PTY for good

	mu         sync.Mutex
	title      string
	ring       *ring
	client     *client   // the attached connection, or nil
	detachedAt time.Time // zero while attached; else when the last client left (creation, if none ever did)
	exited     bool      // the shell ended by itself
	killing    bool      // somebody won beginKill and is tearing this down
}

// Title is the user-visible tab label.
func (s *Session) Title() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.title
}

// Attached reports whether a connection is currently bridged to this session.
func (s *Session) Attached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client != nil
}

// attach publishes c as the session's connection and hands it the scrollback.
//
// The snapshot is enqueued in the SAME critical section that publishes s.client, and the
// pump enqueues under that same lock — so no live byte can ever overtake the replay. c.out
// is fresh and buffered, so this send cannot block while we hold the lock.
func (s *Session) attach(c *client) (prev *client, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited || s.killing {
		return nil, ErrGone // the shell died during the handshake
	}
	if snap := s.ring.snapshot(); len(snap) > 0 {
		c.out <- append([]byte(replayPreamble), snap...)
	}
	prev, s.client = s.client, c
	s.detachedAt = time.Time{}
	return prev, nil
}

// detach releases c — but only if c is still the attached client. A late reader (an old
// connection that lost a takeover race) must not unhook the live one that replaced it.
// Reports whether c really was the attached client.
func (s *Session) detach(c *client) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != c {
		return false
	}
	s.client = nil
	s.detachedAt = time.Now()
	return true
}

// idleFor reports whether nobody has been attached to the session for longer than ttl.
// Evaluated under the same lock attach takes, so a session cannot be reaped out from under a
// client that is attaching right now.
//
// detachedAt starts at the creation time, so a session whose terminal never arrives (the POST
// succeeded, then the browser died) is idle from birth and gets collected like any other —
// rather than holding a shell, a PTY and a tab slot forever.
func (s *Session) idleFor(ttl time.Duration) bool {
	return s.client == nil && time.Since(s.detachedAt) > ttl
}

// beginKill makes the caller the single owner of this session's teardown, if pred (checked
// under the same lock as attach/detach) still holds. It returns the client to evict.
func (s *Session) beginKill(pred func() bool) (*client, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killing || s.exited {
		return nil, false
	}
	if pred != nil && !pred() {
		return nil, false
	}
	s.killing = true
	c := s.client
	s.client = nil
	return c, true
}

// pump is the session's only PTY reader. It runs for the session's whole life — attached or
// not — because nothing else drains the PTY: with a full kernel buffer (~64 KiB) the shell
// would block mid-command the moment the user switched to another service.
func (s *Session) pump(m *Manager) {
	defer close(s.pumpDone)

	buf := make([]byte, 32*1024)
	for {
		n, err := s.proc.Ptmx.Read(buf)
		if n > 0 {
			// One copy per chunk, shared by the recorder, the ring and the client's queue —
			// reusing buf would race the moment a buffered channel still holds it.
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			s.rec.Event("o", chunk) // record BEFORE showing: nothing reaches a screen unrecorded
			if recErr := s.rec.Err(); recErr != nil {
				// The audit is mandatory, so an unrecordable shell must not keep running. kill
				// waits for this goroutine, so it has to run in its own.
				log.Printf("remshel: recording %s failed (%v) — ending session", s.ID, recErr)
				go m.kill(s, nil, CloseTerminated, "audit logging failed — session ended")
				return
			}

			// The ring is written FIRST and under the lock, so whatever happens to the client
			// below, a terminal attaching next is replayed these bytes.
			s.mu.Lock()
			s.ring.write(chunk)
			behind := s.client
			if behind != nil {
				select {
				case behind.out <- chunk:
					behind = nil // delivered; the common case never leaves this lock
				default:
				}
			}
			s.mu.Unlock()

			// The client's queue is full, so it is behind. Wait for it — that is backpressure, the
			// same thing a real terminal does when the screen cannot keep up, and the same thing
			// the old code did by writing to the socket straight from this loop. Crucially this
			// happens OUTSIDE the session lock (so attach, kill and GET sessions never wait on a
			// slow browser) and it is bounded: the writer gives up on a stuck connection at its
			// write deadline and evicts it, which closes quit and releases us.
			if behind != nil {
				select {
				case behind.out <- chunk:
				case <-behind.quit:
					// Evicted or taken over. The bytes are in the ring, so re-attaching replays them.
				}
			}
		}
		if err != nil {
			break // the shell exited, or the PTY was closed under us by a kill
		}
	}
	s.finish(m)
}

// finish handles the shell ending on its own (exit, Ctrl-D). If a kill already owns the
// teardown it does nothing — that path will run the same steps.
func (s *Session) finish(m *Manager) {
	s.mu.Lock()
	if s.killing {
		s.mu.Unlock()
		return
	}
	s.exited = true
	c := s.client
	s.client = nil
	s.mu.Unlock()

	// Remove BEFORE the client hears about it, so the UI's follow-up GET sessions is
	// authoritative the moment its socket closes.
	m.remove(s)
	if c != nil {
		c.evict(CloseExited, "shell exited")
	}
	s.proc.Close()
	s.rec.Meta("exit", nil)
	s.rec.Close()
	log.Printf("remshel: session end   user=%s id=%s reason=exited", s.User, s.ID)
}

// Manager owns every live session. Its map is the single source of truth for what exists.
type Manager struct {
	stateDir string

	maxPersistent int
	maxEphemeral  int
	ttl           time.Duration
	scrollback    int

	// launch starts the shell process. Production always uses Start (sudo + the pinned
	// remshel-login wrapper); the tests swap in a harmless process on a real PTY so the
	// session lifecycle can be exercised — including under -race — without sudo.
	launch func(username, cwd string) (*Proc, error)
	// entitled answers "may this user have a shell right now" — live from the OS in production.
	// Injectable so the tests can drive the reaper's three outcomes (yes / no / cannot tell).
	entitled func(username string) (shell string, ok bool, err error)

	mu       sync.Mutex
	byUser   map[string]map[string]*Session
	pending  map[slot]int             // slots reserved by an in-flight Create (sudo takes ~100ms)
	starting map[string]chan struct{} // in-flight Ensure bootstrap, per user
	strikes  map[string]int           // consecutive "no shell" verdicts, per user (see sweep)
	closed   bool

	stop chan struct{}
}

// slot is what a Create reserves: the two kinds have separate limits, so they must have
// separate counters — an in-flight DevLab shell must not eat one of the user's tab slots.
type slot struct {
	user      string
	ephemeral bool
}

// NewManager builds the registry and starts the reaper. stateDir is where transcripts land.
func NewManager(stateDir string) *Manager {
	m := &Manager{
		stateDir:      stateDir,
		launch:        Start,
		entitled:      Enabled,
		maxPersistent: envInt("REMSHEL_MAX_SESSIONS", 8),
		maxEphemeral:  envInt("REMSHEL_MAX_EPHEMERAL", 4),
		ttl:           envDuration("REMSHEL_SESSION_TTL", 30*time.Minute),
		scrollback:    envInt("REMSHEL_SCROLLBACK_BYTES", 256<<10),
		byUser:        map[string]map[string]*Session{},
		pending:       map[slot]int{},
		starting:      map[string]chan struct{}{},
		strikes:       map[string]int{},
		stop:          make(chan struct{}),
	}
	go m.reap()
	return m
}

// MaxSessions is the per-user tab limit, surfaced to the UI.
func (m *Manager) MaxSessions() int { return m.maxPersistent }

// Create starts a shell for username and registers it. The caller MUST have checked
// entitlement (shell.Enabled) — sh is the shell that check resolved.
//
// The slot is reserved under the manager lock BEFORE the (slow) sudo+PAM start, so a burst
// of clicks cannot race dozens of PTYs past the cap; the reservation is rolled back if the
// start or the recorder fails.
func (m *Manager) Create(username, sh, cwd, title string, ephemeral bool) (*Session, error) {
	if err := m.reserve(username, ephemeral); err != nil {
		return nil, err
	}
	sess, err := m.start(username, sh, cwd, title, ephemeral)
	if err != nil {
		m.release(username, ephemeral)
		return nil, err
	}
	return sess, nil
}

func (m *Manager) reserve(username string, ephemeral bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	k := slot{username, ephemeral}
	limit, used := m.maxPersistent, m.pending[k]
	if ephemeral {
		limit = m.maxEphemeral
	}
	for _, s := range m.byUser[username] {
		if s.Ephemeral == ephemeral {
			used++
		}
	}
	if used >= limit {
		return ErrTooMany
	}
	m.pending[k]++
	return nil
}

func (m *Manager) release(username string, ephemeral bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseLocked(slot{username, ephemeral})
}

func (m *Manager) releaseLocked(k slot) {
	if m.pending[k]--; m.pending[k] <= 0 {
		delete(m.pending, k)
	}
}

// start does the slow part outside the manager lock, then swaps the reservation for the
// real session.
func (m *Manager) start(username, sh, cwd, title string, ephemeral bool) (*Session, error) {
	proc, err := m.launch(username, cwd)
	if err != nil {
		return nil, err
	}
	// The audit is mandatory: a session we cannot record is refused, exactly as before.
	rec, err := NewRecorder(m.stateDir, username, sh, 24, 80)
	if err != nil {
		proc.Close()
		return nil, err
	}
	now := time.Now()
	sess := &Session{
		ID:        newID(),
		User:      username,
		Shell:     sh,
		Ephemeral: ephemeral,
		CreatedAt: now,
		proc:      proc,
		rec:       rec,
		pumpDone:  make(chan struct{}),
		ring:      newRing(m.scrollback),
		// "Nobody attached since creation" — so a session whose terminal never arrives is idle
		// from the start and the reaper can collect it (see idleFor).
		detachedAt: now,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		proc.Close()
		rec.Close()
		return nil, ErrClosed
	}
	if m.byUser[username] == nil {
		m.byUser[username] = map[string]*Session{}
	}
	sess.title = strings.TrimSpace(title)
	if sess.title == "" {
		sess.title = m.defaultTitleLocked(username)
	}
	m.byUser[username][sess.ID] = sess
	m.releaseLocked(slot{username, ephemeral}) // the reservation becomes a real session
	m.mu.Unlock()

	rec.Meta("create", map[string]any{"id": sess.ID, "cwd": cwd, "ephemeral": ephemeral})
	go sess.pump(m)
	log.Printf("remshel: session start user=%s id=%s shell=%s ephemeral=%t rec=%s", username, sess.ID, sh, ephemeral, rec.Path())
	return sess, nil
}

// defaultTitleLocked names a new tab "Shell N" with the lowest N not currently in use, so
// closing the middle tab and opening a new one reuses that number instead of counting up
// forever. Caller holds m.mu.
func (m *Manager) defaultTitleLocked(username string) string {
	taken := map[string]bool{}
	for _, s := range m.byUser[username] {
		if !s.Ephemeral {
			taken[s.Title()] = true
		}
	}
	for n := 1; ; n++ {
		if t := fmt.Sprintf("Shell %d", n); !taken[t] {
			return t
		}
	}
}

// Ensure returns the user's oldest session, creating the first one if they have none. It is
// the UI's bootstrap call: idempotent, so a double-mount (React StrictMode), a retry or two
// dashboard windows opening at once can never mint two shells for an empty tab bar.
func (m *Manager) Ensure(username, sh string) (*Session, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrClosed
		}
		if oldest := m.oldestLocked(username); oldest != nil {
			m.mu.Unlock()
			return oldest, nil
		}
		if wait, ok := m.starting[username]; ok {
			m.mu.Unlock()
			<-wait // somebody else is starting the first shell — wait for them, then look again
			continue
		}
		done := make(chan struct{})
		m.starting[username] = done
		m.mu.Unlock()

		sess, err := m.Create(username, sh, "", "", false)

		m.mu.Lock()
		delete(m.starting, username)
		close(done)
		m.mu.Unlock()
		return sess, err
	}
}

func (m *Manager) oldestLocked(username string) *Session {
	var oldest *Session
	for _, s := range m.byUser[username] {
		if s.Ephemeral {
			continue
		}
		if oldest == nil || s.CreatedAt.Before(oldest.CreatedAt) {
			oldest = s
		}
	}
	return oldest
}

// List returns the user's persistent sessions, oldest first (a stable tab order). A
// provider's ephemeral sessions are never listed — they are not tabs.
func (m *Manager) List(username string) []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Session
	for _, s := range m.byUser[username] {
		if !s.Ephemeral {
			out = append(out, s)
		}
	}
	for i := 1; i < len(out); i++ { // insertion sort: at most maxPersistent entries
		for j := i; j > 0 && out[j].CreatedAt.Before(out[j-1].CreatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Get resolves one of the user's OWN persistent sessions. A foreign or unknown id, and an
// ephemeral one (a browser tab must never be able to take over — and replay! — DevLab's
// terminal), are all simply "not found": one answer, no existence oracle.
func (m *Manager) Get(username, id string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.byUser[username][id]
	if s == nil || s.Ephemeral {
		return nil
	}
	return s
}

// Rename retitles a tab. The title is echoed into the transcript and the log, so it is
// sanitised here.
func (m *Manager) Rename(username, id, title string) (*Session, error) {
	s := m.Get(username, id)
	if s == nil {
		return nil, ErrGone
	}
	title = sanitizeTitle(title)
	if title == "" {
		return nil, errors.New("empty title")
	}
	s.mu.Lock()
	s.title = title
	s.mu.Unlock()
	s.rec.Meta("rename", map[string]any{"title": title})
	return s, nil
}

// remove unregisters a session. Idempotent.
func (m *Manager) remove(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if byID := m.byUser[s.User]; byID != nil {
		delete(byID, s.ID)
		if len(byID) == 0 {
			delete(m.byUser, s.User)
			delete(m.strikes, s.User) // nothing left to revoke; start the count fresh next time
		}
	}
}

// Kill ends one of the user's own sessions (the user closed the tab). Reports whether it
// was there to kill.
func (m *Manager) Kill(username, id string) bool {
	s := m.Get(username, id)
	if s == nil {
		return false
	}
	m.kill(s, nil, CloseTerminated, "session closed")
	return true
}

// Discard ends a session the caller already holds. Get (and therefore Kill) deliberately
// cannot see an ephemeral session, so this is how the WebSocket handler cleans one up when
// the upgrade fails after the shell was already started.
func (m *Manager) Discard(s *Session, reason string) {
	m.kill(s, nil, CloseTerminated, reason)
}

// kill is the ONE teardown path: whoever wins beginKill owns every step and runs it exactly
// once. pred (may be nil) is re-checked under the session lock, which is how the reaper
// avoids killing a session the user re-attached to a microsecond ago.
//
// Called with NO lock held: it hangs up a process and closes a file.
func (m *Manager) kill(s *Session, pred func() bool, code int, reason string) {
	c, ok := s.beginKill(pred)
	if !ok {
		return
	}
	m.remove(s) // gone from the registry before the client is told, so a follow-up GET is the truth
	if c != nil {
		c.evict(code, reason)
	}
	s.proc.Close() // hangs the shell up, which unblocks the pump's Read
	<-s.pumpDone
	s.rec.Meta("kill", map[string]any{"reason": reason})
	s.rec.Close()
	log.Printf("remshel: session end   user=%s id=%s reason=%s", s.User, s.ID, reason)
}

// reap runs the two rules that bound a session's life:
//
//   - Idle: a session nobody has been attached to for REMSHEL_SESSION_TTL is ended.
//   - Revocation: the login shell in /etc/passwd stays the single source of truth. Now that a
//     shell can outlive its connection, re-checking only at attach time would let a revoked
//     user keep the shell they already have — so entitlement is re-read here, for every
//     session, attached or not.
func (m *Manager) reap() {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tick.C:
			m.sweep()
		}
	}
}

// sweep is one pass of the reaper's two rules.
//
// The revocation rule is deliberately the most cautious code in this file. Refusing a REQUEST when
// the OS cannot be asked is free — the caller retries. KILLING a shell because the OS could not be
// asked destroys somebody's work, so it takes a definitive "this user has no shell", twice in a
// row, before a running session is taken away. A revocation lands one tick later than it otherwise
// would; a hiccup in the user database costs nobody their build.
func (m *Manager) sweep() {
	type verdict struct {
		ok      bool
		err     error
		strikes int
	}
	asked := map[string]verdict{} // one getent per user per sweep

	for _, s := range m.snapshot() {
		v, cached := asked[s.User]
		if !cached {
			_, ok, err := m.entitled(s.User)
			if err != nil {
				// Verdict unknown. Keep the shell: the door is already shut (the API refuses to
				// create or attach while the lookup is broken), so nothing can leak meanwhile.
				log.Printf("remshel: entitlement lookup failed for %s: %v — keeping their sessions", s.User, err)
			}
			v = verdict{ok: ok, err: err}
			if err == nil {
				v.strikes = m.strike(s.User, !ok)
			}
			asked[s.User] = v
		}
		if v.err == nil && !v.ok && v.strikes >= 2 {
			m.kill(s, nil, CloseTerminated, "shell access revoked")
			continue
		}
		// The idle predicate is re-checked under the session lock inside kill, so a session the
		// user re-attached to a microsecond ago is not collected out from under them.
		m.kill(s, func() bool { return s.idleFor(m.ttl) }, CloseTerminated, "idle timeout")
	}
}

// strike records one entitlement verdict and returns how many CONSECUTIVE definitive "this user
// has no shell" answers they have now given. Two are required before a running shell is taken away
// (see sweep); any positive answer resets the count.
func (m *Manager) strike(username string, revoked bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !revoked {
		delete(m.strikes, username)
		return 0
	}
	m.strikes[username]++
	return m.strikes[username]
}

// snapshot copies the session set so the sweep can take session locks (and kill) without
// holding the manager lock — Manager.mu → Session.mu is the only permitted order.
func (m *Manager) snapshot() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []*Session
	for _, byID := range m.byUser {
		for _, s := range byID {
			all = append(all, s)
		}
	}
	return all
}

// Shutdown ends every session. http.Server.Shutdown does not touch hijacked connections, so
// without this the daemon would exit leaving live shells and half-written transcripts behind.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stop)
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range m.snapshot() {
		wg.Add(1)
		go func(s *Session) {
			defer wg.Done()
			m.kill(s, nil, CloseTerminated, "service restarting")
		}(s)
	}
	wg.Wait()
}

// Serve bridges an upgraded WebSocket to the session and blocks until the connection ends.
// It owns the connection's whole life: attach → pump keystrokes in → detach.
func (m *Manager) Serve(s *Session, conn *websocket.Conn, from string) {
	c := newClient(conn)
	prev, err := s.attach(c)
	if err != nil {
		// The shell exited during the handshake. Tell the browser plainly rather than leaving
		// it attached to a corpse.
		c.evict(CloseExited, "shell exited")
		c.writeLoop()
		return
	}
	if prev != nil {
		// Last attach wins: a second dashboard window (or a reconnect after a drop the server
		// never saw) takes the session over rather than fighting the old connection for the PTY.
		prev.evict(CloseReplaced, "taken over by another connection")
	}
	s.rec.Meta("attach", map[string]any{"from": from, "takeover": prev != nil})

	go c.writeLoop()
	s.read(c) // blocks until the browser goes away or the writer closes the conn

	if s.detach(c) {
		s.rec.Meta("detach", map[string]any{"from": from})
	}
	c.evict(CloseResync, "detached") // stop the writer if it is still running (idempotent)

	// A provider's session is one-shot: it dies with its connection, exactly as every remshel
	// session did before tabs existed, so DevLab's behaviour is unchanged. This is deliberately
	// NOT inside the detach branch above: if the connection was evicted rather than closed by the
	// browser, s.client is already nil and detach reports false — and the shell would then be
	// orphaned, unreachable (Get hides ephemeral sessions) until the idle reaper found it.
	if s.Ephemeral {
		m.kill(s, nil, CloseTerminated, "provider session detached")
	}
}

// read pumps the browser's frames into the PTY: binary = keystrokes, text = a JSON control
// frame (resize). It returns when the connection fails or is closed under it.
func (s *Session) read(c *client) {
	conn := c.conn
	conn.SetReadLimit(maxInputFrame)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		switch mt {
		case websocket.BinaryMessage:
			s.rec.Event("i", data)
			if _, err := s.proc.Ptmx.Write(data); err != nil {
				return
			}
		case websocket.TextMessage:
			var ctrl struct {
				Type string `json:"type"`
				Rows uint16 `json:"rows"`
				Cols uint16 `json:"cols"`
			}
			if err := json.Unmarshal(data, &ctrl); err != nil || ctrl.Type != "resize" || ctrl.Rows == 0 || ctrl.Cols == 0 {
				continue
			}
			_ = s.proc.Resize(ctrl.Rows, ctrl.Cols)
			s.rec.Meta("resize", map[string]any{"rows": ctrl.Rows, "cols": ctrl.Cols})
			if !c.resized {
				// First resize of this attach. The replayed scrollback is just bytes — a
				// full-screen app (vim, htop, less) has no idea it has a new viewport. Nudging
				// the width by one and back delivers a SIGWINCH, and those apps repaint
				// themselves onto the fresh terminal.
				c.resized = true
				_ = s.proc.Resize(ctrl.Rows, ctrl.Cols-1)
				_ = s.proc.Resize(ctrl.Rows, ctrl.Cols)
			}
		}
	}
}

// ring is a fixed-size byte ring holding the tail of the session's output: what a
// re-attaching terminal is replayed so the user gets their screen back. In memory only,
// never persisted — it holds exactly the secrets the 0600 transcript is protected for.
type ring struct {
	buf  []byte
	w    int
	full bool
}

func newRing(size int) *ring {
	if size < 4096 {
		size = 4096
	}
	return &ring{buf: make([]byte, size)}
}

func (r *ring) write(p []byte) {
	if len(p) >= len(r.buf) { // this chunk alone overflows the ring: keep only its tail
		copy(r.buf, p[len(p)-len(r.buf):])
		r.w, r.full = 0, true
		return
	}
	n := copy(r.buf[r.w:], p)
	if n < len(p) {
		copy(r.buf, p[n:])
		r.full = true
	}
	if r.w += len(p); r.w >= len(r.buf) {
		r.w -= len(r.buf)
		r.full = true
	}
}

// snapshot returns the buffered bytes, oldest first, in a fresh allocation (handing out a
// slice of the live ring would race the pump).
func (r *ring) snapshot() []byte {
	if !r.full {
		return append([]byte(nil), r.buf[:r.w]...)
	}
	out := make([]byte, 0, len(r.buf))
	out = append(out, r.buf[r.w:]...)
	return append(out, r.buf[:r.w]...)
}

// newID is an unguessable session id. Sessions are looked up scoped by the authenticated
// user anyway, so this is defence in depth, not the access control.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand cannot fail on Linux; if it somehow did, refuse to mint a weak id.
		panic("remshel: crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// sanitizeTitle keeps a tab label printable and short: it lands in the JSONL transcript and
// in log lines, where a newline would forge a record.
func sanitizeTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if !utf8.ValidString(s) {
		return ""
	}
	if n := utf8.RuneCountInString(s); n > 40 {
		i, count := 0, 0
		for i = range s {
			if count == 40 {
				break
			}
			count++
		}
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
