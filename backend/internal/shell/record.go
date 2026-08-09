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
// The transcript is an append-only, passive audit pool: the recorder only serialises and
// appends bytes, it never interprets the shell I/O it stores. Two data-integrity
// invariants make every access atomic and the store consistently well-formed:
//
//   - Atomic append: each session gets its OWN file, opened O_APPEND, and each record is
//     written in a single write, so every JSONL line lands whole at end-of-file — no torn
//     or interleaved line is ever observable. The event timestamp is captured under the
//     same lock as the append, so timestamp order equals file order (monotonic,
//     replay-correct).
//   - Sealed once: Close writes the terminal "end" record and closes the file as one
//     atomic, idempotent step, after which every further write is a no-op. Nothing can be
//     appended after "end", so the transcript always ends in a well-formed state.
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

// NewRecorder opens a fresh transcript file for a login-shell session.
func NewRecorder(stateDir, username, shell string, rows, cols uint16) (*Recorder, error) {
	return openRecorder(filepath.Join(stateDir, "sessions", username), func(start time.Time) map[string]any {
		return map[string]any{
			"type":      "header",
			"version":   1,
			"user":      username,
			"shell":     shell,
			"rows":      rows,
			"cols":      cols,
			"startedAt": start.UTC().Format(time.RFC3339Nano),
		}
	})
}

// NewHostedRecorder opens a fresh transcript for a HOSTED session — one whose bytes come from
// a provider service rather than from a PTY remshel started (see hosted.go). It is the same
// pool with the same invariants; only the header differs, because there is no login shell to
// name and the session belongs to a service rather than to the user at the keyboard.
func NewHostedRecorder(stateDir, provider, id, title string) (*Recorder, error) {
	return openRecorder(filepath.Join(stateDir, "hosted", provider), func(start time.Time) map[string]any {
		return map[string]any{
			"type":      "header",
			"version":   1,
			"hosted":    true,
			"id":        id,
			"provider":  provider,
			"title":     title,
			"startedAt": start.UTC().Format(time.RFC3339Nano),
		}
	})
}

// openRecorder is the one way a transcript comes into being: create the directory, mint a file
// nothing else can be writing, stamp the header, and refuse the whole recorder if that already
// failed. Both kinds of session share it so both inherit the same audit invariants.
func openRecorder(dir string, header func(time.Time) map[string]any) (*Recorder, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	start := time.Now()
	// Each session gets its OWN transcript — a single-writer, unshared pool, which is what
	// makes every append atomic (one writer, one file). The nanosecond timestamp names it; on
	// a coarse system clock two back-to-back sessions for the same user can still hash to the
	// same instant, so we disambiguate on collision rather than refuse an otherwise-valid
	// session (the audit itself has not failed).
	base := start.UTC().Format("20060102T150405.000000000Z")
	f, _, err := openUniqueTranscript(dir, base)
	if err != nil {
		return nil, err
	}
	r := &Recorder{f: f, start: start, max: envBytes("REMSHEL_MAX_RECORD_BYTES", 64<<20)}
	r.write(header(start))
	if err := r.Err(); err != nil {
		// Never hand back a half-open recorder: the caller refuses the session and drops it, so
		// this is the only place that can still close the file.
		r.Close()
		return nil, err
	}
	return r, nil
}

// openUniqueTranscript opens a fresh, exclusively-created transcript "<base>.jsonl" in dir,
// returning the open file and its full path. O_EXCL guarantees a brand-new file so the append
// log never inherits stale bytes; O_APPEND makes every later record land atomically at
// end-of-file. If that name already exists (a rare same-nanosecond collision on a coarse
// clock), it retries with "<base>-1.jsonl", "<base>-2.jsonl", … so every session still gets
// its own private pool and no session ever clobbers or shares another's transcript.
func openUniqueTranscript(dir, base string) (*os.File, string, error) {
	const maxAttempts = 1000
	for i := 0; i < maxAttempts; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		full := filepath.Join(dir, name+".jsonl")
		f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_EXCL|os.O_APPEND, 0o600)
		if err == nil {
			return f, full, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("no unique transcript name available in %s for %q", dir, base)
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

// Spoken records input that a NAMED person put into the session. A login shell needs no such
// line — its only writer is the one user the session belongs to, so "dir":"i" already says who.
// A hosted session is watched by several people and written into by those among them who hold
// the speak right, so the transcript would otherwise record words with no author. This is the
// audit trail behind "a run somebody wrote into says who": the words themselves live in the same
// pool as the rest of the session, not in a separate note about it.
func (r *Recorder) Spoken(by string, b []byte) {
	if r == nil || len(b) == 0 {
		return
	}
	enc := base64.StdEncoding.EncodeToString(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeLocked(map[string]any{
		"t":   time.Since(r.start).Milliseconds(),
		"dir": "i",
		"by":  by,
		"b":   enc,
	})
}

// Meta records a lifecycle line (attach, detach, resize, kill, exit, …). Like Event it
// stamps and appends under one lock, so the lifecycle line lands in timestamp order too.
func (r *Recorder) Meta(typ string, fields map[string]any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := map[string]any{"type": typ, "t": time.Since(r.start).Milliseconds()}
	for k, v := range fields {
		ev[k] = v
	}
	r.writeLocked(ev)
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

// Close seals the transcript: it writes the terminal "end" record and closes the file as
// one atomic, idempotent step, after which every further write is a no-op. Safe on a nil
// receiver and safe to call more than once. The file handle is kept (never nil'd) so Path
// still resolves after close.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.writeLocked(map[string]any{"type": "end", "t": time.Since(r.start).Milliseconds()})
	r.closed = true // any later write is now a no-op: nothing lands after "end".
	_ = r.f.Close()
}

// Path returns the transcript file path (for logging). Immutable for the recorder's life
// and valid even after Close (os.File keeps its name once the fd is closed).
func (r *Recorder) Path() string {
	if r == nil {
		return ""
	}
	return r.f.Name()
}

// write appends one record, taking the lock. Used for records the caller builds without a
// timestamp of their own (the header); Event/Meta stamp under the lock and call writeLocked.
func (r *Recorder) write(v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeLocked(v)
}

// writeLocked appends one JSONL line. The caller MUST hold r.mu. It is fail-closed: the
// FIRST error (a full disk, an I/O error, the size cap) is remembered and surfaced via Err,
// so the session can be ended rather than continue unrecorded. Once failed or sealed,
// further lines are dropped, so nothing is ever written after the "end" marker.
//
// One record == one Write of the whole JSON line (newline included). With O_APPEND and a
// single writer per file, that append is atomic: every line lands whole at end-of-file, no
// torn or interleaved record is ever observable.
func (r *Recorder) writeLocked(v any) {
	if r.closed || r.err != nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	line := append(b, '\n')
	if r.max > 0 && r.written+int64(len(line)) > r.max {
		r.err = ErrRecordFull
		_, _ = r.f.Write([]byte(`{"type":"truncated"}` + "\n"))
		return
	}
	n, err := r.f.Write(line)
	r.written += int64(n)
	if err != nil {
		r.err = err
	}
}
