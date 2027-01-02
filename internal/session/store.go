// Package session persists project-isolated, append-only JSONL conversation
// logs with parent chains supporting resume, rename, fork, compact, and prune.
package session

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gocode/internal/llm"
)

// Event types appended to session JSONL files.
const (
	EventMeta       = "meta"
	EventMessage    = "message"
	EventCompact    = "compact"
	EventToolOutput = "tool_output"
	EventRename     = "rename"
	EventFork       = "fork"
	EventTodo       = "todo"
	EventUsage      = "usage"
)

// UsageRecord captures per-turn token and timing metrics in JSONL history.
type UsageRecord struct {
	Usage      llm.Usage `json:"usage"`
	Steps      int       `json:"steps,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	StopReason string    `json:"stop_reason,omitempty"`
}

// Event is one append-only record in a session JSONL file.
type Event struct {
	ID        string          `json:"id"`
	ParentID  string          `json:"parent_id,omitempty"`
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"ts"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// Summary describes a stored session for listing and resume pickers.
type Summary struct {
	ID        string
	Title     string
	Project   string
	Path      string
	Messages  int
	Compacts  int
	UpdatedAt time.Time
	ForkedOf  string
}

// Store manages sessions for one workspace directory.
type Store struct {
	project string
	dir     string
}

// NewStore creates a project-isolated session store under baseDir.
func NewStore(baseDir, workdir string) (*Store, error) {
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}
	if baseDir == "" {
		baseDir = filepath.Join(abs, ".gocode", "sessions")
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	projectHash := hex.EncodeToString(sum[:6])
	dir := filepath.Join(baseDir, projectHash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{project: abs, dir: dir}, nil
}

// Dir returns the directory storing this project's session JSONL files.
func (s *Store) Dir() string { return s.dir }

// Create starts a new empty session.
func (s *Store) Create(title string) (*Session, error) {
	id := newID("s")
	if strings.TrimSpace(title) == "" {
		title = "New session"
	}
	path := filepath.Join(s.dir, id+".jsonl")
	sess := &Session{
		ID:      id,
		Title:   title,
		Project: s.project,
		Path:    path,
		store:   s,
	}
	if err := sess.append(EventMeta, map[string]any{
		"session_id": id,
		"title":      title,
		"project":    s.project,
	}); err != nil {
		return nil, err
	}
	return sess, nil
}

// Open loads a session by exact ID or unique prefix.
func (s *Store) Open(id string) (*Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return s.Latest()
	}
	direct := filepath.Join(s.dir, id+".jsonl")
	if _, err := os.Stat(direct); err == nil {
		return s.loadFile(direct)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".jsonl")
		if strings.HasPrefix(name, id) {
			matches = append(matches, filepath.Join(s.dir, e.Name()))
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("session %q not found", id)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("session prefix %q is ambiguous (%d matches)", id, len(matches))
	}
	return s.loadFile(matches[0])
}

// Latest opens the most recently updated session in this project.
func (s *Store) Latest() (*Session, error) {
	list, err := s.List()
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("no saved sessions found for this project")
	}
	return s.loadFile(list[0].Path)
}

// List returns all sessions sorted newest first using a lightweight streaming
// scan that avoids buffering full transcripts into memory.
func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []Summary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		p := filepath.Join(s.dir, e.Name())
		sum, err := s.scanSummary(p, e)
		if err != nil {
			continue
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (s *Store) scanSummary(path string, entry os.DirEntry) (Summary, error) {
	f, err := os.Open(path)
	if err != nil {
		return Summary{}, err
	}
	defer f.Close()

	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	sum := Summary{
		ID:      id,
		Title:   id,
		Project: s.project,
		Path:    path,
	}
	if info, err := entry.Info(); err == nil {
		sum.UpdatedAt = info.ModTime()
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Type      string          `json:"type"`
			Timestamp time.Time       `json:"ts"`
			Data      json.RawMessage `json:"data,omitempty"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Timestamp.After(sum.UpdatedAt) {
			sum.UpdatedAt = ev.Timestamp
		}
		switch ev.Type {
		case EventMeta:
			var m struct {
				Title   string `json:"title"`
				Project string `json:"project"`
			}
			if json.Unmarshal(ev.Data, &m) == nil {
				if m.Title != "" {
					sum.Title = m.Title
				}
				if m.Project != "" {
					sum.Project = m.Project
				}
			}
		case EventRename:
			var r struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &r) == nil && r.Title != "" {
				sum.Title = r.Title
			}
		case EventFork:
			var fk struct {
				FromSession string `json:"from_session"`
			}
			if json.Unmarshal(ev.Data, &fk) == nil {
				sum.ForkedOf = fk.FromSession
			}
		case EventCompact:
			sum.Compacts++
		case EventMessage:
			sum.Messages++
		}
	}
	if err := sc.Err(); err != nil {
		return Summary{}, err
	}
	return sum, nil
}

// Prune deletes sessions older than maxAge and returns the number removed.
func (s *Store) Prune(maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-maxAge)
	list, err := s.List()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, item := range list {
		if item.UpdatedAt.Before(cutoff) {
			if os.Remove(item.Path) == nil {
				removed++
			}
		}
	}
	return removed, nil
}

func (s *Store) loadFile(path string) (*Session, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	sess := &Session{
		ID:      id,
		Title:   id,
		Project: s.project,
		Path:    path,
		events:  events,
		store:   s,
	}
	for _, ev := range events {
		sess.headID = ev.ID
		switch ev.Type {
		case EventMeta:
			var m struct {
				Title   string `json:"title"`
				Project string `json:"project"`
			}
			if json.Unmarshal(ev.Data, &m) == nil {
				if m.Title != "" {
					sess.Title = m.Title
				}
				if m.Project != "" {
					sess.Project = m.Project
				}
			}
		case EventRename:
			var r struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &r) == nil && r.Title != "" {
				sess.Title = r.Title
			}
		case EventFork:
			var fk struct {
				FromSession string `json:"from_session"`
			}
			if json.Unmarshal(ev.Data, &fk) == nil {
				sess.ForkedOf = fk.FromSession
			}
		case EventCompact:
			sess.compactCount++
		case EventTodo:
			var t struct {
				Todos json.RawMessage `json:"todos"`
			}
			if json.Unmarshal(ev.Data, &t) == nil {
				sess.latestTodo = append(json.RawMessage(nil), t.Todos...)
			}
		}
	}
	return sess, nil
}

// Session represents one append-only JSONL conversation thread.
type Session struct {
	mu           sync.Mutex
	ID           string
	Title        string
	Project      string
	Path         string
	ForkedOf     string
	headID       string
	events       []Event
	compactCount int
	latestTodo   json.RawMessage
	store        *Store
}

const maxPersistedThinkingBytes = 4096

// AppendMessage appends a conversation message event linked to headID.
// Overly long thinking traces are bounded before writing to JSONL so session
// logs stay compact across /resume.
func (s *Session) AppendMessage(msg llm.Message) error {
	if len(msg.Thinking) > maxPersistedThinkingBytes {
		msg.Thinking = clipUTF8ForStorage(msg.Thinking, maxPersistedThinkingBytes)
	}
	return s.append(EventMessage, msg)
}

func clipUTF8ForStorage(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	headBytes := maxBytes / 2
	tailBytes := maxBytes - headBytes
	for headBytes > 0 && (s[headBytes]&0xC0) == 0x80 {
		headBytes--
	}
	tailStart := len(s) - tailBytes
	for tailStart < len(s) && (s[tailStart]&0xC0) == 0x80 {
		tailStart++
	}
	return fmt.Sprintf("%s\n... [%d thinking bytes omitted] ...\n%s", s[:headBytes], tailStart-headBytes, s[tailStart:])
}

// AppendCompact records a compacted summary checkpoint.
func (s *Session) AppendCompact(summary string, dropped int) error {
	s.mu.Lock()
	s.compactCount++
	s.mu.Unlock()
	return s.append(EventCompact, map[string]any{
		"summary": summary,
		"dropped": dropped,
	})
}

// AppendTodo records the latest task list snapshot (todo_write state).
func (s *Session) AppendTodo(todos any) error {
	raw, err := json.Marshal(todos)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.latestTodo = raw
	s.mu.Unlock()
	return s.append(EventTodo, map[string]any{"todos": todos})
}

// LatestTodosJSON returns the most recent todo snapshot as a JSON array, or nil.
func (s *Session) LatestTodosJSON() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.latestTodo) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), s.latestTodo...)
}

// AppendToolOutputRef records a pointer to an offloaded large tool output file.
func (s *Session) AppendToolOutputRef(callID, toolName, path string, bytes int) error {
	return s.append(EventToolOutput, map[string]any{
		"call_id": callID,
		"tool":    toolName,
		"path":    path,
		"bytes":   bytes,
	})
}

// AppendUsage persists per-turn token consumption and duration metrics.
func (s *Session) AppendUsage(rec UsageRecord) error {
	return s.append(EventUsage, rec)
}

// TotalUsage sums all persisted usage records along the active parent chain.
func (s *Session) TotalUsage() llm.Usage {
	s.mu.Lock()
	chain := s.chainLocked()
	s.mu.Unlock()
	var total llm.Usage
	for _, ev := range chain {
		if ev.Type != EventUsage {
			continue
		}
		var rec UsageRecord
		if json.Unmarshal(ev.Data, &rec) == nil {
			total.Add(rec.Usage)
		}
	}
	return total
}

// Rename updates the session title via an append-only rename event.
func (s *Session) Rename(title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("title must not be empty")
	}
	s.mu.Lock()
	s.Title = title
	s.mu.Unlock()
	return s.append(EventRename, map[string]any{"title": title})
}

// Fork copies the current parent-chain events into an independent new session.
func (s *Session) Fork(title string) (*Session, error) {
	if s.store == nil {
		return nil, fmt.Errorf("session has no backing store")
	}
	s.mu.Lock()
	chain := s.chainLocked()
	fromID := s.ID
	fromHead := s.headID
	if strings.TrimSpace(title) == "" {
		title = s.Title + " (fork)"
	}
	s.mu.Unlock()

	forked, err := s.store.Create(title)
	if err != nil {
		return nil, err
	}
	forked.ForkedOf = fromID
	if err := forked.append(EventFork, map[string]any{
		"from_session": fromID,
		"from_head":    fromHead,
	}); err != nil {
		return nil, err
	}
	for _, ev := range chain {
		if ev.Type == EventMessage || ev.Type == EventCompact || ev.Type == EventToolOutput || ev.Type == EventTodo || ev.Type == EventUsage {
			if err := forked.appendRaw(ev.Type, ev.Data); err != nil {
				return nil, err
			}
			if ev.Type == EventCompact {
				forked.mu.Lock()
				forked.compactCount++
				forked.mu.Unlock()
			} else if ev.Type == EventTodo {
				var t struct {
					Todos json.RawMessage `json:"todos"`
				}
				if json.Unmarshal(ev.Data, &t) == nil {
					forked.mu.Lock()
					forked.latestTodo = append(json.RawMessage(nil), t.Todos...)
					forked.mu.Unlock()
				}
			}
		}
	}
	return forked, nil
}

// RebuildMessages walks the parent chain and reconstructs the active prompt
// messages starting from the latest compact checkpoint (if any).
func (s *Session) RebuildMessages() []llm.Message {
	s.mu.Lock()
	chain := s.chainLocked()
	s.mu.Unlock()

	lastCompact := -1
	for i, ev := range chain {
		if ev.Type == EventCompact {
			lastCompact = i
		}
	}

	var (
		msgs       []llm.Message
		compactSum string
		start      int
	)
	if lastCompact >= 0 {
		var c struct {
			Summary string `json:"summary"`
		}
		if json.Unmarshal(chain[lastCompact].Data, &c) == nil && strings.TrimSpace(c.Summary) != "" {
			compactSum = c.Summary
		}
		start = lastCompact + 1
	}

	var tail []llm.Message
	for _, ev := range chain[start:] {
		if ev.Type != EventMessage {
			continue
		}
		var m llm.Message
		if json.Unmarshal(ev.Data, &m) == nil && m.Role != "" {
			tail = append(tail, m)
		}
	}
	if compactSum != "" {
		msgs = append(msgs, llm.Message{
			Role:    llm.RoleUser,
			Content: "[Compacted conversation summary]\n" + compactSum,
		})
		// Omit the synthetic assistant ack when the next message is already assistant
		// so rebuilt history stays strictly alternating (matching contextctl.foldWithKeep).
		if len(tail) == 0 || tail[0].Role != llm.RoleAssistant {
			msgs = append(msgs, llm.Message{
				Role:    llm.RoleAssistant,
				Content: "Understood. I have the compacted context and will continue from here.",
			})
		}
	}
	msgs = append(msgs, tail...)
	return msgs
}

// Transcript returns all raw messages along the parent chain (including those
// before compaction) for UI replay.
func (s *Session) Transcript() []llm.Message {
	s.mu.Lock()
	chain := s.chainLocked()
	s.mu.Unlock()
	var out []llm.Message
	for _, ev := range chain {
		if ev.Type != EventMessage {
			continue
		}
		var m llm.Message
		if json.Unmarshal(ev.Data, &m) == nil && m.Role != "" {
			out = append(out, m)
		}
	}
	return out
}

func (s *Session) chainLocked() []Event {
	if len(s.events) == 0 {
		return nil
	}
	byID := make(map[string]Event, len(s.events))
	for _, ev := range s.events {
		byID[ev.ID] = ev
	}
	var rev []Event
	cur := s.headID
	seen := map[string]bool{}
	for cur != "" && !seen[cur] {
		seen[cur] = true
		ev, ok := byID[cur]
		if !ok {
			break
		}
		rev = append(rev, ev)
		cur = ev.ParentID
	}
	out := make([]Event, len(rev))
	for i := range rev {
		out[i] = rev[len(rev)-1-i]
	}
	return out
}

func (s *Session) append(typ string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.appendRaw(typ, raw)
}

func (s *Session) appendRaw(typ string, raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ev := Event{
		ID:        newID("e"),
		ParentID:  s.headID,
		Type:      typ,
		Timestamp: time.Now(),
		Data:      raw,
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	s.events = append(s.events, ev)
	s.headID = ev.ID
	return nil
}

func newID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s-%s", prefix, time.Now().Format("20060102-150405"), hex.EncodeToString(b[:]))
}
