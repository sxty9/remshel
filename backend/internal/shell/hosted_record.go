package shell

// The durable side of a hosted session: the small index that says a session existed, and the
// portioned reader that hands its transcript back a window at a time.
//
// Why an index at all. A hosted session lives in memory like every other session, so the daemon
// restarting ends it. But watching must not end when the session does — what was visible stays
// visible. The transcript already holds every byte; what it does not hold is a way to FIND it
// from an id, because it is named after the instant it was opened. The index closes exactly
// that gap and nothing more: one small file per session, holding what the transcript cannot
// answer about itself.
//
// It is a passive pool. It stores what it is given — who opened the session, which rights gate
// it, where its transcript is, when it opened and closed, and who wrote into it. It draws no
// conclusion from any of that; every judgement is made by the reader.
//
// Every access is atomic. A read takes the whole file in one open; a write is staged in the
// same directory and renamed over the old one, which the kernel performs indivisibly — so a
// reader sees the previous complete file or the next complete file, and never a half-written
// one. Read-modify-write (a new intervention, the closing stamp) is serialised on one mutex,
// so two of them cannot both start from the same old copy and lose one of the two changes.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// HostedMeta is the durable record of one hosted session.
type HostedMeta struct {
	ID         string     `json:"id"`
	Provider   string     `json:"provider"`
	Title      string     `json:"title"`
	WatchRight string     `json:"watchRight"`
	SpeakRight string     `json:"speakRight"`
	Transcript string     `json:"transcript"`
	OpenedAt   time.Time  `json:"openedAt"`
	ClosedAt   *time.Time `json:"closedAt,omitempty"`

	// Interventions names every person who wrote into this session. Its presence is the answer
	// to "did a human take part in this run" — an empty list means the session ran untouched.
	Interventions []Intervention `json:"interventions,omitempty"`
}

// Intervened reports whether anybody wrote into the session.
func (m HostedMeta) Intervened() bool { return len(m.Interventions) > 0 }

// Intervention is one person's participation, folded into a single entry: when they first
// wrote, when they last wrote, and how many lines. Recording each line separately would grow
// the record without adding an answer to the question it exists to settle — who took part.
type Intervention struct {
	User  string    `json:"user"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
	Lines int       `json:"lines"`
}

// ErrNoRecord means no hosted session was ever recorded under that id.
var ErrNoRecord = errors.New("no such session record")

func (reg *HostedRegistry) indexDir() string { return filepath.Join(reg.stateDir, "hosted", "index") }

// indexPath is the only place an id becomes a filesystem path. The id is checked against its
// own alphabet first, so a caller-supplied string can never walk out of the directory.
func (reg *HostedRegistry) indexPath(id string) (string, error) {
	if !hostedIDRe.MatchString(id) {
		return "", ErrNoRecord
	}
	return filepath.Join(reg.indexDir(), id+".json"), nil
}

// Meta reads the record of a hosted session — open, just closed, or closed weeks ago.
func (reg *HostedRegistry) Meta(id string) (HostedMeta, error) {
	path, err := reg.indexPath(id)
	if err != nil {
		return HostedMeta{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HostedMeta{}, ErrNoRecord
		}
		return HostedMeta{}, err
	}
	var m HostedMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return HostedMeta{}, fmt.Errorf("session record %s: %w", id, err)
	}
	return m, nil
}

// writeMeta stores the record atomically: stage a temp file in the same directory, then rename
// it over the destination. The rename is the only step a reader can observe.
func (reg *HostedRegistry) writeMeta(m HostedMeta) error {
	path, err := reg.indexPath(m.ID)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+m.ID+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // a no-op once the rename below succeeded
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	// fsync before the rename: without it a power cut can leave the rename visible and the
	// contents not, which is the one way this file could ever be read half-written.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// amend is the one read-modify-write path over a session record. Serialised, so two changes
// arriving at once cannot both start from the same copy and lose one of them.
func (reg *HostedRegistry) amend(id string, change func(*HostedMeta)) error {
	reg.idxMu.Lock()
	defer reg.idxMu.Unlock()
	m, err := reg.Meta(id)
	if err != nil {
		return err
	}
	change(&m)
	return reg.writeMeta(m)
}

// stampClosed marks the session as ended.
func (reg *HostedRegistry) stampClosed(id string, at time.Time) error {
	return reg.amend(id, func(m *HostedMeta) {
		if m.ClosedAt == nil {
			t := at
			m.ClosedAt = &t
		}
	})
}

// recordIntervention notes that a person wrote into the session. The words themselves are in
// the transcript, in the same pool as everything else the session produced; this only answers
// "who took part", which is what a reader of the run needs without replaying it.
//
// Best-effort by design: a record that cannot be updated must not stop a message that has
// already been handed over. The transcript, written first, is the authority either way.
func (reg *HostedRegistry) recordIntervention(h *Hosted, by string, at time.Time) {
	err := reg.amend(h.ID, func(m *HostedMeta) {
		for i := range m.Interventions {
			if m.Interventions[i].User == by {
				m.Interventions[i].Last = at
				m.Interventions[i].Lines++
				return
			}
		}
		m.Interventions = append(m.Interventions, Intervention{User: by, First: at, Last: at, Lines: 1})
	})
	if err != nil {
		logHostedRecordError(h.ID, err)
	}
}

// ─── the portioned reader ──────────────────────────────────────────────────────────────────

// TranscriptChunk is one recorded piece of session I/O, as it lies in the transcript.
type TranscriptChunk struct {
	T   int64  `json:"t"`
	Dir string `json:"dir"`
	By  string `json:"by,omitempty"`
	B   string `json:"b"`
}

// TranscriptPortion is ONE WINDOW of a session's record — never the whole thing. A session that
// ran for an hour holds more than any screen wants; the reader opens on the newest end and asks
// for what came before only when somebody scrolls back to it.
type TranscriptPortion struct {
	Chunks []TranscriptChunk `json:"chunks"`
	// From is where this window begins in the record. Pass it back as `before` to get the
	// window immediately preceding this one.
	From int64 `json:"from"`
	// More says earlier material exists before From.
	More bool `json:"more"`
}

const (
	portionBlock   = 64 << 10 // how much of the file we read per step, working backwards
	portionMaxByte = 1 << 20  // hard ceiling on one window, whatever the record count says
	portionDefault = 100
	portionMax     = 200
)

// ReadTranscript returns the window of the record that ENDS at `before` (pass 0 for "the newest
// end"), holding at most `limit` records.
//
// It works backwards from the end in blocks rather than reading the file: a transcript may be
// tens of megabytes, and the window somebody is looking at is a few kilobytes of it.
func ReadTranscript(path string, before int64, limit int) (TranscriptPortion, error) {
	if limit <= 0 {
		limit = portionDefault
	}
	if limit > portionMax {
		limit = portionMax
	}
	f, err := os.Open(path)
	if err != nil {
		return TranscriptPortion{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return TranscriptPortion{}, err
	}
	end := st.Size()
	if before > 0 && before < end {
		end = before
	}
	if end <= 0 {
		return TranscriptPortion{Chunks: []TranscriptChunk{}}, nil
	}

	// Read backwards until the region holds enough RECORDS THAT CARRY BYTES, or until one
	// window's worth of bytes — whichever comes first, so a record of very large chunks is
	// portioned too.
	//
	// Counting bytes-carrying records rather than lines is what keeps a window full. A
	// transcript also holds the header and a lifecycle line for every attach, detach and
	// rename, and none of those has anything to paint; a window measured in lines would hand
	// back a half-empty screen — or an empty one, for a stretch where several people joined at
	// once — and leave the reader to page again for material that was there all along.
	pos := end
	var region []byte
	for pos > 0 {
		n := int64(portionBlock)
		if n > pos {
			n = pos
		}
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, pos-n); err != nil {
			return TranscriptPortion{}, err
		}
		pos -= n
		region = append(buf, region...)
		if bytes.Count(region, bytesField) > limit || len(region) >= portionMaxByte {
			break
		}
	}

	lines, offsets := splitRecords(region, pos)
	if pos > 0 && len(lines) > 0 {
		// The first line in the region may have started before it. Drop it; the caller reaches
		// it by paging further back.
		lines, offsets = lines[1:], offsets[1:]
	}

	// A line that does not parse, or that carries no bytes, is not part of this view. A damaged
	// line never fails the whole read: a record you can mostly read beats one you cannot open.
	chunks := make([]TranscriptChunk, 0, limit)
	starts := make([]int64, 0, limit)
	for i, line := range lines {
		var c TranscriptChunk
		if json.Unmarshal(line, &c) != nil || c.B == "" {
			continue
		}
		chunks, starts = append(chunks, c), append(starts, offsets[i])
	}
	if len(chunks) > limit {
		cut := len(chunks) - limit
		chunks, starts = chunks[cut:], starts[cut:]
	}

	// from is where this window begins, and the caller walks backwards by handing it back. It
	// must always move: a window that found nothing to show still reports the point it reached,
	// otherwise a reader paging through a quiet stretch would ask the same question forever.
	from := pos
	switch {
	case len(starts) > 0:
		from = starts[0]
	case len(offsets) > 0:
		from = offsets[0]
	}
	return TranscriptPortion{Chunks: chunks, From: from, More: from > 0}, nil
}

// bytesField marks a record that carries session bytes. Neither a title nor any base64 payload
// can contain it — a quote inside a JSON string arrives escaped, and the base64 alphabet has
// neither quotes nor colons — so counting it is an exact count of paintable records.
var bytesField = []byte(`"b":"`)

// splitRecords cuts region into whole lines and reports each one's absolute offset in the file.
// base is the file offset region starts at. Trailing bytes with no newline are not a record.
func splitRecords(region []byte, base int64) (lines [][]byte, offsets []int64) {
	start := 0
	for i, b := range region {
		if b != '\n' {
			continue
		}
		lines = append(lines, region[start:i])
		offsets = append(offsets, base+int64(start))
		start = i + 1
	}
	return lines, offsets
}

// logHostedRecordError reports a record that could not be updated. It is a log line and not a
// failure on purpose: the transcript is the authority, and losing the summary must never cost
// the session the message it was already given.
func logHostedRecordError(id string, err error) {
	log.Printf("remshel: hosted session %s: updating its record failed: %v", id, err)
}
