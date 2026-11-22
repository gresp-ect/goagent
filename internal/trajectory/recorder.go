// Package trajectory records a structured execution trace for every agent
// run and derives metrics from it. Traces are JSONL: one event per line, easy
// to stream, analyze and diff.
package trajectory

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Event types.
const (
	EventRunStart     = "run_start"
	EventStepStart    = "step_start"
	EventLLMResponse  = "llm_response"
	EventToolCall     = "tool_call"
	EventToolResult   = "tool_result"
	EventPhase        = "phase"
	EventCompression  = "compression"
	EventRetrieval    = "retrieval"
	EventNudge        = "nudge"
	EventVerification = "verification"
	EventRunEnd       = "run_end"
	EventError        = "error"
)

// Event is one trace record.
type Event struct {
	Time  time.Time      `json:"time"`
	Type  string         `json:"type"`
	RunID string         `json:"run_id,omitempty"`
	Step  int            `json:"step,omitempty"`
	Phase string         `json:"phase,omitempty"`
	Data  map[string]any `json:"data,omitempty"`
}

// Recorder appends events to a JSONL file and keeps them in memory.
type Recorder struct {
	mu     sync.Mutex
	path   string
	runID  string
	file   *os.File
	writer *bufio.Writer
	events []Event
	closed bool
}

// NewRecorder creates (truncating) a trace file.
func NewRecorder(path, runID string) (*Recorder, error) {
	if path == "" {
		return &Recorder{runID: runID}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &Recorder{
		path:   path,
		runID:  runID,
		file:   f,
		writer: bufio.NewWriter(f),
	}, nil
}

// Path returns the trace file path ("" for in-memory recorders).
func (r *Recorder) Path() string { return r.path }

// Record appends one event. Failures to write are reported via the returned
// error but never abort the agent run.
func (r *Recorder) Record(typ string, step int, phase string, data map[string]any) error {
	if r == nil {
		return nil
	}
	ev := Event{Time: time.Now(), Type: typ, RunID: r.runID, Step: step, Phase: phase, Data: data}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.events = append(r.events, ev)
	if r.writer == nil {
		return nil
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := r.writer.Write(raw); err != nil {
		return err
	}
	if err := r.writer.WriteByte('\n'); err != nil {
		return err
	}
	return r.writer.Flush()
}

// Recordf is a convenience wrapper that builds a data map.
func (r *Recorder) Recordf(typ string, step int, phase string, keyValues ...any) error {
	data := map[string]any{}
	for i := 0; i+1 < len(keyValues); i += 2 {
		key, ok := keyValues[i].(string)
		if !ok {
			continue
		}
		data[key] = keyValues[i+1]
	}
	return r.Record(typ, step, phase, data)
}

// Events returns a copy of the recorded events.
func (r *Recorder) Events() []Event {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.events))
	copy(out, r.events)
	return out
}

// Close flushes and closes the file.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	var err error
	if r.writer != nil {
		err = r.writer.Flush()
	}
	if r.file != nil {
		if cerr := r.file.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// LoadFile reads a JSONL trace.
func LoadFile(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		events = append(events, ev)
	}
	return events, scanner.Err()
}

// RunTrace is one loaded trace file.
type RunTrace struct {
	Path   string
	Events []Event
}

// LoadDir loads every *.jsonl file under dir (recursively).
func LoadDir(dir string) ([]RunTrace, error) {
	var traces []RunTrace
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), ".jsonl") {
			return nil
		}
		events, err := LoadFile(p)
		if err != nil {
			return fmt.Errorf("load %s: %w", p, err)
		}
		// Experiment directories also contain predictions.jsonl. Those parse
		// as zero-valued events, so require the run_start marker that every
		// real trace writes.
		if _, ok := FindRunStart(events); !ok {
			return nil
		}
		traces = append(traces, RunTrace{Path: p, Events: events})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(traces, func(i, j int) bool { return traces[i].Path < traces[j].Path })
	return traces, nil
}

// FindRunEnd returns the run_end event, if present.
func FindRunEnd(events []Event) (Event, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == EventRunEnd {
			return events[i], true
		}
	}
	return Event{}, false
}

// FindRunStart returns the run_start event, if present.
func FindRunStart(events []Event) (Event, bool) {
	for _, ev := range events {
		if ev.Type == EventRunStart {
			return ev, true
		}
	}
	return Event{}, false
}
