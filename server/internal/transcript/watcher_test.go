package transcript

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMessagesDB records INSERTs and answers the persisted-keys SELECT
// with the source_record_id values of every tma1_messages insert so far.
type fakeMessagesDB struct {
	mu      sync.Mutex
	inserts []string
	ids     []string
}

func (db *fakeMessagesDB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(500)
		return
	}
	sql := r.Form.Get("sql")
	db.mu.Lock()
	defer db.mu.Unlock()
	if strings.HasPrefix(sql, "SELECT") {
		rows := [][]string{}
		if strings.Contains(sql, "OFFSET 0") {
			for _, id := range db.ids {
				rows = append(rows, []string{id})
			}
		}
		out := map[string]any{"output": []any{map[string]any{"records": map[string]any{"rows": rows}}}}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	if strings.Contains(sql, "INSERT INTO tma1_messages") {
		db.inserts = append(db.inserts, sql)
		// source_record_id is the 9th value; every test value is quote-free.
		values := sql[strings.Index(sql, "VALUES (")+len("VALUES ("):]
		db.ids = append(db.ids, strings.Trim(strings.Split(values, ", ")[8], "'"))
	}
	_, _ = w.Write([]byte(`{"output":[]}`))
}

func (db *fakeMessagesDB) messageInserts() []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]string(nil), db.inserts...)
}

func (db *fakeMessagesDB) waitInserts(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(db.messageInserts()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("want %d inserts, got %d", n, len(db.messageInserts()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (db *fakeMessagesDB) assertNoMoreInserts(t *testing.T, n int) {
	t.Helper()
	time.Sleep(3 * pollInterval)
	if got := db.messageInserts(); len(got) != n {
		t.Fatalf("want %d inserts, got %d: %q", n, len(got), got[n:])
	}
}

func waitStopped(t *testing.T, w *Watcher, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		w.mu.Lock()
		sw, ok := w.sessions[sessionID]
		stopped := !ok || sw.stopped
		w.mu.Unlock()
		if stopped {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not stop")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

const (
	lineUser      = `{"type":"user","uuid":"u1","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"hello"}}`
	lineAssistant = `{"type":"assistant","uuid":"a1","timestamp":"2026-12-01T10:00:01Z","message":{"id":"msg1","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5}}}`
	// Later streaming entry of the same response with grown counters.
	lineAssistantTool = `{"type":"assistant","uuid":"a2","timestamp":"2026-12-01T10:00:02Z","message":{"id":"msg1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],"usage":{"input_tokens":10,"output_tokens":8}}}`
)

func newTestWatcher(t *testing.T) (*Watcher, *fakeMessagesDB, string) {
	t.Helper()
	db := &fakeMessagesDB{}
	srv := httptest.NewServer(db)
	t.Cleanup(srv.Close)
	w := NewWatcher(0, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	w.sqlURL = srv.URL
	t.Cleanup(w.StopAll)
	return w, db, filepath.Join(t.TempDir(), "s.jsonl")
}

// Claude Code fires Stop after every turn; the next turn's hook restarts
// the tail from the top of the file.
func TestWatchAfterStopDoesNotReinsert(t *testing.T) {
	w, db, path := newTestWatcher(t)
	if err := os.WriteFile(path, []byte(lineUser+"\n"+lineAssistant+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.Watch("s", path)
	db.waitInserts(t, 2)

	w.Stop("s")
	waitStopped(t, w, "s")
	w.Watch("s", path)
	db.assertNoMoreInserts(t, 2)
}

func TestRestartedWatcherSkipsPersistedRows(t *testing.T) {
	w, db, path := newTestWatcher(t)
	if err := os.WriteFile(path, []byte(lineUser+"\n"+lineAssistant+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.Watch("s", path)
	db.waitInserts(t, 2)
	w.StopAll()

	// A new process: no in-memory state, the transcript has grown.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(lineAssistantTool + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	restarted := NewWatcher(0, w.logger, nil)
	restarted.sqlURL = w.sqlURL
	t.Cleanup(restarted.StopAll)
	restarted.Watch("s", path)

	db.waitInserts(t, 3)
	db.assertNoMoreInserts(t, 3)
	got := db.messageInserts()[2]
	// Only the 3 output tokens added since the persisted entry are new.
	if !strings.Contains(got, "'a2/tooluse:t1'") || !strings.Contains(got, "0, 3, 0, 0") {
		t.Fatalf("unexpected insert after restart: %s", got)
	}
}
