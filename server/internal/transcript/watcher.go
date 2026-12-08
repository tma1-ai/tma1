// Package transcript watches Claude Code JSONL transcript files and inserts
// parsed conversation messages into GreptimeDB.
package transcript

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tma1-ai/tma1/server/internal/strutil"
)

const (
	pollInterval    = 500 * time.Millisecond
	maxContentLen   = 32768
	insertTimeout   = 10 * time.Second
	maxToolInput    = 2048
	maxToolContent  = 4096
	sessionStartKey = "__session_started__" // seen-map marker for SessionStart dedup
)

// maxConcurrentInserts limits the number of concurrent SQL INSERT goroutines
// to prevent overwhelming GreptimeDB when backfilling large transcripts.
var insertSem = make(chan struct{}, 16)

// BroadcastFunc is called to fan out hook events to SSE subscribers.
type BroadcastFunc func(data []byte)

// Watcher manages per-session JSONL transcript file watchers.
type Watcher struct {
	mu        sync.Mutex
	sessions  map[string]*sessionWatch
	sqlURL    string
	logger    *slog.Logger
	broadcast BroadcastFunc

	// codexParentSession maps a Codex rollout-file timestamp prefix
	// (the value codexSessionGroup returns) to the parent run's
	// conversation UUID. Populated when a non-subagent session_meta is
	// parsed; consulted by subagent files in the same run so their
	// SubagentStart / SubagentStop rows land in the parent's UUID-keyed
	// session rather than the legacy filename-prefix bucket.
	codexParentSession map[string]string

	// IsLiveSession, when set, tells the Codex JSONL parser to skip
	// inserts for any session that has recently emitted a hook event
	// to /api/hooks (i.e. the Codex adapter is wired and posting in
	// real time). Without this, the JSONL parser and the hook handler
	// would both write rows for the same Codex event. handler.New
	// installs the gate at startup; main.go does the wiring.
	IsLiveSession func(sessionID string) bool
}

// recordCodexParentSession publishes the parent UUID for a Codex
// timestamp prefix. Called once per main-session rollout file; safe
// to call repeatedly with the same value.
func (w *Watcher) recordCodexParentSession(prefix, uuid string) {
	if prefix == "" || uuid == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.codexParentSession == nil {
		w.codexParentSession = map[string]string{}
	}
	w.codexParentSession[prefix] = uuid
}

// lookupCodexParentSession returns the parent UUID for a Codex
// timestamp prefix, or "" if the parent's session_meta hasn't been
// processed yet (subagent goroutine may have raced ahead of parent).
func (w *Watcher) lookupCodexParentSession(prefix string) string {
	if prefix == "" {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.codexParentSession == nil {
		return ""
	}
	return w.codexParentSession[prefix]
}

type sessionWatch struct {
	cancel  context.CancelFunc
	seen    map[string]struct{} // content hashes for dedup
	stopped bool                // true after watcher goroutine exits (can be restarted)
	ccUsage map[string]msgUsage

	// Claude Code only; guarded by Watcher.mu except where noted.
	//
	// Stop and End close drain: the tail reads the complete lines already
	// in the file, then exits. The entry is marked stopped at once so the
	// next Watch starts a replacement, which waits for done before it
	// touches seen, so two tails never write for one session. ended
	// entries are removed when their tail exits, or at End if it already
	// has.
	done     chan struct{}
	drain    chan struct{}
	draining bool
	ended    bool
	exited   bool
	// seeded means seen holds every row this session has in tma1_messages.
	// Owned by the tail goroutine; handed over through done.
	seeded bool
}

// NewWatcher creates a transcript watcher that writes to the given GreptimeDB instance.
// The optional broadcast callback fans out hook events to SSE subscribers.
func NewWatcher(greptimeHTTPPort int, logger *slog.Logger, broadcast BroadcastFunc) *Watcher {
	return &Watcher{
		sessions:  make(map[string]*sessionWatch),
		sqlURL:    fmt.Sprintf("http://localhost:%d/v1/sql", greptimeHTTPPort),
		logger:    logger,
		broadcast: broadcast,
	}
}

// Watch starts tailing a JSONL transcript file for the given session.
// It reads from the beginning to capture existing content, then polls for new lines.
// Safe to call multiple times for the same session — duplicates are ignored.
//
// The watcher always emits its own SessionStart on the first valid transcript entry.
// When called from the hook handler, this may produce a duplicate SessionStart row,
// but tma1_hook_events is append_mode=true and consumers use SELECT DISTINCT session_id,
// so duplicates are harmless. This is safer than suppressing the fallback, because the
// hook handler's own insertHookEvent is async and may fail silently.
func (w *Watcher) Watch(sessionID, transcriptPath string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	existing, ok := w.sessions[sessionID]
	if ok && !existing.stopped {
		return // already watching
	}

	ctx, cancel := context.WithCancel(context.Background())
	sw := &sessionWatch{cancel: cancel, done: make(chan struct{}), drain: make(chan struct{})}
	if ok && !existing.ended {
		sw.seen, sw.ccUsage = existing.seen, existing.ccUsage
	}
	if sw.seen == nil {
		sw.seen = make(map[string]struct{})
	}
	if sw.ccUsage == nil {
		sw.ccUsage = make(map[string]msgUsage)
	}
	w.sessions[sessionID] = sw

	go w.tailFile(ctx, sessionID, transcriptPath, sw, existing)
	w.logger.Info("started watching transcript", "session", sessionID, "path", transcriptPath)
}

// Stop retires the session's tail once it has stored the complete lines
// already in the file. Claude Code fires Stop after every turn, and the
// next Watch re-reads the file from the top, so the entry keeps its seen
// and usage maps for that re-read.
func (w *Watcher) Stop(sessionID string) {
	w.retire(sessionID, false)
}

// End retires the tail like Stop and drops the session's state once the
// tail exits. A resumed session reloads its dedup keys from tma1_messages.
func (w *Watcher) End(sessionID string) {
	w.retire(sessionID, true)
}

func (w *Watcher) retire(sessionID string, ended bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sw, ok := w.sessions[sessionID]
	if !ok {
		return
	}
	sw.stopped = true
	if sw.drain != nil && !sw.draining {
		sw.draining = true
		close(sw.drain)
	}
	if ended {
		sw.ended = true
		if sw.exited {
			delete(w.sessions, sessionID)
		}
	}
	w.logger.Info("stopping transcript watcher", "session", sessionID, "end", ended)
}

// StopAll stops all active watchers. Called on server shutdown.
func (w *Watcher) StopAll() {
	w.mu.Lock()
	sessions := w.sessions
	w.sessions = make(map[string]*sessionWatch)
	w.mu.Unlock()

	for _, sw := range sessions {
		sw.cancel()
	}
}

func (w *Watcher) tailFile(ctx context.Context, sessionID, filePath string, watch, prev *sessionWatch) {
	seen, usage := watch.seen, watch.ccUsage
	// Mark as stopped on exit — preserves seen map so Watch() can retry without re-inserting.
	defer func() {
		w.mu.Lock()
		watch.exited = true
		if sw := w.sessions[sessionID]; sw == watch {
			sw.stopped = true
			if sw.ended {
				delete(w.sessions, sessionID)
			}
		}
		w.mu.Unlock()
		if watch.done != nil {
			close(watch.done)
		}
	}()

	// prev is already retired. Wait even if this tail is cancelled, so a
	// later replacement cannot overlap with prev.
	if prev != nil && prev.done != nil {
		<-prev.done
		w.mu.Lock()
		inherit := !prev.ended
		w.mu.Unlock()
		if inherit {
			watch.seeded = prev.seeded
		}
	}

	// Wait briefly for the file to appear (hook may arrive before file is created).
	var f *os.File
	for i := 0; i < 10; i++ {
		var err error
		f, err = os.Open(filePath) //nolint:gosec
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
	if f == nil {
		w.logger.Warn("transcript file not found after retries, will retry on next hook", "path", filePath)
		return
	}
	defer f.Close()

	if !watch.seeded {
		if err := w.loadPersistedKeys(ctx, sessionID, seen); err != nil {
			// Reading without the persisted keys would re-insert the whole
			// transcript; the next hook event retries.
			w.logger.Warn("transcript: load persisted rows failed, will retry on next hook",
				"session", sessionID, "error", err)
			return
		}
		watch.seeded = true
	}

	reader := bufio.NewReader(f)
	var buf strings.Builder
	draining := false

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			buf.WriteString(line)
			if strings.HasSuffix(line, "\n") {
				trimmed := strings.TrimSpace(buf.String())
				buf.Reset()
				if trimmed != "" && !w.processLine(ctx, sessionID, trimmed, seen, usage) {
					// Cancelled with a write in an unknown state; the
					// next tail reconciles against tma1_messages.
					watch.seeded = false
					return
				}
			}
			continue
		}

		if err == io.EOF {
			if draining {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-watch.drain:
				// Read once more: lines may have landed since this EOF.
				draining = true
			case <-time.After(pollInterval):
			}
			continue
		}

		if err != nil {
			w.logger.Warn("transcript read error", "session", sessionID, "error", err)
			return
		}
	}
}

// transcriptEntry matches the JSONL format written by Claude Code.
type transcriptEntry struct {
	SessionID string         `json:"sessionId"`
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"` // "user", "assistant", "progress"
	UUID      string         `json:"uuid"`
	Message   *transcriptMsg `json:"message"`
	CWD       string         `json:"cwd"`
}

type transcriptMsg struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"` // string or []contentBlock
	Usage   *msgUsage       `json:"usage"`
}

// msgUsage captures token counts from the API response.
type msgUsage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	// Splits cache writes by duration, which Anthropic bills at different
	// rates. Older transcripts omit it.
	CacheCreation *cacheCreationSplit `json:"cache_creation"`
	ServiceTier   string              `json:"service_tier"`
}

type cacheCreationSplit struct {
	LongTokens int64 `json:"ephemeral_1h_input_tokens"`
}

func (u msgUsage) countsZero() bool {
	return u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 && u.CacheCreationTokens == 0
}

type contentBlock struct {
	Type      string          `json:"type"` // "text", "thinking", "tool_use", "tool_result"
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Name      string          `json:"name"`        // tool_use
	ID        string          `json:"id"`          // tool_use
	Input     json.RawMessage `json:"input"`       // tool_use
	ToolUseID string          `json:"tool_use_id"` // tool_result
	Content   json.RawMessage `json:"content"`     // tool_result (string or array)
}

// processLine stores one transcript line and reports false only when ctx
// is cancelled before the line's write is resolved. Lines are stored in
// file order: the tail does not read past a line until it is stored or
// rejected, so usage deltas always build on what is stored.
func (w *Watcher) processLine(ctx context.Context, sessionID, line string, seen map[string]struct{}, usageByResponse map[string]msgUsage) bool {
	var entry transcriptEntry
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return true // skip unparseable
	}

	// Only process user/assistant conversation entries.
	if entry.Type != "user" && entry.Type != "assistant" {
		return true
	}
	if entry.Message == nil {
		return true
	}

	ts, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
	if err != nil {
		ts = time.Now()
	}

	// Emit SessionStart on the first valid entry processed for this session
	// unless it has already been recorded in seen.
	if _, ok := seen[sessionStartKey]; !ok {
		if err := w.insertCCSessionStart(sessionID, entry.CWD, ts); err != nil {
			w.logger.Warn("failed to insert SessionStart, will retry on next line",
				"session", sessionID, "error", err)
			// Don't set flag — retry on next processLine call.
			// Continue below to process the current message (don't lose it).
		} else {
			seen[sessionStartKey] = struct{}{}
		}
	}

	role := entry.Message.Role
	if role == "human" {
		role = "user"
	}
	model := entry.Message.Model

	// Content can be a string or array of blocks.
	content := entry.Message.Content
	if len(content) == 0 {
		return true
	}

	lineID := transcriptLineID(line)
	lineKey := persistedLineKey(lineID)

	// UUID distinguishes repeated user requests from replayed entries. Hash
	// the full content so two long messages with a common prefix remain distinct.
	contentKey := func(msgType, content string) string {
		h := sha256.Sum256([]byte(entry.UUID + "|" + msgType + "|" + role + "|" + content))
		return hex.EncodeToString(h[:16])
	}

	// Determine message type from role.
	emitType := role
	if emitType != "user" {
		emitType = "assistant"
	}

	// Streaming entries repeat response-level counters; persist only their increases.
	var usage *msgUsage
	commitUsage := func() {}
	if entry.Type == "assistant" && entry.Message.Usage != nil {
		usage = entry.Message.Usage
		if id := entry.Message.ID; id != "" {
			previous, recorded := usageByResponse[id]
			current := *usage
			current.InputTokens = max(current.InputTokens, previous.InputTokens)
			current.OutputTokens = max(current.OutputTokens, previous.OutputTokens)
			current.CacheReadTokens = max(current.CacheReadTokens, previous.CacheReadTokens)
			current.CacheCreationTokens = max(current.CacheCreationTokens, previous.CacheCreationTokens)
			delta := msgUsage{
				InputTokens:         current.InputTokens - previous.InputTokens,
				OutputTokens:        current.OutputTokens - previous.OutputTokens,
				CacheReadTokens:     current.CacheReadTokens - previous.CacheReadTokens,
				CacheCreationTokens: current.CacheCreationTokens - previous.CacheCreationTokens,
				ServiceTier:         current.ServiceTier,
			}
			if current.CacheCreation != nil {
				var previousLong int64
				if previous.CacheCreation != nil {
					previousLong = previous.CacheCreation.LongTokens
				}
				currentLong := max(current.CacheCreation.LongTokens, previousLong)
				current.CacheCreation = &cacheCreationSplit{LongTokens: currentLong}
				delta.CacheCreation = &cacheCreationSplit{LongTokens: currentLong - previousLong}
			} else {
				// Keep the last reported split so a later entry does not
				// count it again; this entry's own split stays unknown.
				current.CacheCreation = previous.CacheCreation
			}
			commitUsage = func() { usageByResponse[id] = current }
			usage = &delta
			if recorded && delta.countsZero() {
				usage = nil
			}
		}
	}

	// The line is already stored; folding its counters keeps later
	// streaming deltas correct after a restart.
	if _, ok := seen[lineKey]; ok {
		commitUsage()
		return true
	}

	var rows []messageRow
	claimed := map[string]struct{}{}
	claim := func(key string) bool {
		if _, ok := seen[key]; ok {
			return false
		}
		if _, ok := claimed[key]; ok {
			return false
		}
		claimed[key] = struct{}{}
		return true
	}
	// Usage rides on the first text or tool_use row of the line.
	add := func(key, messageType, role, content, toolName, toolUseID string, withUsage bool) {
		row := messageRow{recordID: lineID + "/" + key, messageType: messageType, role: role,
			content: content, toolName: toolName, toolUseID: toolUseID}
		if withUsage {
			row.usage, usage = usage, nil
		}
		rows = append(rows, row)
	}

	var strContent string
	if err := json.Unmarshal(content, &strContent); err == nil {
		strContent = strings.TrimSpace(strContent)
		if key := contentKey(emitType, strContent); strContent != "" && claim(key) {
			add(key, emitType, role, truncate(strContent, maxContentLen), "", "", true)
		}
	} else {
		var blocks []contentBlock
		if err := json.Unmarshal(content, &blocks); err != nil {
			return true
		}
		emitRole := role
		if role != "user" {
			emitRole = "assistant"
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				text := strings.TrimSpace(b.Text)
				if key := contentKey(emitRole, text); text != "" && claim(key) {
					add(key, emitRole, role, truncate(text, maxContentLen), "", "", true)
				}
			case "thinking":
				thinking := strings.TrimSpace(b.Thinking)
				if key := contentKey("thinking", thinking); thinking != "" && claim(key) {
					add(key, "thinking", role, truncate(thinking, maxContentLen), "", "", false)
				}
			case "tool_use":
				// tool_use dedup by ID, not content.
				if key := "tooluse:" + b.ID; claim(key) {
					add(key, "tool_use", emitRole, truncate(string(b.Input), maxToolInput), b.Name, b.ID, true)
				}
			case "tool_result":
				if key := "toolresult:" + b.ToolUseID; claim(key) {
					resultStr := extractToolResultContent(b.Content)
					add(key, "tool_result", role, truncate(resultStr, maxToolContent), "", b.ToolUseID, false)
				}
			}
		}
	}
	if usage != nil {
		add(usageRecordKey, "usage", "assistant", "", "", "", true)
	}

	if len(rows) > 0 {
		stored, err := w.storeLine(ctx, ts, sessionID, model, rows)
		if err != nil {
			return false
		}
		if !stored {
			// Rejected, never applied. The uncommitted usage state lets the
			// next entry of the response carry this entry's increase.
			for key := range claimed {
				seen[key] = struct{}{}
			}
			seen[lineKey] = struct{}{}
			return true
		}
	}
	for key := range claimed {
		seen[key] = struct{}{}
	}
	seen[lineKey] = struct{}{}
	commitUsage()
	return true
}

const (
	writeRetryMin = 500 * time.Millisecond
	writeRetryMax = 10 * time.Second
)

// storeLine writes one line's rows. It reports false when GreptimeDB
// rejected the INSERT (a 4xx other than 429), which means it was not
// applied. Any other failure leaves the outcome unknown, so the line is
// looked up by its first record id before it is written again; the rows
// of a line are stored together, so finding one means the write was
// applied. The error is ctx's once it is cancelled.
func (w *Watcher) storeLine(ctx context.Context, ts time.Time, sessionID, model string, rows []messageRow) (bool, error) {
	backoff := writeRetryMin
	wait := func() error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			backoff = min(2*backoff, writeRetryMax)
			return nil
		}
	}
	for {
		err := w.writeMessages(ts, sessionID, model, rows)
		if err == nil {
			return true, nil
		}
		if isRejected(err) {
			w.logger.Warn("transcript line rejected by GreptimeDB, skipping",
				"session", sessionID, "record", rows[0].recordID, "error", err)
			return false, nil
		}
		w.logger.Warn("transcript write failed, retrying", "session", sessionID, "error", err)
		for {
			if err := wait(); err != nil {
				return false, err
			}
			stored, err := w.lineStored(ctx, sessionID, rows[0].recordID)
			if err == nil {
				if stored {
					return true, nil
				}
				break
			}
			w.logger.Warn("transcript write check failed, retrying", "session", sessionID, "error", err)
		}
	}
}

func (w *Watcher) lineStored(ctx context.Context, sessionID, recordID string) (bool, error) {
	rows, err := w.querySQL(ctx, fmt.Sprintf(
		"SELECT source_record_id FROM tma1_messages WHERE session_id = '%s' AND source_record_id = '%s' LIMIT 1",
		escapeSQLString(sessionID), escapeSQLString(recordID)))
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// usageRecordKey identifies a usage-only row within its line.
const usageRecordKey = "usage"

// transcriptLineID identifies a JSONL line by its bytes. Claude Code only
// appends to transcripts, so a line keeps its ID across re-reads, and the ID
// does not depend on uuid or message.id being present.
func transcriptLineID(line string) string {
	h := sha256.Sum256([]byte(line))
	return hex.EncodeToString(h[:16])
}

func persistedLineKey(lineID string) string {
	return "line:" + lineID
}

const persistedKeysPageSize = 1000

// loadPersistedKeys fills seen from the rows this session already has in
// tma1_messages; source_record_id holds "<line id>/<dedup key>". Rows
// written before source_record_id existed are not covered.
func (w *Watcher) loadPersistedKeys(ctx context.Context, sessionID string, seen map[string]struct{}) error {
	for offset := 0; ; offset += persistedKeysPageSize {
		rows, err := w.querySQL(ctx, fmt.Sprintf(
			"SELECT DISTINCT source_record_id FROM tma1_messages WHERE session_id = '%s' "+
				"AND source_record_id IS NOT NULL ORDER BY source_record_id LIMIT %d OFFSET %d",
			escapeSQLString(sessionID), persistedKeysPageSize, offset))
		if err != nil {
			return err
		}
		for _, row := range rows {
			if len(row) != 1 {
				return fmt.Errorf("unexpected row width %d", len(row))
			}
			lineID, key, ok := strings.Cut(row[0], "/")
			if !ok {
				continue
			}
			seen[key] = struct{}{}
			seen[persistedLineKey(lineID)] = struct{}{}
			// SessionStart is written before the first message row.
			seen[sessionStartKey] = struct{}{}
		}
		if len(rows) < persistedKeysPageSize {
			return nil
		}
	}
}

// querySQL runs a SELECT and returns its rows as strings.
func (w *Watcher) querySQL(ctx context.Context, sql string) ([][]string, error) {
	body, err := w.postSQL(ctx, sql)
	if err != nil {
		return nil, err
	}
	var out struct {
		Output []struct {
			Records struct {
				Rows [][]string `json:"rows"`
			} `json:"records"`
		} `json:"output"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if len(out.Output) != 1 {
		return nil, fmt.Errorf("expected 1 result set, got %d", len(out.Output))
	}
	return out.Output[0].Records.Rows, nil
}

// postSQL runs one statement and fails on any GreptimeDB error, including
// one reported in a 200 response.
func (w *Watcher) postSQL(ctx context.Context, sql string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, insertTimeout)
	defer cancel()

	form := url.Values{}
	form.Set("sql", sql)
	req, err := newPostRequest(ctx, w.sqlURL, form)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &sqlStatusError{status: resp.StatusCode, body: strutil.SafeTruncate(string(body), 256)}
	}
	var status struct {
		Code  int    `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if status.Code != 0 || status.Error != "" {
		return nil, fmt.Errorf("greptimedb error %d: %s", status.Code, status.Error)
	}
	return body, nil
}

type sqlStatusError struct {
	status int
	body   string
}

func (e *sqlStatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.status, e.body)
}

// isRejected reports whether GreptimeDB refused the statement without
// applying it: it maps invalid statements, missing tables and auth
// failures to 4xx, and retryable or unknown outcomes to 429 and 5xx.
func isRejected(err error) bool {
	var se *sqlStatusError
	return errors.As(err, &se) && se.status >= 400 && se.status < 500 && se.status != http.StatusTooManyRequests
}

// extractToolResultContent normalizes tool_result content (string or [{text}] array).
func extractToolResultContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(p.Text)
		}
		return sb.String()
	}
	return string(raw)
}

type messageRow struct {
	recordID, messageType, role, content, toolName, toolUseID string
	usage                                                     *msgUsage
}

// writeMessages stores one transcript line's rows with a single INSERT.
// tma1_messages has one region, and GreptimeDB writes one request to a
// region as one WAL entry, so the rows land together or not at all.
func (w *Watcher) writeMessages(ts time.Time, sessionID, model string, rows []messageRow) error {
	var sb strings.Builder
	sb.WriteString("INSERT INTO tma1_messages (ts, session_id, message_type, \"role\", content, model, tool_name, tool_use_id, source_record_id, " +
		"input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, cache_creation_long_tokens, service_tier) VALUES ")
	for i, r := range rows {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "(%d, '%s', '%s', '%s', '%s', '%s', '%s', '%s', '%s', ",
			ts.UnixMilli(),
			escapeSQLString(sessionID),
			escapeSQLString(r.messageType),
			escapeSQLString(r.role),
			escapeSQLString(r.content),
			escapeSQLString(model),
			escapeSQLString(r.toolName),
			escapeSQLString(r.toolUseID),
			escapeSQLString(r.recordID))
		if u := r.usage; u != nil {
			fmt.Fprintf(&sb, "%d, %d, %d, %d, %s, %s)", u.InputTokens, u.OutputTokens, u.CacheReadTokens,
				u.CacheCreationTokens, u.longCacheWriteSQL(), nullableString(u.ServiceTier))
		} else {
			sb.WriteString("NULL, NULL, NULL, NULL, NULL, NULL)")
		}
	}

	insertSem <- struct{}{}
	defer func() { <-insertSem }()
	// Not tied to the tail's context, so cancelling a tail does not leave
	// a write in an unknown state.
	_, err := w.postSQL(context.Background(), sb.String())
	return err
}

func (w *Watcher) execSQL(sql string) {
	form := url.Values{}
	form.Set("sql", sql)

	ctx, cancel := context.WithTimeout(context.Background(), insertTimeout)
	defer cancel()

	req, err := newPostRequest(ctx, w.sqlURL, form)
	if err != nil {
		w.logger.Warn("transcript insert: create request failed", "error", err)
		return
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		w.logger.Debug("transcript insert failed", "error", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body) // drain

	if resp.StatusCode != 200 {
		w.logger.Debug("transcript insert non-200", "status", resp.StatusCode)
	}
}

// longCacheWriteSQL is NULL when the transcript did not split cache writes
// by duration, so the write cost stays unknown.
func (u msgUsage) longCacheWriteSQL() string {
	if u.CacheCreation == nil {
		return "NULL"
	}
	return strconv.FormatInt(u.CacheCreation.LongTokens, 10)
}

func nullableString(s string) string {
	if s == "" {
		return "NULL"
	}
	return "'" + escapeSQLString(s) + "'"
}

func truncate(s string, maxLen int) string {
	return strutil.SafeTruncate(s, maxLen)
}

func escapeSQLString(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// broadcastHookEvent sends a hook-compatible JSON payload to SSE subscribers.
// Fields match the Claude Code hook schema so the live canvas can process them uniformly.
func (w *Watcher) broadcastHookEvent(sessionID, eventType, toolName, toolInput, toolUseID, toolResult, agentID, agentType string) {
	if w.broadcast == nil {
		return
	}
	payload := map[string]string{
		"session_id":      sessionID,
		"hook_event_name": eventType,
		"tool_name":       truncate(toolName, 256),
		"tool_input":      truncate(toolInput, maxToolInput),
		"tool_use_id":     toolUseID,
		"tool_response":   truncate(toolResult, maxToolContent),
		"agent_id":        agentID,
		"agent_type":      agentType,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	w.broadcast(data)
}

// insertCCSessionStart writes a SessionStart event to tma1_hook_events for Claude Code sessions.
// This aligns the CC watcher with Codex parsers, ensuring the source filter works
// even if CC HTTP hooks are not configured.
// Runs synchronously so the caller can retry on failure.
// Acquires insertSem to respect the concurrency limit shared with other inserts.
func (w *Watcher) insertCCSessionStart(sessionID, cwd string, ts time.Time) error {
	insertSem <- struct{}{}
	defer func() { <-insertSem }()

	msTs := ts.UnixMilli()

	stmt := fmt.Sprintf(
		"INSERT INTO tma1_hook_events "+
			"(ts, session_id, event_type, agent_source, tool_name, tool_input, tool_result, "+
			"tool_use_id, agent_id, agent_type, notification_type, \"message\", cwd, transcript_path, conversation_id) "+
			"VALUES (%d, '%s', 'SessionStart', 'claude_code', '', '', '', '', '', '', '', '', '%s', '', '')",
		msTs,
		escapeSQLString(sessionID),
		escapeSQLString(truncate(cwd, 512)),
	)

	form := url.Values{}
	form.Set("sql", stmt)

	ctx, cancel := context.WithTimeout(context.Background(), insertTimeout)
	defer cancel()

	req, err := newPostRequest(ctx, w.sqlURL, form)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		return fmt.Errorf("non-200 status: %d", resp.StatusCode)
	}
	return nil
}
