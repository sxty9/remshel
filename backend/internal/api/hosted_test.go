package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/user"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"

	"remshel/internal/auth"
	"remshel/internal/shell"
)

// These drive the hosted-session surface end to end over real HTTP and real WebSockets: a
// service opens a session and feeds it, a person watches it and writes into it, and the record
// outlives both. The identity is a genuine holistic session token for the account the tests run
// as, so the auth path is the production one rather than a stand-in.

const testSecret = "test-provider-secret-long-enough"

// self is the OS account these tests run as, and one of its groups. Both are read from the host
// rather than assumed: the account has to exist for the session verifier to resolve it.
func self(t *testing.T) (string, string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	gids, err := u.GroupIds()
	if err != nil || len(gids) == 0 {
		t.Skipf("no groups for %s: %v", u.Username, err)
	}
	g, err := user.LookupGroupId(gids[0])
	if err != nil {
		t.Skipf("group %s does not resolve: %v", gids[0], err)
	}
	return u.Username, g.Name
}

type harness struct {
	srv    *httptest.Server
	hosted *shell.HostedRegistry
	user   string
	jwt    string
	ids    []string
}

// newHarness stands the service up. admin decides whether the caller holds every right (the
// group that confers admin is one of theirs) or none at all (it is a group nobody has) — which
// is how these tests reach both sides of a rights check without inventing accounts on the host.
func newHarness(t *testing.T, admin bool, providerSecret string) *harness {
	t.Helper()
	username, group := self(t)
	adminGroup := "hp-no-such-admin-group"
	if admin {
		adminGroup = group
	}
	secret := []byte("test-session-secret")
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":  username,
		"type": "access",
		"exp":  time.Now().Add(time.Hour).Unix(),
	}).SignedString(secret)
	if err != nil {
		t.Fatalf("signing a session token: %v", err)
	}

	h := &harness{user: username, jwt: tok}

	dir := t.TempDir()
	// Registered here, immediately after the directory exists, so it runs just BEFORE that
	// directory is removed. A session ends in a server goroutine — when a provider's connection
	// drops, the handler notices some moments later — and that goroutine writes the session's
	// record on its way out. Waiting for every session to have left the live registry is what
	// makes those writes finished rather than in flight (see HostedRegistry.Close).
	t.Cleanup(func() {
		for _, id := range h.ids {
			waitFor(t, func() bool { return h.hosted.Live(id) == nil }, "session "+id+" to finish closing")
		}
	})
	h.hosted = shell.NewHostedRegistry(dir, nil)
	t.Cleanup(h.hosted.Shutdown)
	mgr := shell.NewManager(t.TempDir())
	t.Cleanup(mgr.Shutdown)

	s := New(auth.NewVerifier(secret, adminGroup), mgr, h.hosted, auth.NewProviderAuth([]byte(providerSecret)))
	h.srv = httptest.NewServer(s.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

// as makes a request carrying the holistic session, the way the dashboard does.
func (h *harness) as(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = strings.NewReader(string(b))
	} else {
		rdr = strings.NewReader("")
	}
	req, err := http.NewRequest(method, h.srv.URL+base+path, rdr)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: "h_access", Value: h.jwt})
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// asProvider makes a request carrying the shared provider secret and no session.
func (h *harness) asProvider(t *testing.T, method, path, secret string, body any) *http.Response {
	t.Helper()
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			t.Fatalf("marshal: %v", err)
		}
	}
	req, err := http.NewRequest(method, h.srv.URL+base+path, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (h *harness) open(t *testing.T) string {
	return h.openWith(t, "hp_devlab_session_watch", "hp_devlab_session_speak")
}

func (h *harness) openWith(t *testing.T, watch, speak string) string {
	t.Helper()
	resp := h.asProvider(t, http.MethodPost, "hosted", testSecret, shell.HostedSpec{
		Provider:   "devlab",
		Title:      "implement — remshel",
		WatchRight: watch,
		SpeakRight: speak,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("opening a session: status %d", resp.StatusCode)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == "" {
		t.Fatalf("no id came back: %v", err)
	}
	h.ids = append(h.ids, out.ID)
	return out.ID
}

func wsURL(t *testing.T, srv *httptest.Server, path string) string {
	t.Helper()
	return "ws" + strings.TrimPrefix(srv.URL, "http") + base + path
}

// dialFeed opens the provider's end. No Origin header — a provider is not a browser.
func (h *harness) dialFeed(t *testing.T, id, secret string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(t, h.srv, "hosted/"+id+"/feed"),
		http.Header{"Authorization": {"Bearer " + secret}})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dialling the feed: %v (status %d)", err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// dialViewer opens a person's end, through the one terminal endpoint remshel already had.
func (h *harness) dialViewer(t *testing.T, id string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	u, _ := url.Parse(h.srv.URL)
	d := websocket.Dialer{Jar: nil}
	return d.Dial(wsURL(t, h.srv, "pty?session="+id), http.Header{
		"Origin": {h.srv.URL},
		"Cookie": {"h_access=" + h.jwt},
		"Host":   {u.Host},
	})
}

func mustDialViewer(t *testing.T, h *harness, id string) *websocket.Conn {
	t.Helper()
	conn, resp, err := h.dialViewer(t, id)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("watching the session: %v (status %d)", err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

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

// The whole path in one test: a service opens a session and feeds it, a person watches it live,
// types into it, and the words reach the running program with their name on them.
func TestASessionIsWatchedLiveAndWrittenInto(t *testing.T) {
	h := newHarness(t, true, testSecret)
	id := h.open(t)

	feed := h.dialFeed(t, id, testSecret)
	viewer := mustDialViewer(t, h, id)

	// What the program prints reaches the browser while it is running.
	if err := feed.WriteMessage(websocket.BinaryMessage, []byte("reading the manifest\r\n")); err != nil {
		t.Fatalf("feeding: %v", err)
	}
	readUntil(t, viewer, "reading the manifest")

	// What the person types reaches the program.
	if err := viewer.WriteMessage(websocket.BinaryMessage, []byte("try the other manifest\r")); err != nil {
		t.Fatalf("typing: %v", err)
	}
	_ = feed.SetReadDeadline(time.Now().Add(5 * time.Second))
	var in struct {
		Type, By, Text string
	}
	for {
		mt, data, err := feed.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for the typed line: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		if err := json.Unmarshal(data, &in); err != nil {
			t.Fatalf("input frame is not JSON: %v", err)
		}
		break
	}
	if in.Type != "input" || in.Text != "try the other manifest" || in.By != h.user {
		t.Fatalf("the program received %+v", in)
	}

	// And the session now says a person took part in it.
	var view hostedView
	resp := h.as(t, http.MethodGet, "hosted/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reading the session: status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !view.Open || !view.CanSpeak {
		t.Fatalf("session reads as %+v", view)
	}
	if !view.Intervened || len(view.Interventions) != 1 || view.Interventions[0].User != h.user {
		t.Fatalf("the run does not say who wrote into it: %+v", view.Interventions)
	}
}

// Reloading the page is the ordinary case, not a special one: the same id leads back into the
// same session, and the server replays what is already on the screen.
func TestReloadingReturnsToTheSameSessionAtTheSamePlace(t *testing.T) {
	h := newHarness(t, true, testSecret)
	id := h.open(t)
	feed := h.dialFeed(t, id, testSecret)

	first := mustDialViewer(t, h, id)
	if err := feed.WriteMessage(websocket.BinaryMessage, []byte("step one\r\n")); err != nil {
		t.Fatalf("feeding: %v", err)
	}
	readUntil(t, first, "step one")
	_ = first.Close() // the page goes away

	again := mustDialViewer(t, h, id)
	readUntil(t, again, "step one") // …and comes back to what was there
	if err := feed.WriteMessage(websocket.BinaryMessage, []byte("step two\r\n")); err != nil {
		t.Fatalf("feeding: %v", err)
	}
	readUntil(t, again, "step two")
}

// A session is not addressed, it is named. Whether a particular one exists is itself something
// you need the right to learn, so somebody without it gets what a made-up id gets.
func TestASessionIsInvisibleWithoutTheWatchRight(t *testing.T) {
	// A properly signed-in person — not an admin, and holding neither of the two rights this
	// session names. The session exists and is running; they must not be able to tell.
	h := newHarness(t, false, testSecret)
	id := h.openWith(t, "hp_remshel_test_watch", "hp_remshel_test_speak")
	h.dialFeed(t, id, testSecret)

	if h.hosted.Live(id) == nil {
		t.Fatal("the session under test is not running, so hiding it proves nothing")
	}
	for _, path := range []string{"hosted/" + id, "hosted/" + id + "/transcript"} {
		if got := h.as(t, http.MethodGet, path, nil).StatusCode; got != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, got)
		}
	}
	// The live route hides it too — the rights check is not a decoration on the read routes.
	if _, resp, err := h.dialViewer(t, id); err == nil {
		t.Fatal("a session was watched without the watch right")
	} else if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("watching without the right gave %v, want 404", resp)
	}
}

// Watching does not end when the session does: the live stream is gone, the record is not, and
// it is read through the same route it was read through while the session ran.
func TestTheRecordOutlivesTheSession(t *testing.T) {
	h := newHarness(t, true, testSecret)
	id := h.open(t)
	feed := h.dialFeed(t, id, testSecret)

	viewer := mustDialViewer(t, h, id)
	if err := feed.WriteMessage(websocket.BinaryMessage, []byte("the work happened here\r\n")); err != nil {
		t.Fatalf("feeding: %v", err)
	}
	readUntil(t, viewer, "the work happened here")

	// The provider goes away — which is the only thing that ends a hosted session.
	_ = feed.Close()
	waitFor(t, func() bool { return h.hosted.Live(id) == nil }, "the session to end")

	// The live route is honest about it…
	if _, resp, err := h.dialViewer(t, id); err == nil {
		t.Fatal("a finished session still accepted a live viewer")
	} else if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("watching a finished session gave %v", resp)
	}

	// …and the record answers instead, through the route it always did.
	resp := h.as(t, http.MethodGet, "hosted/"+id+"/transcript", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reading the record: status %d", resp.StatusCode)
	}
	var portion shell.TranscriptPortion
	if err := json.NewDecoder(resp.Body).Decode(&portion); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var sb strings.Builder
	for _, c := range portion.Chunks {
		b, _ := base64.StdEncoding.DecodeString(c.B)
		sb.Write(b)
	}
	if !strings.Contains(sb.String(), "the work happened here") {
		t.Fatalf("the record lost what was on the screen: %q", sb.String())
	}

	var view hostedView
	if err := json.NewDecoder(h.as(t, http.MethodGet, "hosted/"+id, nil).Body).Decode(&view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Open || view.ClosedAt == nil {
		t.Fatalf("a finished session reads as %+v", view)
	}
}

// The provider surface is not a browser's to reach: not without the secret, not with an Origin
// header, and not at all on an instance that configures no provider.
func TestTheProviderSurfaceIsOutOfABrowsersReach(t *testing.T) {
	h := newHarness(t, true, testSecret)
	spec := shell.HostedSpec{Provider: "devlab", WatchRight: "hp_a_watch", SpeakRight: "hp_a_speak"}

	if got := h.asProvider(t, http.MethodPost, "hosted", "", spec).StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("without a secret = %d, want 401", got)
	}
	if got := h.asProvider(t, http.MethodPost, "hosted", "wrong-secret-but-long-enough", spec).StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("with the wrong secret = %d, want 401", got)
	}

	// The right secret, but sent from a page.
	b, _ := json.Marshal(spec)
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+base+"hosted", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testSecret)
	req.Header.Set("Origin", "https://example.invalid")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("from a browser = %d, want 401", resp.StatusCode)
	}

	// And an instance with no provider secret has the surface shut, not standing open.
	off := newHarness(t, true, "")
	if got := off.asProvider(t, http.MethodPost, "hosted", testSecret, spec).StatusCode; got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured = %d, want 503", got)
	}
}

// Two providers on one session would interleave into a record that reconstructs nothing.
func TestASessionTakesOnlyOneFeed(t *testing.T) {
	h := newHarness(t, true, testSecret)
	id := h.open(t)
	h.dialFeed(t, id, testSecret)

	_, resp, err := websocket.DefaultDialer.Dial(wsURL(t, h.srv, "hosted/"+id+"/feed"),
		http.Header{"Authorization": {"Bearer " + testSecret}})
	if err == nil {
		t.Fatal("a second provider was let in")
	}
	if resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("second feed gave %v, want 409", resp)
	}
}

// Watching and writing are two rights, not two levels of one.
func TestRightsForKeepsWatchingAndWritingApart(t *testing.T) {
	const watch, speak = "hp_devlab_session_watch", "hp_devlab_session_speak"
	for _, tc := range []struct {
		name             string
		user             auth.User
		wantW, wantSpeak bool
	}{
		{"neither right", auth.User{Groups: []string{"users"}}, false, false},
		{"the watch right alone", auth.User{Groups: []string{watch}}, true, false},
		{"the speak right alone", auth.User{Groups: []string{speak}}, false, true},
		{"both", auth.User{Groups: []string{watch, speak}}, true, true},
		{"an admin", auth.User{IsAdmin: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotS := rightsFor(&tc.user, watch, speak)
			if gotW != tc.wantW || gotS != tc.wantSpeak {
				t.Fatalf("watch=%t speak=%t, want watch=%t speak=%t", gotW, gotS, tc.wantW, tc.wantSpeak)
			}
		})
	}
}

func TestNoOrigin(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if !noOrigin(r) {
		t.Fatal("a request without an Origin was taken for a browser")
	}
	r.Header.Set("Origin", "https://example.invalid")
	if noOrigin(r) {
		t.Fatal("a request from a browser passed the provider's origin guard")
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}
