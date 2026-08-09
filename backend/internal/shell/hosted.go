package shell

// Hosted sessions: a session remshel SHOWS but does not RUN.
//
// Everything else in this package is a login shell remshel started on a PTY: it belongs to the
// one user who opened it, and attaching to it means reading AND writing it. That model cannot
// carry the case this file exists for — a program another holistic service is running (an agent
// working through a task, a build, a migration) that people should be able to watch while it
// works, and that some of them should be able to write into.
//
// Three things are different, and each of them is why a login shell could not simply be reused:
//
//   - The session belongs to a SERVICE, not to the person watching. Nobody's login shell is
//     involved, so shell entitlement says nothing about who may look; the provider names the
//     rights instead (see Open).
//   - Watching and writing are SEPARATE. A viewer attaches read-only unless they also hold the
//     speak right, and read-only is enforced here — not by hiding a text box in a browser.
//   - MANY people watch at once. A login shell has exactly one attached connection and the
//     PTY blocks when it falls behind; here the provider must never be slowed by a viewer.
//     Visibility is a window, not a valve: a viewer that cannot keep up is dropped (and gets
//     the scrollback back when it re-attaches), the session runs on.
//
// remshel is the pipe and the record, never the interpreter: it does not know or care that the
// bytes are an agent's reasoning. It broadcasts them, records them, and hands typed lines back
// to the provider with the name of the person who typed them.
//
// What survives what:
//   - The provider's feed connection ending ends the session — remshel has nothing left to show.
//   - The daemon restarting ends every session, exactly as it does for shells: a session must
//     never outlive the recorder auditing it.
//   - The RECORD outlives both. A closed session stays readable from its transcript and its
//     index file (hosted_record.go), so watching does not end when the session does.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// Close codes a VIEWER of a hosted session sees, alongside the shared ones in session.go.
const (
	CloseSessionEnded = 4005 // the provider's session finished — read the record instead
)

var (
	// ErrFeedTaken means the session already has a provider feeding it.
	ErrFeedTaken = errors.New("session already has a feed")
	// ErrNotAccepting means input could not be handed to the provider right now.
	ErrNotAccepting = errors.New("session is not accepting input")
	// ErrBadHosted means the open request was malformed (bad provider name or right).
	ErrBadHosted = errors.New("invalid hosted session")
)

// A provider names itself and the two rights that gate its session. Both are checked against
// the holistic rights standard rather than taken on trust: a right that is empty, or that is
// not an hp_ group, would silently mean "everybody" — and could name an unrelated system group
// such as sudo. Refusing here keeps a provider from widening its own audience by accident.
var (
	providerRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	rightRe    = regexp.MustCompile(`^hp_[a-z0-9][a-z0-9_-]{0,27}$`)
	hostedIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

const (
	feedQueue  = 64   // typed lines waiting for the provider before we refuse more
	maxLineLen = 4096 // one typed line; longer input is truncated rather than buffered forever
	// How often the sweep runs: it re-reads everybody's right to be watching, and collects
	// sessions whose provider never arrived. See sweep.
	watchSweep = 30 * time.Second
	// How long a session may wait for the provider that opened it. Opening and feeding are two
	// calls a moment apart, so anything still unfed after this lost its provider in between —
	// and would otherwise hold a slot, and a transcript, for the life of the daemon.
	unfedGrace = 2 * time.Minute
)

// HostedInput is one complete line a person typed into a session, on its way to the provider.
// The author travels WITH the words: the provider needs it to attribute the message, and the
// transcript records the same pair, so the two can never disagree about who said what.
type HostedInput struct {
	By   string    `json:"by"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// HostedSpec is what a provider declares when it opens a session.
type HostedSpec struct {
	Provider   string `json:"provider"`
	Title      string `json:"title"`
	WatchRight string `json:"watchRight"`
	SpeakRight string `json:"speakRight"`
}

func (s HostedSpec) validate() error {
	switch {
	case !providerRe.MatchString(s.Provider):
		return fmt.Errorf("%w: provider %q", ErrBadHosted, s.Provider)
	case !rightRe.MatchString(s.WatchRight):
		return fmt.Errorf("%w: watchRight %q", ErrBadHosted, s.WatchRight)
	case !rightRe.MatchString(s.SpeakRight):
		return fmt.Errorf("%w: speakRight %q", ErrBadHosted, s.SpeakRight)
	}
	return nil
}

// Hosted is one open hosted session.
type Hosted struct {
	ID         string
	Provider   string
	WatchRight string
	SpeakRight string
	OpenedAt   time.Time

	reg *HostedRegistry
	rec *Recorder

	// feed carries typed lines to the provider's connection. Buffered and never blocking: a
	// provider that has stopped reading must not be able to wedge the browser that typed.
	feed chan HostedInput

	mu    sync.Mutex
	title string
	ring  *ring
	// viewers maps each attached connection to the person behind it. The name is kept because
	// the sweep has to be able to ask, later, whether they may still be here.
	viewers map[*client]string
	fed     bool // a provider has claimed the feed
	closed  bool
}

// Title is the label the provider gave this session.
func (h *Hosted) Title() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.title
}

// Closed reports whether the session has ended.
func (h *Hosted) Closed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// Viewers is how many connections are watching right now.
func (h *Hosted) Viewers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.viewers)
}

// HostedRegistry owns every open hosted session and the durable records of the closed ones.
type HostedRegistry struct {
	stateDir   string
	maxOpen    int
	maxViewers int
	scrollback int

	// mayWatch answers "does this person still hold this right", live from the OS. Injected
	// rather than resolved here because group and admin resolution belong to the auth layer;
	// nil disables the sweep, which is what the tests and a registry with no rights to check
	// against use.
	mayWatch func(user, right string) (bool, error)

	// idxMu serialises read-modify-write over a session's index file (hosted_record.go). It is
	// never held together with mu — the two protect different things and never nest.
	idxMu sync.Mutex

	mu   sync.Mutex
	open map[string]*Hosted
	// pending counts opens that have taken a slot but have not finished creating their files.
	pending int
	closed  bool

	stop chan struct{}
}

// NewHostedRegistry builds the registry. stateDir is the same audit directory the shell
// sessions record into; hosted transcripts and their index live under it. mayWatch is how the
// registry re-reads a person's right to be watching (nil ⇒ rights are checked at attach only).
func NewHostedRegistry(stateDir string, mayWatch func(user, right string) (bool, error)) *HostedRegistry {
	reg := &HostedRegistry{
		stateDir:   stateDir,
		mayWatch:   mayWatch,
		maxOpen:    envInt("REMSHEL_MAX_HOSTED", 32),
		maxViewers: envInt("REMSHEL_MAX_WATCHERS", 16),
		scrollback: envInt("REMSHEL_SCROLLBACK_BYTES", 256<<10),
		open:       map[string]*Hosted{},
		stop:       make(chan struct{}),
	}
	go reg.reap()
	return reg
}

// reap runs the two rules that bound a hosted session and who is looking at it:
//
//   - Revocation. A right can be taken away while somebody has the session open. Checking only
//     at attach would let it keep working for as long as they stay on the page — which for a
//     session that runs for an hour is the whole of it. remshel already holds that a revoked
//     shell ENDS rather than merely refusing the next connection; watching follows the rule.
//
//     Unlike a shell, a viewer is dropped on the FIRST definitive "no". Ending a shell destroys
//     somebody's work, so that decision is taken twice over; dropping a viewer costs nothing and
//     undoes itself — if the answer was wrong, their next attach simply succeeds.
//
//   - Sessions nobody ever fed. Opening a session and feeding it are two calls, and a provider
//     that dies between them leaves a session that will never show anything. It is collected,
//     so a provider crash-looping cannot fill the registry with sessions of nothing.
func (reg *HostedRegistry) reap() {
	tick := time.NewTicker(watchSweep)
	defer tick.Stop()
	for {
		select {
		case <-reg.stop:
			return
		case <-tick.C:
			reg.sweep()
		}
	}
}

func (reg *HostedRegistry) sweep() {
	reg.mu.Lock()
	sessions := make([]*Hosted, 0, len(reg.open))
	for _, h := range reg.open {
		sessions = append(sessions, h)
	}
	reg.mu.Unlock()

	for _, h := range sessions {
		type watcher struct {
			c    *client
			user string
		}
		h.mu.Lock()
		unfed := !h.fed && time.Since(h.OpenedAt) > unfedGrace
		current := make([]watcher, 0, len(h.viewers))
		for c, user := range h.viewers {
			current = append(current, watcher{c, user})
		}
		h.mu.Unlock()

		if unfed {
			log.Printf("remshel: hosted session %s was never fed — collecting it", h.ID)
			reg.Close(h, "the provider never connected")
			continue
		}
		if reg.mayWatch == nil {
			continue // rights are checked at attach only on this registry
		}

		asked := map[string]bool{} // one lookup per person per session per sweep
		for _, w := range current {
			revoked, cached := asked[w.user]
			if !cached {
				ok, err := reg.mayWatch(w.user, h.WatchRight)
				if err != nil {
					// No answer is not a "no". Leave them; the door is shut anyway, since a
					// fresh attach cannot be granted while the lookup is broken either.
					continue
				}
				revoked = !ok
				asked[w.user] = revoked
			}
			if revoked {
				log.Printf("remshel: hosted watch revoked id=%s user=%s", h.ID, w.user)
				w.c.evict(CloseTerminated, "you no longer have access to this session")
			}
		}
	}
}

// Open registers a new hosted session and starts recording it. The provider gets an id back and
// nothing else: the address it reached us on is its own business, and the id is all a viewer
// ever needs.
//
// The audit is mandatory here exactly as it is for a shell — a session that cannot be recorded
// is refused rather than shown unrecorded.
func (reg *HostedRegistry) Open(spec HostedSpec) (*Hosted, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	title := sanitizeTitle(spec.Title)
	if title == "" {
		title = spec.Provider
	}

	// The slot is taken under the lock BEFORE the files are created, and given back if that
	// fails. Checking the count and inserting as two separate steps would let a burst of
	// simultaneous opens all pass the check and land past the cap — the same reason the shell
	// manager reserves a slot rather than counting twice.
	reg.mu.Lock()
	switch {
	case reg.closed:
		reg.mu.Unlock()
		return nil, ErrClosed
	case len(reg.open)+reg.pending >= reg.maxOpen:
		reg.mu.Unlock()
		return nil, ErrTooMany
	}
	reg.pending++
	reg.mu.Unlock()

	id := newID()
	rec, err := NewHostedRecorder(reg.stateDir, spec.Provider, id, title)
	if err != nil {
		reg.releasePending()
		return nil, err
	}
	h := &Hosted{
		ID:         id,
		Provider:   spec.Provider,
		WatchRight: spec.WatchRight,
		SpeakRight: spec.SpeakRight,
		OpenedAt:   time.Now(),
		reg:        reg,
		rec:        rec,
		feed:       make(chan HostedInput, feedQueue),
		title:      title,
		ring:       newRing(reg.scrollback),
		viewers:    map[*client]string{},
	}
	// The index is written BEFORE the session is announced: it is what makes the session
	// readable after it ends, and a session nobody could read afterwards is not one we offer.
	if err := reg.writeMeta(h.meta(nil)); err != nil {
		reg.releasePending()
		rec.Close()
		return nil, err
	}

	reg.mu.Lock()
	if reg.closed { // the daemon began shutting down while we were opening the files
		reg.pending--
		reg.mu.Unlock()
		rec.Close()
		return nil, ErrClosed
	}
	reg.open[id] = h
	reg.pending-- // the reservation becomes a real session
	reg.mu.Unlock()
	return h, nil
}

func (reg *HostedRegistry) releasePending() {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	reg.pending--
}

// Live returns the OPEN hosted session with this id, or nil. A closed one is not live; its
// record is reached through Meta and the transcript instead.
func (reg *HostedRegistry) Live(id string) *Hosted {
	if !hostedIDRe.MatchString(id) {
		return nil
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.open[id]
}

// ClaimFeed makes the caller the session's single provider connection. A second claim is
// refused rather than silently taking the first one over: two writers on one session would
// interleave into a transcript that no longer reconstructs what anybody saw.
func (h *Hosted) ClaimFeed() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrGone
	}
	if h.fed {
		return ErrFeedTaken
	}
	h.fed = true
	return nil
}

// Output takes a chunk of the provider's output: record it, keep it for whoever attaches next,
// and show it to everybody watching now.
//
// Nothing here can block on a viewer. The chunk is offered to each viewer's queue without
// waiting; one that is full has fallen far enough behind that waiting for it would slow the
// program being watched, so it is dropped and told to re-attach — which replays the ring and
// puts it back in step. That is the whole difference from the PTY pump, and it is deliberate.
func (h *Hosted) Output(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	h.rec.Event("o", chunk)
	if err := h.rec.Err(); err != nil {
		// Unrecordable means unshowable, same rule as a login shell.
		h.reg.Close(h, "audit logging failed")
		return err
	}

	var behind []*client
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrGone
	}
	h.ring.write(chunk)
	for c := range h.viewers {
		select {
		case c.out <- chunk:
		default:
			behind = append(behind, c)
		}
	}
	h.mu.Unlock()

	for _, c := range behind {
		c.evict(CloseResync, "fell behind — re-attach to resync")
	}
	return nil
}

// Retitle changes the session's label while it runs.
//
// The record is AMENDED rather than rewritten. Writing a freshly built record here would carry
// no interventions and no closing stamp, so a provider that renamed its session would quietly
// erase the fact that a person had written into it — the one thing the record exists to keep.
func (h *Hosted) Retitle(title string) {
	title = sanitizeTitle(title)
	if title == "" {
		return
	}
	h.mu.Lock()
	h.title = title
	h.mu.Unlock()
	h.rec.Meta("rename", map[string]any{"title": title})
	if err := h.reg.amend(h.ID, func(m *HostedMeta) { m.Title = title }); err != nil {
		logHostedRecordError(h.ID, err)
	}
}

// Inputs is the stream of typed lines the provider must drain.
func (h *Hosted) Inputs() <-chan HostedInput { return h.feed }

// speak hands one typed line to the provider and records it under its author's name.
//
// The order matters: the transcript is written FIRST, so a line that reached the provider is
// always in the record. The reverse order could hand words to a running program and lose the
// evidence that anybody said them.
func (h *Hosted) speak(by, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	in := HostedInput{By: by, At: time.Now(), Text: text}
	h.rec.Spoken(by, []byte(text+"\n"))

	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return ErrGone
	}

	select {
	case h.feed <- in:
	default:
		// The provider is not reading. Say so plainly instead of queueing without bound and
		// letting the person believe they were heard.
		return ErrNotAccepting
	}
	h.reg.recordIntervention(h, by, in.At)
	return nil
}

// meta builds the durable record of this session. closedAt is nil while it runs.
func (h *Hosted) meta(closedAt *time.Time) HostedMeta {
	h.mu.Lock()
	title := h.title
	h.mu.Unlock()
	return HostedMeta{
		ID:         h.ID,
		Provider:   h.Provider,
		Title:      title,
		WatchRight: h.WatchRight,
		SpeakRight: h.SpeakRight,
		Transcript: h.rec.Path(),
		OpenedAt:   h.OpenedAt,
		ClosedAt:   closedAt,
	}
}

// Close ends a hosted session: seal the transcript, stamp the record, and let every viewer know
// that what they are looking at is finished. Idempotent — the provider disconnecting, the
// recorder failing and the daemon shutting down can all arrive at once.
func (reg *HostedRegistry) Close(h *Hosted, reason string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	viewers := make([]*client, 0, len(h.viewers))
	for c := range h.viewers {
		viewers = append(viewers, c)
	}
	h.viewers = map[*client]string{}
	h.mu.Unlock()

	// Seal the record BEFORE the session leaves the registry, and leave the registry before
	// anybody is told. That order is the whole point: a session is only ever missing from the
	// live set once its record is complete, so a reader who finds it gone and turns to the
	// record cannot arrive at one that still claims to be running. Telling the viewers last
	// means the read every one of them makes next already sees the finished state.
	if err := reg.stampClosed(h.ID, time.Now()); err != nil {
		logHostedRecordError(h.ID, err)
	}
	h.rec.Meta("end-hosted", map[string]any{"reason": reason})
	h.rec.Close()

	reg.mu.Lock()
	delete(reg.open, h.ID)
	reg.mu.Unlock()

	for _, c := range viewers {
		c.evict(CloseSessionEnded, reason)
	}
}

// Shutdown ends every open hosted session. Their records stay readable.
func (reg *HostedRegistry) Shutdown() {
	reg.mu.Lock()
	if reg.closed {
		reg.mu.Unlock()
		return
	}
	reg.closed = true
	close(reg.stop)
	all := make([]*Hosted, 0, len(reg.open))
	for _, h := range reg.open {
		all = append(all, h)
	}
	reg.mu.Unlock()

	var wg sync.WaitGroup
	for _, h := range all {
		wg.Add(1)
		go func(h *Hosted) {
			defer wg.Done()
			reg.Close(h, "service restarting")
		}(h)
	}
	wg.Wait()
}

// ServeViewer bridges one browser to a hosted session and blocks until that connection ends.
//
// speak is the decision the HTTP layer already made from the caller's rights, and it is the
// ONLY thing that lets a keystroke through: a viewer without it can send whatever it likes and
// none of it reaches the session. Read-only is a property of the connection, not of the UI.
func (reg *HostedRegistry) ServeViewer(h *Hosted, conn *websocket.Conn, user string, speak bool, from string) {
	c := newClient(conn)
	if err := h.addViewer(c, user, reg.maxViewers); err != nil {
		code, reason := CloseSessionEnded, "session ended"
		if errors.Is(err, ErrTooMany) {
			code, reason = CloseTerminated, "too many viewers"
		}
		c.evict(code, reason)
		c.writeLoop()
		return
	}
	h.rec.Meta("watch", map[string]any{"user": user, "from": from, "speak": speak})

	go c.writeLoop()
	h.readViewer(c, user, speak)

	h.dropViewer(c)
	h.rec.Meta("unwatch", map[string]any{"user": user, "from": from})
	c.evict(CloseResync, "detached")
}

// addViewer publishes c and hands it the scrollback in the SAME critical section, so no live
// byte can overtake the replay (the same rule attach follows for a login shell).
func (h *Hosted) addViewer(c *client, user string, max int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrGone
	}
	if len(h.viewers) >= max {
		return ErrTooMany
	}
	if snap := h.ring.snapshot(); len(snap) > 0 {
		c.out <- append([]byte(replayPreamble), snap...)
	}
	h.viewers[c] = user
	return nil
}

func (h *Hosted) dropViewer(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.viewers, c)
}

// readViewer pumps one browser's frames. Keystrokes become lines (see lineEditor); a viewer
// without the speak right has its input dropped on the floor, and hears why once.
func (h *Hosted) readViewer(c *client, user string, speak bool) {
	conn := c.conn
	conn.SetReadLimit(maxInputFrame)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	var (
		editor lineEditor
		told   bool
	)
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if mt != websocket.BinaryMessage {
			continue // a hosted session has no PTY, so a resize has nothing to set
		}
		if !speak {
			if !told {
				told = true
				h.notify(c, "You may watch this session but not write into it.")
			}
			continue
		}
		echo, lines := editor.feed(data)
		if len(echo) > 0 {
			// Local echo, to this connection only. The line is not part of the session until it
			// is submitted, so it belongs on the typist's screen and nowhere else — least of all
			// in the record, which must not fill with half-typed words.
			h.send(c, echo)
		}
		for _, line := range lines {
			if err := h.speak(user, line); err != nil {
				h.notify(c, refusalText(err))
				if errors.Is(err, ErrGone) {
					return
				}
			}
		}
	}
}

func refusalText(err error) string {
	switch {
	case errors.Is(err, ErrGone):
		return "This session has ended."
	case errors.Is(err, ErrNotAccepting):
		return "The session is not taking input right now — your message was not delivered."
	default:
		return "Your message could not be delivered."
	}
}

// send queues bytes for one viewer, dropping them rather than blocking.
func (h *Hosted) send(c *client, b []byte) {
	select {
	case c.out <- b:
	default:
	}
}

// notify sends one viewer an out-of-band message on the control channel the SDK terminal
// already understands, so a refusal reaches the person instead of being swallowed.
func (h *Hosted) notify(c *client, msg string) {
	b, err := json.Marshal(map[string]string{"type": "error", "message": msg})
	if err != nil {
		return
	}
	select {
	case c.ctrl <- b:
	default:
	}
}

// lineEditor turns keystrokes into lines.
//
// It lives here, once, rather than in every provider that wants to be written into: line
// editing is terminal behaviour, and this is the terminal service. A provider receives whole
// lines with an author and never has to think about backspace, arrow keys or a rune split
// across two frames.
type lineEditor struct {
	buf    []byte
	inEsc  bool
	escSeq bool // we have seen the '[' of a CSI sequence
}

// feed consumes one frame of keystrokes and reports what to echo to the person typing and
// which lines they completed.
func (e *lineEditor) feed(p []byte) (echo []byte, lines []string) {
	for _, b := range p {
		// Arrow keys, function keys and mouse reports arrive as escape sequences. There is no
		// cursor to move in a one-line composer, so they are swallowed whole — otherwise their
		// bytes would land in the message as garbage.
		if e.inEsc {
			if e.escSeq {
				if b >= 0x40 && b <= 0x7e {
					e.inEsc, e.escSeq = false, false
				}
			} else if b == '[' || b == 'O' {
				e.escSeq = true
			} else {
				e.inEsc = false
			}
			continue
		}
		switch {
		case b == 0x1b:
			e.inEsc = true
		case b == '\r' || b == '\n':
			line := strings.TrimSpace(string(e.buf))
			e.buf = e.buf[:0]
			echo = append(echo, '\r', '\n')
			if line != "" {
				lines = append(lines, line)
			}
		case b == 0x7f || b == 0x08: // backspace / delete
			if len(e.buf) > 0 {
				_, size := utf8.DecodeLastRune(e.buf)
				e.buf = e.buf[:len(e.buf)-size]
				echo = append(echo, '\b', ' ', '\b')
			}
		case b == 0x15: // Ctrl-U — kill the line
			echo = append(echo, eraseLine(e.buf)...)
			e.buf = e.buf[:0]
		case b == 0x03: // Ctrl-C — abandon the line
			e.buf = e.buf[:0]
			echo = append(echo, '^', 'C', '\r', '\n')
		case b >= 0x20 && b != 0x7f:
			if len(e.buf) >= maxLineLen {
				continue // refuse to grow without bound; the visible line simply stops
			}
			e.buf = append(e.buf, b)
			echo = append(echo, b)
		}
	}
	return echo, lines
}

// eraseLine walks the cursor back over what is on screen. Counted in RUNES, because that is
// what the terminal drew.
func eraseLine(buf []byte) []byte {
	n := utf8.RuneCount(buf)
	out := make([]byte, 0, n*3)
	for i := 0; i < n; i++ {
		out = append(out, '\b', ' ', '\b')
	}
	return out
}
