package transcript

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var recordIDPattern = regexp.MustCompile(`'([0-9a-f]{32}/[^']*)'`)

// fakeMessagesDB stores successful tma1_messages INSERTs and answers the
// persisted-keys SELECT from their source_record_id values. failInserts
// rejects the next inserts with 503; hold blocks inserts until closed.
type fakeMessagesDB struct {
	mu          sync.Mutex
	inserts     []string
	attempts    int
	failInserts int
	hold        chan struct{}
}

func (db *fakeMessagesDB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(500)
		return
	}
	sql := r.Form.Get("sql")
	if strings.HasPrefix(sql, "SELECT") {
		db.mu.Lock()
		rows := [][]string{}
		if strings.Contains(sql, "OFFSET 0") {
			for _, ins := range db.inserts {
				for _, m := range recordIDPattern.FindAllStringSubmatch(ins, -1) {
					rows = append(rows, []string{m[1]})
				}
			}
		}
		db.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"output": []any{map[string]any{"records": map[string]any{"rows": rows}}}})
		return
	}
	if strings.Contains(sql, "INSERT INTO tma1_messages") {
		db.mu.Lock()
		db.attempts++
		hold, fail := db.hold, db.failInserts > 0
		if fail {
			db.failInserts--
		}
		db.mu.Unlock()
		if fail {
			w.WriteHeader(503)
			return
		}
		if hold != nil {
			<-hold
		}
		db.mu.Lock()
		db.inserts = append(db.inserts, sql)
		db.mu.Unlock()
	}
	_, _ = w.Write([]byte(`{"output":[]}`))
}

func (db *fakeMessagesDB) messageInserts() []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]string(nil), db.inserts...)
}

func (db *fakeMessagesDB) insertAttempts() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.attempts
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (db *fakeMessagesDB) waitInserts(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "inserts", func() bool { return len(db.messageInserts()) >= n })
}

func (db *fakeMessagesDB) assertInserts(t *testing.T, n int) {
	t.Helper()
	time.Sleep(3 * pollInterval)
	if got := db.messageInserts(); len(got) != n {
		t.Fatalf("want %d inserts, got %d: %q", n, len(got), got)
	}
}

const (
	lineUser      = `{"type":"user","uuid":"u1","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"hello"}}`
	lineAssistant = `{"type":"assistant","uuid":"a1","timestamp":"2026-12-01T10:00:01Z","message":{"id":"msg1","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5}}}`
	// Later streaming entry of the same response with grown counters.
	lineAssistantTool = `{"type":"assistant","uuid":"a2","timestamp":"2026-12-01T10:00:02Z","message":{"id":"msg1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],"usage":{"input_tokens":10,"output_tokens":8}}}`
)

func newTestWatcher(t *testing.T, db *fakeMessagesDB) *Watcher {
	t.Helper()
	srv := httptest.NewServer(db)
	t.Cleanup(srv.Close)
	w := NewWatcher(0, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	w.sqlURL = srv.URL
	t.Cleanup(w.StopAll)
	return w
}

// restarted is a fresh process sharing the same database.
func restarted(t *testing.T, w *Watcher) *Watcher {
	w.StopAll()
	r := NewWatcher(0, w.logger, nil)
	r.sqlURL = w.sqlURL
	t.Cleanup(r.StopAll)
	return r
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendTranscript(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestLineRowsShareOneInsert(t *testing.T) {
	db := &fakeMessagesDB{}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, `{"type":"assistant","uuid":"a1","timestamp":"2026-12-01T10:00:01Z","message":{"id":"msg1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}},{"type":"tool_use","id":"t2","name":"Read","input":{}}],"usage":{"input_tokens":10,"output_tokens":5}}}`))
	db.assertInserts(t, 1)
	ins := db.messageInserts()[0]
	if !strings.Contains(ins, "/tooluse:t1'") || !strings.Contains(ins, "/tooluse:t2'") || !strings.Contains(ins, ", 10, 5, 0, 0, NULL, NULL)") {
		t.Fatalf("both tool calls and the usage belong to one INSERT: %s", ins)
	}
}

// Claude Code fires Stop after every turn and the next turn's hook calls
// Watch right away, possibly before the cancelled tail has exited.
func TestFailedLineRetriedByImmediateRewatch(t *testing.T) {
	db := &fakeMessagesDB{failInserts: 1}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineUser)
	w.Watch("s", path)
	waitFor(t, "failed insert", func() bool { return db.insertAttempts() == 1 })

	w.Stop("s")
	w.Watch("s", path)
	db.waitInserts(t, 1)
	appendTranscript(t, path, lineAssistant)
	db.assertInserts(t, 2)
	if !strings.Contains(db.messageInserts()[0], "'hello'") {
		t.Fatalf("failed line not retried: %q", db.messageInserts())
	}
}

// Usage without a uuid or a message.id has no identity of its own; the
// line identity keeps it from being stored again.
func TestReplayedUsageWithoutIdentifiersCountsOnce(t *testing.T) {
	db := &fakeMessagesDB{}
	w := newTestWatcher(t, db)
	path := writeTranscript(t,
		`{"type":"assistant","timestamp":"2026-12-01T10:00:01Z","message":{"id":"msg1","role":"assistant","content":[{"type":"text","text":"no uuid"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-12-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"no message id"}],"usage":{"input_tokens":10,"output_tokens":5}}}`)
	w.Watch("s", path)
	db.waitInserts(t, 2)

	w.Stop("s")
	w.Watch("s", path)
	db.assertInserts(t, 2)

	restarted(t, w).Watch("s", path)
	db.assertInserts(t, 2)
}

func TestResumeAfterEndWaitsForPendingInsert(t *testing.T) {
	hold := make(chan struct{})
	db := &fakeMessagesDB{hold: hold}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineUser)
	w.Watch("s", path)
	waitFor(t, "pending insert", func() bool { return db.insertAttempts() == 1 })

	w.End("s")
	w.Watch("s", path)
	time.Sleep(3 * pollInterval)
	close(hold)
	db.assertInserts(t, 1)
}

func TestRestartStoresOnlyNewUsage(t *testing.T) {
	db := &fakeMessagesDB{}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineUser, lineAssistant)
	w.Watch("s", path)
	db.waitInserts(t, 2)

	appendTranscript(t, path, lineAssistantTool)
	restarted(t, w).Watch("s", path)
	db.assertInserts(t, 3)
	// Only the 3 output tokens added since the stored entry are new.
	if got := db.messageInserts()[2]; !strings.Contains(got, "/tooluse:t1'") || !strings.Contains(got, ", 0, 3, 0, 0, NULL, NULL)") {
		t.Fatalf("unexpected insert after restart: %s", got)
	}
}
