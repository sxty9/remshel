package api

// The hosted-session surface: how a provider hands remshel a session, and how a person watches
// or writes into one.
//
// Two kinds of caller meet here and they authenticate differently, which is the whole shape of
// this file:
//
//	PROVIDER   another holistic service, running as its own account, carrying the shared
//	           provider secret and no session. It opens a session and feeds it.
//	VIEWER     a person in the dashboard, carrying the shared holistic session and no secret.
//	           They watch — and write only if they hold the right the provider named.
//
// A viewer never reaches this file through an address of its own. They attach through the ONE
// terminal endpoint remshel already has (GET pty), with the session id they were given; which
// service is behind it, and where it runs, is not part of the request and could not be. The id
// is enough because remshel resolves the session, its rights and its record from the id alone.

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/websocket"

	"remshel/internal/auth"
	"remshel/internal/shell"
)

// The feed connection talks to a service, not to a browser, so it gets its own deadlines. They
// are deliberately more patient than the browser's: a provider is a long-lived program that may
// go quiet for minutes while whatever it is running thinks.
const (
	feedWriteWait  = 15 * time.Second
	feedPongWait   = 120 * time.Second
	feedPingPeriod = 40 * time.Second
)

// guardProvider authenticates a calling service. The two refusals are kept apart on purpose:
// "not configured" is an operator's missing step and says so, while a wrong secret says only
// that it was wrong.
func (s *Server) guardProvider(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.prov.Configured() {
			writeErr(w, http.StatusServiceUnavailable, "Hosted sessions are not configured on this instance")
			return
		}
		if !s.prov.Check(r) {
			writeErr(w, http.StatusUnauthorized, "Not authenticated")
			return
		}
		h(w, r)
	}
}

// openHosted registers a session a provider is about to feed. It answers with the id and
// nothing else — that id is the whole of what a viewer needs, and the only thing that ever
// travels to one.
func (s *Server) openHosted(w http.ResponseWriter, r *http.Request) {
	var spec shell.HostedSpec
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&spec) != nil {
		writeErr(w, http.StatusBadRequest, "Invalid body")
		return
	}
	h, err := s.hosted.Open(spec)
	if err != nil {
		switch {
		case errors.Is(err, shell.ErrBadHosted):
			// Naming the fault matters here: a provider that mistyped its own right would
			// otherwise see its sessions silently never open.
			writeErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, shell.ErrTooMany):
			writeErr(w, http.StatusConflict, "Too many open sessions")
		case errors.Is(err, shell.ErrClosed):
			writeErr(w, http.StatusServiceUnavailable, "The shell service is restarting")
		default:
			log.Printf("remshel: opening a hosted session for %s failed: %v", spec.Provider, err)
			writeErr(w, http.StatusInternalServerError, "Could not open the session")
		}
		return
	}
	log.Printf("remshel: hosted open  provider=%s id=%s watch=%s speak=%s", h.Provider, h.ID, h.WatchRight, h.SpeakRight)
	writeJSON(w, http.StatusCreated, map[string]string{"id": h.ID})
}

// hostedFeed is the provider's end of a session: its output comes in, the lines people type go
// back out.
//
// The connection ending ends the session — there is nothing left to show — but never the other
// way around: nothing a viewer does, and no failure on this side, reaches back into whatever
// the provider is running. A provider that loses this connection has lost its window, not its
// work.
func (s *Server) hostedFeed(w http.ResponseWriter, r *http.Request) {
	h := s.hosted.Live(r.PathValue("id"))
	if h == nil {
		writeErr(w, http.StatusNotFound, "No such session")
		return
	}
	if err := h.ClaimFeed(); err != nil {
		if errors.Is(err, shell.ErrFeedTaken) {
			writeErr(w, http.StatusConflict, "This session already has a feed")
			return
		}
		writeErr(w, http.StatusGone, "This session has ended")
		return
	}
	conn, err := s.feedUpgrader.Upgrade(w, r, nil)
	if err != nil {
		// The claim is not returnable, and nothing will ever feed this session now.
		s.hosted.Close(h, "feed could not be established")
		return
	}
	defer conn.Close()

	stop := make(chan struct{})
	go s.pumpFeedInput(h, conn, stop)

	reason := "provider disconnected"
	conn.SetReadLimit(1 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(feedPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(feedPongWait))
	})
feed:
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		switch mt {
		case websocket.BinaryMessage:
			if err := h.Output(data); err != nil {
				// The session is already gone (its audit failed, or the daemon is stopping).
				// Leave the loop rather than keep accepting bytes nothing will record.
				reason = "session ended while being fed"
				break feed
			}
		case websocket.TextMessage:
			var ctrl struct {
				Type  string `json:"type"`
				Title string `json:"title"`
			}
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "title" {
				h.Retitle(ctrl.Title)
			}
		}
	}
	close(stop)
	s.hosted.Close(h, reason)
	log.Printf("remshel: hosted close provider=%s id=%s reason=%s", h.Provider, h.ID, reason)
}

// pumpFeedInput is the ONLY goroutine that writes to the provider's connection — the typed
// lines and the keepalive both go through it, because two writers on one WebSocket is a panic
// that would take every other session down with it.
func (s *Server) pumpFeedInput(h *shell.Hosted, conn *websocket.Conn, stop <-chan struct{}) {
	ping := time.NewTicker(feedPingPeriod)
	defer ping.Stop()
	for {
		select {
		case in := <-h.Inputs():
			b, err := json.Marshal(map[string]any{
				"type": "input",
				"by":   in.By,
				"at":   in.At.UTC().Format(time.RFC3339Nano),
				"text": in.Text,
			})
			if err != nil {
				continue
			}
			_ = conn.SetWriteDeadline(time.Now().Add(feedWriteWait))
			if conn.WriteMessage(websocket.TextMessage, b) != nil {
				conn.Close() // unblocks the reader, which ends the session
				return
			}
		case <-ping.C:
			_ = conn.SetWriteDeadline(time.Now().Add(feedWriteWait))
			if conn.WriteMessage(websocket.PingMessage, nil) != nil {
				conn.Close()
				return
			}
		case <-stop:
			return
		}
	}
}

// ─── the viewer's side ─────────────────────────────────────────────────────────────────────

// hostedView is one session as the person watching it sees it.
type hostedView struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Provider string  `json:"provider"`
	Open     bool    `json:"open"`
	OpenedAt string  `json:"openedAt"`
	ClosedAt *string `json:"closedAt,omitempty"`
	// CanSpeak is the server's word on whether THIS caller may write, so a UI never has to
	// guess from a right name it would have to know.
	CanSpeak bool `json:"canSpeak"`
	// Intervened, with who: a session a person wrote into never reads as untouched.
	Intervened    bool                 `json:"intervened"`
	Interventions []shell.Intervention `json:"interventions,omitempty"`
	Viewers       int                  `json:"viewers"`
}

// resolveHosted finds a session by id and enforces the watch right the provider declared.
//
// The rights come from the RECORD, for a live session as much as for one that ended years ago
// — one place decides who may see a session, so a session cannot be watched under one rule
// while it runs and another afterwards.
//
// A caller who may not watch gets exactly what a caller with a made-up id gets. Whether a
// particular session exists is itself something you need the right to learn.
func (s *Server) resolveHosted(w http.ResponseWriter, r *http.Request, u *auth.User) (shell.HostedMeta, *shell.Hosted, bool) {
	id := r.PathValue("id")
	meta, err := s.hosted.Meta(id)
	if err != nil {
		if !errors.Is(err, shell.ErrNoRecord) {
			log.Printf("remshel: reading the record of session %s failed: %v", id, err)
		}
		writeErr(w, http.StatusNotFound, "No such session")
		return shell.HostedMeta{}, nil, false
	}
	if watch, _ := rightsFor(u, meta.WatchRight, meta.SpeakRight); !watch {
		writeErr(w, http.StatusNotFound, "No such session")
		return shell.HostedMeta{}, nil, false
	}
	return meta, s.hosted.Live(id), true
}

// rightsFor is the ENTIRE rights decision for a hosted session, in one place because there is
// one rule: each of the two rights is held on its own terms — admin, or membership in the group
// the provider named for it.
//
// Watching never confers writing. They are two rights and not two levels of one, so holding the
// watch right says nothing at all about the speak right; a person may be given the first and
// never the second, and that is the ordinary case rather than an exception.
func rightsFor(u *auth.User, watchRight, speakRight string) (watch, speak bool) {
	return u.Can(watchRight), u.Can(speakRight)
}

// hostedSession reports one session's state: whether it is still running, whether this caller
// may write into it, and who has written into it so far.
func (s *Server) hostedSession(w http.ResponseWriter, r *http.Request, u *auth.User) {
	meta, live, ok := s.resolveHosted(w, r, u)
	if !ok {
		return
	}
	_, canSpeak := rightsFor(u, meta.WatchRight, meta.SpeakRight)
	view := hostedView{
		ID:            meta.ID,
		Title:         meta.Title,
		Provider:      meta.Provider,
		Open:          live != nil,
		OpenedAt:      meta.OpenedAt.UTC().Format(time.RFC3339),
		CanSpeak:      canSpeak,
		Intervened:    meta.Intervened(),
		Interventions: meta.Interventions,
	}
	if meta.ClosedAt != nil {
		closed := meta.ClosedAt.UTC().Format(time.RFC3339)
		view.ClosedAt = &closed
	}
	if live != nil {
		view.Title, view.Viewers = live.Title(), live.Viewers()
	}
	writeJSON(w, http.StatusOK, view)
}

// hostedTranscript hands back ONE WINDOW of a session's record.
//
// Never the whole record: a session that ran for an hour holds far more than a screen wants,
// and a viewer that joins late wants the end of it, not the beginning. The window opens on the
// newest material; `from` in the answer is where it begins, and passing that back as `before`
// walks further into the past, a window at a time, only as far as somebody actually scrolls.
//
// This is also what makes a finished session readable at all: the live stream is gone, but the
// record is not, and it is read here exactly as it is read while the session runs.
func (s *Server) hostedTranscript(w http.ResponseWriter, r *http.Request, u *auth.User) {
	meta, _, ok := s.resolveHosted(w, r, u)
	if !ok {
		return
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	portion, err := shell.ReadTranscript(meta.Transcript, before, limit)
	if err != nil {
		log.Printf("remshel: reading the transcript of session %s failed: %v", meta.ID, err)
		writeErr(w, http.StatusServiceUnavailable, "The session record is temporarily unavailable")
		return
	}
	writeJSON(w, http.StatusOK, portion)
}

// serveHostedViewer attaches one browser to a live hosted session.
//
// Watching and writing are decided HERE, from the two rights the provider named, and the answer
// travels with the connection. A viewer without the speak right holds a socket that drops
// everything it sends: read-only is a property of this connection, not a button a browser was
// asked not to draw.
func (s *Server) serveHostedViewer(w http.ResponseWriter, r *http.Request, u *auth.User, h *shell.Hosted) {
	watch, speak := rightsFor(u, h.WatchRight, h.SpeakRight)
	if !watch {
		writeErr(w, http.StatusNotFound, "No such session")
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader already answered (a cross-origin attempt, say)
	}
	log.Printf("remshel: hosted watch id=%s user=%s speak=%t", h.ID, u.Username, speak)
	s.hosted.ServeViewer(h, conn, u.Username, speak, r.RemoteAddr)
}

// noOrigin is the feed's upgrade guard, and it is the mirror image of sameOrigin: a browser
// ALWAYS sends an Origin header, so a request without one did not come from a page. Together
// with the provider secret it means the feed cannot be opened from a browser at all — not by a
// hostile page, and not by the dashboard itself.
func noOrigin(r *http.Request) bool { return r.Header.Get("Origin") == "" }
