package shell

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
)

// readRecords parses a transcript into its JSONL records, failing the test if any line is
// not a single well-formed JSON object — which would mean a torn (non-atomic) write.
func readRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer f.Close()
	var recs []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			t.Fatalf("empty line in transcript")
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("torn/non-atomic record %q: %v", line, err)
		}
		recs = append(recs, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
	return recs
}

func newTestRecorder(t *testing.T) *Recorder {
	t.Helper()
	r, err := NewRecorder(t.TempDir(), "tester", "/bin/bash", 24, 80)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	return r
}

// The pool must open with a header and seal with an end marker, events in between.
func TestRecorderHeaderAndEnd(t *testing.T) {
	r := newTestRecorder(t)
	r.Event("o", []byte("hello"))
	r.Event("i", []byte("ls\n"))
	r.Close()

	recs := readRecords(t, r.Path())
	if len(recs) != 4 {
		t.Fatalf("want 4 records (header, 2 events, end), got %d: %v", len(recs), recs)
	}
	if recs[0]["type"] != "header" {
		t.Errorf("first record is not the header: %v", recs[0])
	}
	if recs[len(recs)-1]["type"] != "end" {
		t.Errorf("last record is not the end marker: %v", recs[len(recs)-1])
	}
}

// Sealing is atomic and idempotent: nothing lands after "end", and a second Close (or a
// late Event from a still-running bridge goroutine) is a no-op.
func TestRecorderSealedOnce(t *testing.T) {
	r := newTestRecorder(t)
	r.Event("o", []byte("before close"))
	r.Close()
	r.Event("o", []byte("after close")) // must be dropped
	r.Close()                           // must not add a second end marker

	recs := readRecords(t, r.Path())
	if len(recs) != 3 {
		t.Fatalf("want 3 records (header, 1 event, end), got %d: %v", len(recs), recs)
	}
	ends := 0
	for i, m := range recs {
		if m["type"] == "end" {
			ends++
			if i != len(recs)-1 {
				t.Errorf("end marker at position %d is not last of %d", i, len(recs))
			}
		}
	}
	if ends != 1 {
		t.Fatalf("want exactly one end marker, got %d in %v", ends, recs)
	}
}

// Concurrent writers must produce only whole records with non-decreasing timestamps:
// "stamp + append" is one atomic step, so file order equals timestamp order.
func TestRecorderConcurrentAtomicAppends(t *testing.T) {
	r := newTestRecorder(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Event("o", []byte("chunk-of-output-bytes"))
			r.Event("i", []byte("keystroke"))
		}()
	}
	wg.Wait()
	r.Close()

	recs := readRecords(t, r.Path()) // fails on any torn line
	prev := float64(-1)
	for _, m := range recs {
		tv, ok := m["t"].(float64) // header has no "t"; events and end do
		if !ok {
			continue
		}
		if tv < prev {
			t.Errorf("non-monotonic timestamp %v after %v", tv, prev)
		}
		prev = tv
	}
	if recs[len(recs)-1]["type"] != "end" {
		t.Errorf("transcript does not end with the end marker: %v", recs[len(recs)-1])
	}
}
