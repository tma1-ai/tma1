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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	recordIDPattern = regexp.MustCompile(`'([0-9a-f]{32}/[^']*)'`)
	usagePattern    = regexp.MustCompile(`, (\d+), (\d+), \d+, \d+, (?:NULL|\d+), (?:NULL|'[^']*')\)`)
)

// fakeMessagesDB stores successful tma1_messages INSERTs and answers
// SELECTs on source_record_id from them. failures holds the HTTP statuses
// for the next INSERTs; dropResponse stores the next INSERT and then cuts
// the connection; hold blocks INSERTs until closed.
type fakeMessagesDB struct {
	mu             sync.Mutex
	inserts        []string
	attempts       int
	failures       []int
	selectFailures int
	dropResponse   bool
	hold           chan struct{}
}

func (db *fakeMessagesDB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(500)
		return
	}
	sql := r.Form.Get("sql")
	if strings.HasPrefix(sql, "SELECT") {
		db.mu.Lock()
		if db.selectFailures > 0 {
			db.selectFailures--
			db.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rows := [][]string{}
		for _, ins := range db.inserts {
			for _, m := range recordIDPattern.FindAllStringSubmatch(ins, -1) {
				if !strings.Contains(sql, "source_record_id = '") || strings.Contains(sql, "'"+m[1]+"'") {
					rows = append(rows, []string{m[1]})
				}
			}
		}
		if !strings.Contains(sql, "OFFSET 0") && !strings.Contains(sql, "source_record_id = '") {
			rows = nil
		}
		db.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"output": []any{map[string]any{"records": map[string]any{"rows": rows}}}})
		return
	}
	if strings.Contains(sql, "INSERT INTO tma1_messages") {
		db.mu.Lock()
		db.attempts++
		hold := db.hold
		status := 0
		if len(db.failures) > 0 {
			status, db.failures = db.failures[0], db.failures[1:]
		}
		drop := db.dropResponse
		db.dropResponse = false
		db.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"injected"}`))
			return
		}
		if hold != nil {
			<-hold
		}
		db.mu.Lock()
		db.inserts = append(db.inserts, sql)
		db.mu.Unlock()
		if drop {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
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

// tokens sums input and output tokens over every stored row.
func (db *fakeMessagesDB) tokens() (input, output int) {
	for _, ins := range db.messageInserts() {
		for _, m := range usagePattern.FindAllStringSubmatch(ins, -1) {
			in, _ := strconv.Atoi(m[1])
			out, _ := strconv.Atoi(m[2])
			input, output = input+in, output+out
		}
	}
	return input, output
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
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

func (db *fakeMessagesDB) assertTokens(t *testing.T, input, output int) {
	t.Helper()
	if in, out := db.tokens(); in != input || out != output {
		t.Fatalf("want %d/%d tokens, got %d/%d", input, output, in, out)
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

func hasSession(w *Watcher, sessionID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.sessions[sessionID]
	return ok
}

func TestLineRowsShareOneInsert(t *testing.T) {
	db := &fakeMessagesDB{}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, `{"type":"assistant","uuid":"a1","timestamp":"2026-12-01T10:00:01Z","message":{"id":"msg1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}},{"type":"tool_use","id":"t2","name":"Read","input":{}}],"usage":{"input_tokens":10,"output_tokens":5}}}`))
	db.assertInserts(t, 1)
	ins := db.messageInserts()[0]
	if !strings.Contains(ins, "/tooluse:t1'") || !strings.Contains(ins, "/tooluse:t2'") {
		t.Fatalf("both tool calls belong to one INSERT: %s", ins)
	}
	db.assertTokens(t, 10, 5)
}

// A failed write must not let later entries of the same response store
// their deltas first.
func TestFailedWriteBlocksLaterLines(t *testing.T) {
	db := &fakeMessagesDB{failures: []int{http.StatusServiceUnavailable}}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineAssistant, lineAssistantTool)
	w.Watch("s", path)
	db.waitInserts(t, 2)
	if !strings.Contains(db.messageInserts()[0], "'hi'") {
		t.Fatalf("lines stored out of order: %q", db.messageInserts())
	}
	restarted(t, w).Watch("s", path)
	db.assertInserts(t, 2)
	db.assertTokens(t, 10, 8)
}

func TestLostAcknowledgementIsReconciled(t *testing.T) {
	db := &fakeMessagesDB{dropResponse: true}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineAssistant)
	w.Watch("s", path)
	db.waitInserts(t, 1)

	w.Stop("s")
	w.Watch("s", path)
	db.assertInserts(t, 1)
	restarted(t, w).Watch("s", path)
	db.assertInserts(t, 1)
	db.assertTokens(t, 10, 5)
}

// A rejected INSERT holds the tail at its line, so the totals do not
// depend on whether the transcript is replayed in this process or after a
// restart.
func TestRejectedLineHoldsTheTail(t *testing.T) {
	db := &fakeMessagesDB{failures: []int{http.StatusBadRequest}}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineAssistant)
	w.Watch("s", path)
	waitFor(t, "rejected insert", func() bool { return db.insertAttempts() == 1 })

	w.Stop("s")
	w.Watch("s", path)
	appendTranscript(t, path, lineAssistantTool)
	db.waitInserts(t, 2)
	db.assertTokens(t, 10, 8)

	restarted(t, w).Watch("s", path)
	db.assertInserts(t, 2)
	db.assertTokens(t, 10, 8)
}

// GreptimeDB answers 408 when /v1/sql hits its request timeout.
func TestRequestTimeoutIsRetried(t *testing.T) {
	db := &fakeMessagesDB{failures: []int{http.StatusRequestTimeout}}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, lineUser, lineAssistant))
	db.waitInserts(t, 2)
	if !strings.Contains(db.messageInserts()[0], "'hello'") {
		t.Fatalf("timed-out line lost: %q", db.messageInserts())
	}
}

func TestStopAllCancelsDisplacedTail(t *testing.T) {
	db := &fakeMessagesDB{failures: []int{http.StatusServiceUnavailable}}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineUser)
	w.Watch("s", path)
	waitFor(t, "failed insert", func() bool { return db.insertAttempts() == 1 })

	w.Stop("s")
	w.Watch("s", path)
	w.StopAll()
	time.Sleep(2 * writeRetryMin)
	if n := db.insertAttempts(); n != 1 {
		t.Fatalf("INSERT after shutdown: %d attempts", n)
	}
}

// Claude Code fires Stop after every turn and the next turn's hook calls
// Watch right away, before the retired tail has exited.
func TestImmediateRewatchAfterStop(t *testing.T) {
	db := &fakeMessagesDB{failures: []int{http.StatusServiceUnavailable}}
	w := newTestWatcher(t, db)
	path := writeTranscript(t, lineUser)
	w.Watch("s", path)
	waitFor(t, "failed insert", func() bool { return db.insertAttempts() == 1 })

	w.Stop("s")
	w.Watch("s", path)
	appendTranscript(t, path, lineAssistant)
	db.waitInserts(t, 2)
	db.assertInserts(t, 2)
}

func TestEndStoresLinesAlreadyInFile(t *testing.T) {
	hold := make(chan struct{})
	db := &fakeMessagesDB{hold: hold}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, lineUser, lineAssistant))
	waitFor(t, "pending insert", func() bool { return db.insertAttempts() == 1 })

	w.End("s")
	close(hold)
	db.waitInserts(t, 2)
	waitFor(t, "session removed", func() bool { return !hasSession(w, "s") })
}

func TestEndAfterTailExitedRemovesSession(t *testing.T) {
	db := &fakeMessagesDB{}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, lineUser))
	db.waitInserts(t, 1)
	w.Stop("s")
	w.mu.Lock()
	done := w.sessions["s"].done
	w.mu.Unlock()
	<-done
	w.End("s")
	if hasSession(w, "s") {
		t.Fatal("ended session kept after its tail exited")
	}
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
	db.assertTokens(t, 20, 10)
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
	db.assertTokens(t, 10, 8)
}

// The hook that starts a tail may be the session's last, so a failed key
// load must not leave the transcript unread.
func TestKeyLoadFailureIsRetried(t *testing.T) {
	db := &fakeMessagesDB{selectFailures: 1}
	w := newTestWatcher(t, db)
	w.Watch("s", writeTranscript(t, lineUser))
	w.End("s")
	db.waitInserts(t, 1)
}
