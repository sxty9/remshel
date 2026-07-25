package shell

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Recorder writes a full, replayable transcript of a session (input AND output) to a
// JSONL file under <stateDir>/sessions/<user>/. Files are owned by the remshel service
// account and mode 0600 — the session user cannot read or tamper with their own
// recording. The full audit is mandatory: a session that cannot be recorded is refused,
// and a session whose recording FAILS mid-flight is killed (see Err).
//
// Format: a header object, then one event object per line:
//
//	{"type":"header","version":1,"user":"alice","shell":"/bin/bash","rows":24,"cols":80,"startedAt":"..."}
//	{"t":12,"dir":"o","b":"<base64>"}   // bytes from the shell (output)
//	{"t":15,"dir":"i","b":"<base64>"}   // bytes to the shell (input/keystrokes)
//	{"type":"attach","t":900,"from":"10.0.0.5:5122","takeover":false}
//	{"type":"end","t":98213}
//
// A session now outlives any single WebSocket, so lifecycle lines (attach/detach/resize/
// kill/exit) are recorded too — the transcript must still say who was at the keyboard when.
// The scrollback replayed to a re-attaching client is NOT re-recorded: those bytes are
// already in the transcript from when the shell first produced them.
//
// NOTE: input capture includes everything typed, which may contain secrets entered at
// prompts (e.g. a sudo password). Recordings are access-restricted accordingly.
type Recorder struct {
	mu      sync.Mutex
	f       *os.File
	start   time.Time
	written int64 // bytes of transcript written so far
	max     int64 // cap; 0 = unlimited
	closed  bool
	err     error // first write error (or ErrRecordFull) — makes the recorder fail-closed
}

// ErrRecordFull means the transcript hit REMSHEL_MAX_RECORD_BYTES. The session is ended:
// a shell that can no longer be recorded must not keep running.
var ErrRecordFull = errors.New("session transcript is full")

// NewRecorder opens a fresh transcript file for the session.
func NewRecorder(stateDir, username, shell string, rows, cols uint16) (*Recorder, error) {
	udir := filepath.Join(stateDir, "sessions", username)
	if err := os.MkdirAll(udir, 0o700); err != nil {
		return nil, err
	}
	start := time.Now()
	// Nanosecond timestamp keeps filenames unique even for back-to-back sessions.
	fname := start.UTC().Format("20060102T150405.000000000Z") + ".jsonl"
	f, err := os.OpenFile(filepath.Join(udir, fname), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	r := &Recorder{f: f, start: start, max: envBytes("REMSHEL_MAX_RECORD_BYTES", 64<<20)}
	r.write(map[string]any{
		"type":      "header",
		"version":   1,
		"user":      username,
		"shell":     shell,
		"rows":      rows,
		"cols":      cols,
		"startedAt": start.UTC().Format(time.RFC3339Nano),
	})
	if err := r.Err(); err != nil {
		// Never hand back a half-open recorder: the caller refuses the session and drops it, so
		// this is the only place that can still close the file.
		r.Close()
		return nil, err
	}
	return r, nil
}

// Event records a chunk of session I/O. dir is "i" (to the shell) or "o" (from it).
func (r *Recorder) Event(dir string, b []byte) {
	if r == nil || len(b) == 0 {
		return
	}
	r.write(map[string]any{
		"t":   time.Since(r.start).Milliseconds(),
		"dir": dir,
		"b":   base64.StdEncoding.EncodeToString(b),
	})
}

// Meta records a lifecycle line (attach, detach, resize, kill, exit, …).
func (r *Recorder) Meta(typ string, fields map[string]any) {
	if r == nil {
		return
	}
	ev := map[string]any{"type": typ, "t": time.Since(r.start).Milliseconds()}
	for k, v := range fields {
		ev[k] = v
	}
	r.write(ev)
}

// Err reports the first failure that made the transcript incomplete (write error or the
// size cap). Non-nil means the audit invariant is broken and the session must be killed.
func (r *Recorder) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Close writes the end marker and closes the file. Idempotent, and safe on a nil receiver.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.write(map[string]any{"type": "end", "t": time.Since(r.start).Milliseconds()})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	_ = r.f.Close()
}

// Path returns the transcript file path (for logging).
func (r *Recorder) Path() string {
	if r == nil {
		return ""
	}
	return r.f.Name()
}

// write appends one JSONL line. It is fail-closed: the FIRST error (a full disk, an I/O
// error, the size cap) is remembered and surfaced via Err, so the session can be ended
// rather than continue unrecorded. Once failed or closed, further lines are dropped.
func (r *Recorder) write(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.err != nil || r.f == nil {
		return
	}
	if r.max > 0 && r.written+int64(len(b))+1 > r.max {
		r.err = ErrRecordFull
		_, _ = fmt.Fprintf(r.f, "%s\n", `{"type":"truncated"}`)
		return
	}
	n, err := fmt.Fprintf(r.f, "%s\n", b)
	r.written += int64(n)
	if err != nil {
		r.err = err
	}
}
