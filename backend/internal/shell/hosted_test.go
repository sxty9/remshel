package shell

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A hosted session is watched by several people at once and written into by some of them, which
// is where its hard cases live: a viewer that cannot keep up must not slow the program being
// watched, a viewer without the speak right must not reach it at all, and the record must stay
// readable once everything is over. These drive it over real WebSockets. Run them with -race.

func testRegistry(t *testing.T) *HostedRegistry {
	t.Helper()
	reg := NewHostedRegistry(t.TempDir(), nil)
	t.Cleanup(reg.Shutdown)
	return reg
}

func testSpec() HostedSpec {
	return HostedSpec{
		Provider:   "devlab",
		Title:      "implement — remshel",
		WatchRight: "hp_devlab_session_watch",
		SpeakRight: "hp_devlab_session_speak",
	}
}

func openHosted(t *testing.T, reg *HostedRegistry) *Hosted {
	t.Helper()
	h, err := reg.Open(testSpec())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return h
}

// viewerServer exposes one hosted session the way api.pty does for a watcher.
func viewerServer(t *testing.T, reg *HostedRegistry, h *Hosted, user string, speak bool) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		reg.ServeViewer(h, conn, user, speak, r.RemoteAddr)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// nextInput waits for one typed line to reach the provider.
func nextInput(t *testing.T, h *Hosted) HostedInput {
	t.Helper()
	select {
	case in := <-h.Inputs():
		return in
	case <-time.After(5 * time.Second):
		t.Fatal("no input reached the provider")
		return HostedInput{}
	}
}

// readControl waits for a JSON control frame (the refusal a viewer is owed).
func readControl(t *testing.T, conn *websocket.Conn) map[string]string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for a control frame: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg map[string]string
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("control frame is not JSON: %v", err)
		}
		return msg
	}
}

// The headline feature: everybody watching sees the same session, live, and somebody who joins
// late is caught up from the scrollback rather than starting on a blank screen.
func TestEveryViewerSeesTheSessionAndLatecomersAreCaughtUp(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	first := dial(t, viewerServer(t, reg, h, "alice", false))
	if err := h.Output([]byte("reading the manifest\r\n")); err != nil {
		t.Fatalf("output: %v", err)
	}
	readUntil(t, first, "reading the manifest")

	// A second person opens the session after it has been running for a while.
	late := dial(t, viewerServer(t, reg, h, "bob", false))
	readUntil(t, late, "reading the manifest")

	if err := h.Output([]byte("done\r\n")); err != nil {
		t.Fatalf("output: %v", err)
	}
	readUntil(t, first, "done")
	readUntil(t, late, "done")

	if got := h.Viewers(); got != 2 {
		t.Fatalf("viewers = %d, want 2", got)
	}
}

// Visibility is a window, not a valve. A viewer that stops reading is dropped; the session and
// everybody else carry on, and the dropped viewer gets the scrollback when it comes back.
func TestASlowViewerIsDroppedAndTheSessionRunsOn(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	// A viewer that is not draining its queue at all. Attached the way the WebSocket handler
	// attaches one, but with nothing pulling from it — which is what a browser on a stalled
	// connection amounts to, without having to fill a kernel socket buffer to reproduce it.
	stuck := newClient(nil)
	if err := h.addViewer(stuck, "slow", reg.maxViewers); err != nil {
		t.Fatalf("attach: %v", err)
	}
	healthy := dial(t, viewerServer(t, reg, h, "quick", false))

	for i := 0; i < outBuffer*2; i++ {
		if err := h.Output([]byte(fmt.Sprintf("line %d\r\n", i))); err != nil {
			t.Fatalf("output %d: %v", i, err)
		}
	}
	select {
	case <-stuck.quit:
	default:
		t.Fatal("a viewer that never reads was kept, which would stall the session")
	}
	if got := int(stuck.code.Load()); got != CloseResync {
		t.Fatalf("close code = %d, want CloseResync (%d)", got, CloseResync)
	}
	h.dropViewer(stuck)
	if h.Closed() {
		t.Fatal("the session ended because one viewer fell behind")
	}

	// The healthy viewer is still being served, and the session still accepts output.
	if err := h.Output([]byte("still going\r\n")); err != nil {
		t.Fatalf("output after the drop: %v", err)
	}
	readUntil(t, healthy, "still going")

	// Re-attaching replays what the dropped viewer missed.
	back := dial(t, viewerServer(t, reg, h, "slow", false))
	readUntil(t, back, "still going")
}

// The cap on open sessions holds even when a burst of opens arrives at once — the check and the
// insert are two steps, and a slot taken between them would let the burst land past the cap.
func TestTheOpenSessionCapHoldsUnderABurst(t *testing.T) {
	reg := testRegistry(t)
	reg.maxOpen = 4

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		made    int
		tooMany int
	)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := reg.Open(testSpec())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				made++
			case errors.Is(err, ErrTooMany):
				tooMany++
			default:
				t.Errorf("open: %v", err)
			}
		}()
	}
	wg.Wait()

	if made != reg.maxOpen || made+tooMany != 24 {
		t.Fatalf("%d sessions opened and %d refused, want %d and %d", made, tooMany, reg.maxOpen, 24-reg.maxOpen)
	}
}

// Opening a session and feeding it are two calls. A provider that dies between them must not
// leave a session that will never show anything, holding a slot for the life of the daemon.
func TestASessionNobodyEverFedIsCollected(t *testing.T) {
	reg := testRegistry(t)

	fed := openHosted(t, reg)
	if err := fed.ClaimFeed(); err != nil {
		t.Fatalf("claim: %v", err)
	}
	orphan := openHosted(t, reg)

	// Both are young, so a sweep leaves both alone.
	reg.sweep()
	if reg.Live(orphan.ID) == nil {
		t.Fatal("a session was collected before its provider had a chance to arrive")
	}

	// Age them past the grace period. Under the session lock, because the background sweep
	// reads this field under the same one.
	for _, h := range []*Hosted{fed, orphan} {
		h.mu.Lock()
		h.OpenedAt = time.Now().Add(-2 * unfedGrace)
		h.mu.Unlock()
	}
	reg.sweep()

	if reg.Live(orphan.ID) != nil {
		t.Fatal("a session whose provider never arrived is still holding a slot")
	}
	if reg.Live(fed.ID) == nil {
		t.Fatal("a session that IS being fed was collected")
	}
	// It is collected, not erased: the record says it existed and that it ended.
	m, err := reg.Meta(orphan.ID)
	if err != nil || m.ClosedAt == nil {
		t.Fatalf("the collected session left no finished record: %+v (%v)", m, err)
	}
}

// A right taken away ENDS the watching, it does not merely refuse the next attach — the rule
// remshel already applies to a revoked shell. Without it, a right revoked while somebody has a
// session open keeps working for as long as they stay on the page.
func TestRevokingTheWatchRightDropsSomebodyWhoIsWatching(t *testing.T) {
	var (
		mu      sync.Mutex
		allowed = true
		fails   = false
	)
	reg := NewHostedRegistry(t.TempDir(), func(user, right string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if fails {
			return false, errors.New("the group database is away")
		}
		return allowed, nil
	})
	t.Cleanup(reg.Shutdown)
	h := openHosted(t, reg)

	alice := newClient(nil)
	if err := h.addViewer(alice, "alice", reg.maxViewers); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// Still entitled: a sweep leaves them alone.
	reg.sweep()
	select {
	case <-alice.quit:
		t.Fatal("a viewer who still holds the right was dropped")
	default:
	}

	// The lookup breaks. No answer is not a "no" — cutting somebody off because a group
	// database hiccuped would be the wrong way to be careful.
	mu.Lock()
	fails = true
	mu.Unlock()
	reg.sweep()
	select {
	case <-alice.quit:
		t.Fatal("a viewer was dropped because the lookup failed, not because the right was gone")
	default:
	}

	// The right is taken away for real.
	mu.Lock()
	fails, allowed = false, false
	mu.Unlock()
	reg.sweep()
	select {
	case <-alice.quit:
	default:
		t.Fatal("a viewer kept watching after their right was revoked")
	}
	if got := int(alice.code.Load()); got != CloseTerminated {
		t.Fatalf("close code = %d, want CloseTerminated (%d)", got, CloseTerminated)
	}
}

// Writing into a session is a right of its own: a viewer who holds only the watch right can
// send whatever it likes and none of it reaches the provider. The connection is read-only, not
// the browser.
func TestAWatcherWithoutTheSpeakRightCannotWrite(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	conn := dial(t, viewerServer(t, reg, h, "alice", false))
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("stop what you are doing\r")); err != nil {
		t.Fatalf("write: %v", err)
	}

	msg := readControl(t, conn)
	if msg["type"] != "error" || !strings.Contains(msg["message"], "not write") {
		t.Fatalf("expected a refusal, got %v", msg)
	}
	select {
	case in := <-h.Inputs():
		t.Fatalf("a read-only viewer reached the provider with %q", in.Text)
	case <-time.After(200 * time.Millisecond):
	}
	if m, err := reg.Meta(h.ID); err != nil || m.Intervened() {
		t.Fatalf("a refused message was recorded as an intervention: %+v (%v)", m.Interventions, err)
	}
}

// The whole of the speak path: a typed line reaches the provider with its author, the words go
// into the same record as the rest of the session, and the run stops reading as untouched.
func TestATypedLineReachesTheProviderAndIsRecordedWithItsAuthor(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	conn := dial(t, viewerServer(t, reg, h, "alice", true))
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("try the other manifest\r")); err != nil {
		t.Fatalf("write: %v", err)
	}

	in := nextInput(t, h)
	if in.Text != "try the other manifest" || in.By != "alice" {
		t.Fatalf("provider received %+v", in)
	}

	// The words are in the session's own transcript, attributed.
	meta, err := reg.Meta(h.ID)
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	var spoken bool
	for _, rec := range readRecords(t, meta.Transcript) {
		if rec["dir"] != "i" {
			continue
		}
		b, _ := base64.StdEncoding.DecodeString(rec["b"].(string))
		if strings.TrimSpace(string(b)) == "try the other manifest" && rec["by"] == "alice" {
			spoken = true
		}
	}
	if !spoken {
		t.Fatal("the typed line is not in the transcript with its author")
	}

	// And the session says a person took part in it.
	waitFor(t, func() bool {
		m, err := reg.Meta(h.ID)
		return err == nil && m.Intervened() && m.Interventions[0].User == "alice"
	}, "the intervention to be recorded")

	m, _ := reg.Meta(h.ID)
	if got := m.Interventions[0].Lines; got != 1 {
		t.Fatalf("lines = %d, want 1", got)
	}
}

// A person typing sees what they type before they send it, and nobody else does: a half-typed
// line is not part of the session, so it stays off everyone else's screen and out of the record.
func TestTypingIsEchoedOnlyToTheTypist(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	typist := dial(t, viewerServer(t, reg, h, "alice", true))
	onlooker := dial(t, viewerServer(t, reg, h, "bob", false))

	if err := typist.WriteMessage(websocket.BinaryMessage, []byte("hel")); err != nil {
		t.Fatalf("write: %v", err)
	}
	readUntil(t, typist, "hel")

	// The onlooker sees the provider's output and nothing of the half-typed word.
	if err := h.Output([]byte("MARKER\r\n")); err != nil {
		t.Fatalf("output: %v", err)
	}
	readUntil(t, onlooker, "MARKER")
	// (readUntil fails on anything but a clean read, so reaching here with only MARKER seen
	// means "hel" never arrived before it.)
}

// A session that ends stays readable. The live stream is gone; the record is not, and it still
// says who was involved.
func TestAClosedSessionStaysReadable(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	conn := dial(t, viewerServer(t, reg, h, "alice", true))
	if err := h.Output([]byte("the work happened here\r\n")); err != nil {
		t.Fatalf("output: %v", err)
	}
	readUntil(t, conn, "the work happened here")
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("carry on\r")); err != nil {
		t.Fatalf("write: %v", err)
	}
	nextInput(t, h)

	reg.Close(h, "provider disconnected")

	if code := closeCode(t, conn); code != CloseSessionEnded {
		t.Fatalf("close code = %d, want CloseSessionEnded (%d)", code, CloseSessionEnded)
	}
	if reg.Live(h.ID) != nil {
		t.Fatal("a closed session is still live")
	}

	meta, err := reg.Meta(h.ID)
	if err != nil {
		t.Fatalf("the record of a closed session is gone: %v", err)
	}
	if meta.ClosedAt == nil {
		t.Fatal("the record does not say the session closed")
	}
	if !meta.Intervened() {
		t.Fatal("the record of a session somebody wrote into reads as untouched")
	}
	portion, err := ReadTranscript(meta.Transcript, 0, 0)
	if err != nil {
		t.Fatalf("reading the record: %v", err)
	}
	if !strings.Contains(portionText(t, portion), "the work happened here") {
		t.Fatal("the record does not hold what was on the screen")
	}
}

// Closing is the one teardown path and it is idempotent: the provider disconnecting, an audit
// failure and a daemon shutdown can all arrive at once.
func TestClosingTwiceIsHarmless(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)
	reg.Close(h, "first")
	reg.Close(h, "second")
	reg.Shutdown()

	if err := h.Output([]byte("late")); err == nil {
		t.Fatal("a closed session accepted output")
	}
	if _, err := reg.Meta(h.ID); err != nil {
		t.Fatalf("the record did not survive: %v", err)
	}
}

// Two providers on one session would interleave into a transcript that reconstructs nothing, so
// the second is refused rather than taking the first one over.
func TestOnlyOneProviderMayFeedASession(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)
	if err := h.ClaimFeed(); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := h.ClaimFeed(); err != ErrFeedTaken {
		t.Fatalf("second claim = %v, want ErrFeedTaken", err)
	}
	reg.Close(h, "done")
	if err := h.ClaimFeed(); err != ErrGone {
		t.Fatalf("claim on a closed session = %v, want ErrGone", err)
	}
}

// A provider cannot widen its own audience by accident: a right that is empty, or that is not
// an hp_ group, would silently mean "anybody" or name an unrelated system group.
func TestOpenRefusesRightsThatAreNotRights(t *testing.T) {
	reg := testRegistry(t)
	for _, tc := range []struct {
		name string
		spec HostedSpec
	}{
		{"no watch right", HostedSpec{Provider: "devlab", SpeakRight: "hp_devlab_session_speak"}},
		{"no speak right", HostedSpec{Provider: "devlab", WatchRight: "hp_devlab_session_watch"}},
		{"a system group", HostedSpec{Provider: "devlab", WatchRight: "sudo", SpeakRight: "sudo"}},
		{"no provider", HostedSpec{WatchRight: "hp_a_watch", SpeakRight: "hp_a_speak"}},
		{"a provider path", HostedSpec{Provider: "../etc", WatchRight: "hp_a_watch", SpeakRight: "hp_a_speak"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := reg.Open(tc.spec); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// An input queue the provider has stopped draining says so, instead of swallowing the message
// and letting the person believe they were heard.
func TestInputIsRefusedWhenTheProviderStoppedReading(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)

	for i := 0; i < feedQueue; i++ {
		if err := h.speak("alice", fmt.Sprintf("line %d", i)); err != nil {
			t.Fatalf("speak %d: %v", i, err)
		}
	}
	if err := h.speak("alice", "one too many"); err != ErrNotAccepting {
		t.Fatalf("speak = %v, want ErrNotAccepting", err)
	}
}

// ─── the line editor ───────────────────────────────────────────────────────────────────────

func TestLineEditor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
		want   []string
	}{
		{"a plain line", []string{"hello\r"}, []string{"hello"}},
		{"two lines in one frame", []string{"one\rtwo\r"}, []string{"one", "two"}},
		{"a line split across frames", []string{"hel", "lo\r"}, []string{"hello"}},
		{"backspace erases", []string{"helxx\x7f\x7fo\r"}, []string{"helo"}},
		{"ctrl-u kills the line", []string{"junk\x15real\r"}, []string{"real"}},
		{"ctrl-c abandons it", []string{"junk\x03real\r"}, []string{"real"}},
		{"an empty line is not a message", []string{"\r\r  \r"}, nil},
		{"arrow keys are swallowed", []string{"a\x1b[Db\r"}, []string{"ab"}},
		{"a rune split across frames survives", []string{"caf\xc3", "\xa9\r"}, []string{"café"}},
		{"backspace erases a whole rune", []string{"café\x7f\r"}, []string{"caf"}},
		{"newline submits too", []string{"hello\n"}, []string{"hello"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				e   lineEditor
				got []string
			)
			for _, f := range tc.frames {
				_, lines := e.feed([]byte(f))
				got = append(got, lines...)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLineEditorRefusesToGrowWithoutBound(t *testing.T) {
	var e lineEditor
	e.feed([]byte(strings.Repeat("x", maxLineLen*2)))
	_, lines := e.feed([]byte("\r"))
	if len(lines) != 1 || len(lines[0]) != maxLineLen {
		t.Fatalf("line length = %d, want %d", len(lines[0]), maxLineLen)
	}
}

// ─── the portioned reader ──────────────────────────────────────────────────────────────────

func portionText(t *testing.T, p TranscriptPortion) string {
	t.Helper()
	var sb strings.Builder
	for _, c := range p.Chunks {
		b, err := base64.StdEncoding.DecodeString(c.B)
		if err != nil {
			t.Fatalf("chunk is not base64: %v", err)
		}
		sb.Write(b)
	}
	return sb.String()
}

// The record is read in portions and never whole: the window opens on the newest end, and
// walking back with `from` reaches everything before it, exactly once and in order.
func TestTranscriptIsReadInPortionsFromTheNewestEnd(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)
	const lines = 250
	for i := 0; i < lines; i++ {
		if err := h.Output([]byte(fmt.Sprintf("line %03d\n", i))); err != nil {
			t.Fatalf("output %d: %v", i, err)
		}
	}
	reg.Close(h, "done")
	meta, err := reg.Meta(h.ID)
	if err != nil {
		t.Fatalf("meta: %v", err)
	}

	// The first window holds the END of the session, not its beginning.
	newest, err := ReadTranscript(meta.Transcript, 0, 20)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(newest.Chunks) != 20 {
		t.Fatalf("window holds %d chunks, want 20", len(newest.Chunks))
	}
	text := portionText(t, newest)
	if !strings.Contains(text, "line 249") || strings.Contains(text, "line 000") {
		t.Fatalf("the first window is not the newest end: %q", text)
	}
	if !newest.More {
		t.Fatal("the reader claims there is nothing before the newest window")
	}

	// Walking back reaches everything, once each, in order.
	seen := portionText(t, newest)
	for cursor, guard := newest.From, 0; cursor > 0; guard++ {
		if guard > lines {
			t.Fatal("paging back never reached the beginning")
		}
		p, err := ReadTranscript(meta.Transcript, cursor, 20)
		if err != nil {
			t.Fatalf("read at %d: %v", cursor, err)
		}
		if p.From >= cursor {
			t.Fatalf("the cursor did not move: %d -> %d", cursor, p.From)
		}
		seen = portionText(t, p) + seen
		cursor = p.From
	}
	for i := 0; i < lines; i++ {
		want := fmt.Sprintf("line %03d\n", i)
		if strings.Count(seen, want) != 1 {
			t.Fatalf("%q appears %d times across the windows, want once", want, strings.Count(seen, want))
		}
	}
}

// A record still being written reads the same way as a finished one — that is what lets a
// viewer scroll back through a session while it is running.
func TestTranscriptOfARunningSessionIsReadable(t *testing.T) {
	reg := testRegistry(t)
	h := openHosted(t, reg)
	if err := h.Output([]byte("halfway through\n")); err != nil {
		t.Fatalf("output: %v", err)
	}
	meta, err := reg.Meta(h.ID)
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	if meta.ClosedAt != nil {
		t.Fatal("a running session is recorded as closed")
	}
	p, err := ReadTranscript(meta.Transcript, 0, 0)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(portionText(t, p), "halfway through") {
		t.Fatal("the record of a running session is missing its output")
	}
}

// A record read from an id is the ONLY way the filesystem is reached from a request, so the id
// alphabet is what stands between a caller and the rest of the disk.
func TestARecordIsOnlyEverFoundByAWellFormedID(t *testing.T) {
	reg := testRegistry(t)
	for _, id := range []string{"", "../../etc/passwd", "nothex", strings.Repeat("a", 31), strings.Repeat("A", 32)} {
		if _, err := reg.Meta(id); err != ErrNoRecord {
			t.Fatalf("Meta(%q) = %v, want ErrNoRecord", id, err)
		}
		if reg.Live(id) != nil {
			t.Fatalf("Live(%q) resolved", id)
		}
	}
}
