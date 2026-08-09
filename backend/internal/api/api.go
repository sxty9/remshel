// Package api serves remshel's HTTP surface under /api/services/remshel/, behind the
// shared holistic session. It exposes the user's own shell entitlement (status), their
// live shell sessions (the dashboard's tabs) and a WebSocket that bridges a browser
// terminal to one of them.
//
// Security model:
//   - The target user is ALWAYS the authenticated user (u.Username), never a request
//     parameter, so a caller can only ever open — or reach — their own shell.
//   - The shell runs as that user (via the sudo + remshel-login wrapper), so it is
//     confined to exactly that user's OS rights.
//   - The login shell in /etc/passwd is the single source of truth for access; a
//     nologin user is refused. Because a session now outlives its WebSocket, that check
//     is re-run on EVERY attach, and the manager's reaper sweeps running sessions too —
//     revoking shell access kills the shell, it does not merely block the next connection.
//   - The WebSocket upgrade enforces a same-origin check (CSWSH guard); cookies carry
//     the session, so no token travels in the URL. A WebSocket cannot send a CSRF header,
//     which is exactly why same-origin is its defence; the mutating JSON routes do carry
//     one and are guarded with the double-submit check.
//   - Every session is fully recorded; if recording cannot start, the session is refused.
package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"remshel/internal/auth"
	"remshel/internal/shell"
)

const (
	base    = "/api/services/remshel/"
	service = "remshel"
	version = "0.2.0"
)

// Server wires the session verifier, the shell-session manager, the hosted-session registry
// and the two WS upgraders.
type Server struct {
	v        *auth.Verifier
	mgr      *shell.Manager
	hosted   *shell.HostedRegistry
	prov     *auth.ProviderAuth
	upgrader websocket.Upgrader
	// feedUpgrader serves the provider's end of a hosted session. It is a separate upgrader
	// for one reason: its origin guard is the OPPOSITE one. A browser terminal must come from
	// this origin; a provider must not come from a browser at all.
	feedUpgrader websocket.Upgrader
}

// New builds a server around a session manager (which owns the audit state dir), the hosted
// registry and the provider check.
func New(v *auth.Verifier, mgr *shell.Manager, hosted *shell.HostedRegistry, prov *auth.ProviderAuth) *Server {
	return &Server{
		v:      v,
		mgr:    mgr,
		hosted: hosted,
		prov:   prov,
		upgrader: websocket.Upgrader{
			ReadBufferSize:   4096,
			WriteBufferSize:  4096,
			HandshakeTimeout: 10 * time.Second,
			CheckOrigin:      sameOrigin,
		},
		feedUpgrader: websocket.Upgrader{
			ReadBufferSize:   4096,
			WriteBufferSize:  4096,
			HandshakeTimeout: 10 * time.Second,
			CheckOrigin:      noOrigin,
		},
	}
}

type handler func(w http.ResponseWriter, r *http.Request, u *auth.User)

// Handler returns the routed http.Handler (Go 1.22 method+path patterns).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base+"status", s.guard(s.status))
	mux.HandleFunc("GET "+base+"sessions", s.guard(s.listSessions))
	mux.HandleFunc("POST "+base+"sessions", s.guardCSRF(s.createSession))
	mux.HandleFunc("POST "+base+"sessions/ensure", s.guardCSRF(s.ensureSession))
	mux.HandleFunc("PUT "+base+"sessions/{id}", s.guardCSRF(s.renameSession))
	mux.HandleFunc("DELETE "+base+"sessions/{id}", s.guardCSRF(s.deleteSession))
	mux.HandleFunc("GET "+base+"pty", s.pty) // WebSocket upgrade; authenticates internally

	// Hosted sessions (hosted.go): a session another service runs and remshel shows. The
	// provider's two routes carry the shared provider secret; the viewer's two carry the
	// holistic session, and there is deliberately no third route for WATCHING one — that
	// happens on GET pty above, the terminal endpoint remshel already had.
	mux.HandleFunc("POST "+base+"hosted", s.guardProvider(s.openHosted))
	mux.HandleFunc("GET "+base+"hosted/{id}/feed", s.guardProvider(s.hostedFeed))
	mux.HandleFunc("GET "+base+"hosted/{id}", s.guard(s.hostedSession))
	mux.HandleFunc("GET "+base+"hosted/{id}/transcript", s.guard(s.hostedTranscript))
	mux.HandleFunc("GET "+base+"health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// guard authenticates, then runs the handler with the resolved user.
func (s *Server) guard(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.v.User(r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "Not authenticated")
			return
		}
		h(w, r, u)
	}
}

// guardCSRF is guard plus the double-submit check every mutating route needs: without it a
// cross-site page could ride the victim's cookie to open or close their shells.
func (s *Server) guardCSRF(h handler) http.HandlerFunc {
	return s.guard(func(w http.ResponseWriter, r *http.Request, u *auth.User) {
		if !s.v.CheckCSRF(r) {
			writeErr(w, http.StatusForbidden, "Invalid CSRF token")
			return
		}
		h(w, r, u)
	})
}

// status reports whether the caller is shell-entitled (login shell != nologin) and
// which shell would run — read live from the OS, the single source of truth.
func (s *Server) status(w http.ResponseWriter, _ *http.Request, u *auth.User) {
	sh, ok, err := shell.Enabled(u.Username)
	if err != nil {
		log.Printf("remshel: entitlement lookup for %s failed: %v", u.Username, err)
		writeErr(w, http.StatusServiceUnavailable, "Shell status is temporarily unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service": service,
		"version": version,
		"user":    u.Username,
		"enabled": ok,
		"shell":   sh,
	})
}

// entitled resolves the caller's shell, or writes the refusal itself. When the OS cannot be asked
// we refuse the request rather than guess — that is free, because the caller can simply retry
// (unlike the reaper, which would have to destroy a running shell to "fail closed"; see sweep).
func (s *Server) entitled(w http.ResponseWriter, u *auth.User) (string, bool) {
	sh, ok, err := shell.Enabled(u.Username)
	switch {
	case err != nil:
		log.Printf("remshel: entitlement lookup for %s failed: %v", u.Username, err)
		writeErr(w, http.StatusServiceUnavailable, "Shell access cannot be verified right now")
		return "", false
	case !ok:
		writeErr(w, http.StatusForbidden, "Shell access is disabled")
		return "", false
	}
	return sh, true
}

// sessionJSON is one tab as the dashboard sees it. Ephemeral provider sessions are never
// listed, so an id here is always one the user may attach to.
type sessionJSON struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Shell     string `json:"shell"`
	CreatedAt string `json:"createdAt"`
	Attached  bool   `json:"attached"`
}

func meta(s *shell.Session) sessionJSON {
	return sessionJSON{
		ID:        s.ID,
		Title:     s.Title(),
		Shell:     s.Shell,
		CreatedAt: s.CreatedAt.UTC().Format(time.RFC3339),
		Attached:  s.Attached(),
	}
}

func (s *Server) sessionList(u *auth.User) map[string]any {
	list := []sessionJSON{}
	for _, sess := range s.mgr.List(u.Username) {
		list = append(list, meta(sess))
	}
	return map[string]any{"sessions": list, "max": s.mgr.MaxSessions()}
}

// listSessions is the authority on what exists: the UI reconciles its tabs against it after
// every socket close, because a WebSocket close code alone cannot tell "the shell exited"
// from "the connection dropped".
func (s *Server) listSessions(w http.ResponseWriter, _ *http.Request, u *auth.User) {
	writeJSON(w, http.StatusOK, s.sessionList(u))
}

// createSession opens a new tab.
func (s *Server) createSession(w http.ResponseWriter, r *http.Request, u *auth.User) {
	sh, ok := s.entitled(w, u)
	if !ok {
		return
	}
	var body struct {
		Title string `json:"title"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) // an absent body is fine

	sess, err := s.mgr.Create(u.Username, sh, "", body.Title, false)
	if err != nil {
		writeSessionErr(w, u.Username, "create session", err)
		return
	}
	writeJSON(w, http.StatusCreated, meta(sess))
}

// ensureSession is the UI's bootstrap: it returns the user's tabs, creating the first shell
// only if they have none. Doing that here rather than in the browser makes it idempotent —
// a double-mount, a retry or a second dashboard window cannot mint duplicate shells.
func (s *Server) ensureSession(w http.ResponseWriter, _ *http.Request, u *auth.User) {
	sh, ok := s.entitled(w, u)
	if !ok {
		return
	}
	if _, err := s.mgr.Ensure(u.Username, sh); err != nil {
		writeSessionErr(w, u.Username, "ensure session", err)
		return
	}
	writeJSON(w, http.StatusOK, s.sessionList(u))
}

// renameSession retitles a tab.
func (s *Server) renameSession(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var body struct {
		Title string `json:"title"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil {
		writeErr(w, http.StatusBadRequest, "Invalid body")
		return
	}
	sess, err := s.mgr.Rename(u.Username, r.PathValue("id"), body.Title)
	if err != nil {
		if errors.Is(err, shell.ErrGone) {
			writeErr(w, http.StatusNotFound, "No such session")
			return
		}
		writeErr(w, http.StatusBadRequest, "Invalid title")
		return
	}
	writeJSON(w, http.StatusOK, meta(sess))
}

// deleteSession closes a tab and ends its shell. Idempotent: closing an already-gone session
// is a success, so the UI never has to special-case the race against a shell that just exited.
func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request, u *auth.User) {
	s.mgr.Kill(u.Username, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// pty upgrades to a WebSocket and bridges it to a session. It is the ONE place a browser
// terminal is connected to anything, and it resolves all three kinds from the id alone:
//
//	?session=<hosted id>  a session another service is running (hosted.go). The caller watches
//	                      it, and writes into it only if they hold the provider's speak right.
//	                      No login shell of their own is involved, so none is required.
//	?session=<own id>     one of the caller's own live shells — replayed from its scrollback,
//	                      so switching services and coming back restores the screen.
//	(no session)          the original behaviour for terminal PROVIDERS such as DevLab: a fresh
//	                      shell, optionally in a workspace directory, that dies with its
//	                      connection.
//
// The order below is the security-relevant part. A hosted session is resolved FIRST and on its
// own rights; only the two shell paths ask whether the caller is shell-entitled, because only
// they open a shell. Watching a service's session is not shell access and must not require it.
func (s *Server) pty(w http.ResponseWriter, r *http.Request) {
	// Authenticate BEFORE upgrading. Target user = authenticated user, always.
	u, err := s.v.User(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := r.URL.Query().Get("session")
	if h := s.hosted.Live(id); h != nil {
		s.serveHostedViewer(w, r, u, h)
		return
	}

	// Entitlement is re-read on every attach, not just at creation: privleg can revoke shell
	// access while a session is sitting there detached.
	sh, ok := s.entitled(w, u)
	if !ok {
		return
	}

	var (
		sess      *shell.Session
		ephemeral bool
	)
	if id != "" {
		if sess = s.mgr.Get(u.Username, id); sess == nil {
			// Unknown, foreign, already ended, a provider's shell, or a hosted session that has
			// finished: one uniform answer. A UI reacts by re-reading what exists — its tab list
			// for a shell, the session's record for a hosted one, which stays readable after the
			// live stream is gone.
			writeErr(w, http.StatusNotFound, "No such session")
			return
		}
	} else {
		// Optional start directory (e.g. a DevLab project workspace). Honoured only when it is
		// under an allowlisted root (REMSHEL_ALLOWED_CWD_ROOTS); otherwise we fall back to $HOME
		// rather than reveal which paths are permitted. The wrapper re-checks ownership as the user.
		cwd := r.URL.Query().Get("cwd")
		if cwd != "" && !shell.CwdAllowed(cwd) {
			cwd = ""
		}
		ephemeral = true
		if sess, err = s.mgr.Create(u.Username, sh, cwd, "", true); err != nil {
			writeSessionErr(w, u.Username, "start shell", err)
			return
		}
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		if ephemeral {
			s.mgr.Discard(sess, "upgrade failed") // nobody will ever attach to it
		}
		return // upgrader already responded (e.g. cross-origin rejected)
	}
	s.mgr.Serve(sess, conn, r.RemoteAddr)
}

// writeSessionErr maps a manager error to the status the UI expects. The default case is the
// "the service itself is broken" case — a missing sudo wrapper, a sudoers rule that no longer
// parses, an audit directory that cannot be written — so it must never be silent: that log line
// is the operator's only clue. ErrTooMany and ErrClosed are deliberately NOT logged; they are a
// normal user limit and an expected shutdown, and a client could otherwise spam the journal.
func writeSessionErr(w http.ResponseWriter, username, op string, err error) {
	switch {
	case errors.Is(err, shell.ErrTooMany):
		writeErr(w, http.StatusConflict, "Too many open sessions")
	case errors.Is(err, shell.ErrClosed):
		writeErr(w, http.StatusServiceUnavailable, "The shell service is restarting")
	default:
		log.Printf("remshel: %s for %s failed: %v", op, username, err)
		writeErr(w, http.StatusInternalServerError, "Could not start the shell")
	}
}

// sameOrigin is the CheckOrigin guard: the WebSocket Origin host must equal the request
// host (defence against cross-site WebSocket hijacking). Browsers always send Origin.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}
