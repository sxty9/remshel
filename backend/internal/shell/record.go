package shell

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Recorder writes a full, replayable transcript of a session (input AND output) to a
// JSONL file under <stateDir>/sessions/<user>/. Files are owned by the remshel service
// account and mode 0600 — the session user cannot read or tamper with their own
// recording. The full audit is mandatory: a session that cannot be recorded is refused.
//
// The transcript is an append-only, passive audit pool: the recorder only serialises and
// appends bytes, it never interprets the shell I/O it stores. Two data-integrity
// invariants make every access atomic and the store consistently well-formed:
//
//   - Atomic append: the file is opened O_APPEND and each record is written in a single
//     write, so every JSONL line lands whole at end-of-file — no torn or interleaved line
//     is ever observable. The event timestamp is captured under the same lock as the
//     append, so timestamp order equals file order (monotonic, replay-correct).
//   - Sealed once: Close writes the terminal "end" record and closes the file as one
//     atomic, idempotent step, after which every further write is a no-op. Nothing can be
//     appended after "end", so the transcript always ends in a well-formed state.
//
// Format: a header object, then one event object per line:
//
//	{"type":"header","version":1,"user":"alice","shell":"/bin/bash","rows":24,"cols":80,"startedAt":"..."}
//	{"t":12,"dir":"o","b":"<base64>"}   // bytes from the shell (output)
//	{"t":15,"dir":"i","b":"<base64>"}   // bytes to the shell (input/keystrokes)
//	{"type":"end","t":98213}
//
// NOTE: input capture includes everything typed, which may contain secrets entered at
// prompts (e.g. a sudo password). Recordings are access-restricted accordingly.
type Recorder struct {
	mu    sync.Mutex
	f     *os.File
	name  string
	start time.Time
}

// NewRecorder opens a fresh transcript file for the session.
func NewRecorder(stateDir, username, shell string, rows, cols uint16) (*Recorder, error) {
	udir := filepath.Join(stateDir, "sessions", username)
	if err := os.MkdirAll(udir, 0o700); err != nil {
		return nil, err
	}
	start := time.Now()
	// Nanosecond timestamp keeps filenames unique even for back-to-back sessions.
	fname := start.UTC().Format("20060102T150405.000000000Z") + ".jsonl"
	full := filepath.Join(udir, fname)
	// O_APPEND makes every record land atomically at end-of-file (kernel-enforced);
	// O_EXCL guarantees a fresh file so the append log never inherits stale bytes.
	f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	r := &Recorder{f: f, name: full, start: start}
	r.write(map[string]any{
		"type":      "header",
		"version":   1,
		"user":      username,
		"shell":     shell,
		"rows":      rows,
		"cols":      cols,
		"startedAt": start.UTC().Format(time.RFC3339Nano),
	})
	return r, nil
}

// Event records a chunk of session I/O. dir is "i" (to the shell) or "o" (from it).
func (r *Recorder) Event(dir string, b []byte) {
	if r == nil || len(b) == 0 {
		return
	}
	enc := base64.StdEncoding.EncodeToString(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Stamp and append under one lock, so file order equals timestamp order.
	r.writeLocked(map[string]any{
		"t":   time.Since(r.start).Milliseconds(),
		"dir": dir,
		"b":   enc,
	})
}

// Close seals the transcript: it writes the terminal "end" record and closes the file as
// one atomic, idempotent step. Safe on a nil receiver and safe to call more than once.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return // already sealed
	}
	r.writeLocked(map[string]any{"type": "end", "t": time.Since(r.start).Milliseconds()})
	_ = r.f.Close()
	r.f = nil // any later write is now a no-op: nothing lands after "end".
}

// Path returns the transcript file path (for logging). Immutable for the recorder's life.
func (r *Recorder) Path() string {
	if r == nil {
		return ""
	}
	return r.name
}

// write appends one record, taking the lock.
func (r *Recorder) write(v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeLocked(v)
}

// writeLocked appends one JSONL record. The caller must hold r.mu. Once the transcript is
// sealed (r.f == nil) it is a no-op, so no record is ever written after the "end" marker.
func (r *Recorder) writeLocked(v any) {
	if r.f == nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(r.f, "%s\n", b)
}
