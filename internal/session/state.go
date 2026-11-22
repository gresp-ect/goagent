// Package session holds the mutable knowledge accumulated during one agent
// run. Tools update it as they execute; the context builder reads it to build
// a compact "session knowledge" layer; the analyzer reads it for metrics.
package session

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// PlanStatus is the lifecycle state of a plan item.
type PlanStatus string

const (
	PlanPending    PlanStatus = "pending"
	PlanInProgress PlanStatus = "in_progress"
	PlanDone       PlanStatus = "done"
)

// PlanItem is one step of the agent's working plan.
type PlanItem struct {
	Description string     `json:"description"`
	Status      PlanStatus `json:"status"`
}

// CommandRecord captures one executed shell command.
type CommandRecord struct {
	Command  string        `json:"command"`
	ExitCode int           `json:"exit_code"`
	TimedOut bool          `json:"timed_out,omitempty"`
	IsTest   bool          `json:"is_test,omitempty"`
	Duration time.Duration `json:"duration_ms,omitempty"`
	Step     int           `json:"step"`
	Summary  string        `json:"summary,omitempty"`
	At       time.Time     `json:"at"`
}

// EditRecord captures one file mutation.
type EditRecord struct {
	Path      string    `json:"path"`
	Tool      string    `json:"tool"`
	Additions int       `json:"additions,omitempty"`
	Deletions int       `json:"deletions,omitempty"`
	Step      int       `json:"step"`
	At        time.Time `json:"at"`
}

// ReadRecord captures a file read (used for dedupe hints).
type ReadRecord struct {
	Path  string `json:"path"`
	Start int    `json:"start,omitempty"`
	End   int    `json:"end,omitempty"`
	Count int    `json:"count"`
	Step  int    `json:"step"`
}

// SearchRecord captures a code search.
type SearchRecord struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
	Glob    string `json:"glob,omitempty"`
	Matches int    `json:"matches"`
	Step    int    `json:"step"`
}

// ListRecord captures a directory listing.
type ListRecord struct {
	Path    string `json:"path"`
	Entries int    `json:"entries"`
	Step    int    `json:"step"`
}

// State is the shared, concurrency-safe run state.
type State struct {
	mu sync.Mutex

	RunID      string
	InstanceID string
	Task       string
	Phase      string
	Step       int
	Plan       []PlanItem
	Notes      []string

	readFiles   map[string]*ReadRecord
	editedFiles map[string]int
	editRecords []EditRecord
	commands    []CommandRecord
	searches    []SearchRecord
	listed      []ListRecord

	lastEditStep      int
	lastTestStep      int
	lastTestExit      int
	lastTestCommand   string
	lastTestTimedOut  bool
	verificationRuns  int
	failedTests       int
	consecutiveFailed int

	// Monotonic action sequence; step numbers can tie when an edit and a test
	// occur in the same model turn.
	actionSeq   int
	lastEditSeq int
	lastTestSeq int

	submitted     bool
	submitSummary string

	startedAt time.Time
}

// New creates an empty state for a run.
func New(runID, instanceID, task string) *State {
	return &State{
		RunID:       runID,
		InstanceID:  instanceID,
		Task:        task,
		readFiles:   map[string]*ReadRecord{},
		editedFiles: map[string]int{},
		startedAt:   time.Now(),
	}
}

// SetStep records the current agent step (1-based).
func (s *State) SetStep(step int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Step = step
}

// StepValue returns the current step.
func (s *State) StepValue() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Step
}

// SetPhase records the current phase.
func (s *State) SetPhase(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Phase = phase
}

// PhaseValue returns the current phase.
func (s *State) PhaseValue() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Phase
}

// SetPlan replaces the plan.
func (s *State) SetPlan(items []PlanItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]PlanItem, len(items))
	copy(cp, items)
	s.Plan = cp
}

// AddNote appends a short free-form note (deduplicated, bounded).
func (s *State) AddNote(note string) {
	note = strings.TrimSpace(note)
	if note == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.Notes {
		if n == note {
			return
		}
	}
	s.Notes = append(s.Notes, note)
	if len(s.Notes) > 20 {
		s.Notes = s.Notes[len(s.Notes)-20:]
	}
}

// RecordRead notes a file read.
func (s *State) RecordRead(path string, start, end, step int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.readFiles[path]
	if !ok {
		r = &ReadRecord{Path: path, Start: start, End: end, Step: step}
		s.readFiles[path] = r
	}
	r.Count++
	r.Step = step
	if start > 0 {
		r.Start = start
	}
	if end > 0 {
		r.End = end
	}
}

// RecordSearch notes a code search.
func (s *State) RecordSearch(pattern, path, glob string, matches, step int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.searches = append(s.searches, SearchRecord{
		Pattern: pattern, Path: path, Glob: glob, Matches: matches, Step: step,
	})
	if len(s.searches) > 50 {
		s.searches = s.searches[len(s.searches)-50:]
	}
}

// RecordList notes a directory listing.
func (s *State) RecordList(path string, entries, step int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listed = append(s.listed, ListRecord{Path: path, Entries: entries, Step: step})
	if len(s.listed) > 30 {
		s.listed = s.listed[len(s.listed)-30:]
	}
}

// RecordEdit notes a successful file mutation.
func (s *State) RecordEdit(path, tool string, additions, deletions, step int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.editedFiles[path]++
	s.editRecords = append(s.editRecords, EditRecord{
		Path: path, Tool: tool, Additions: additions, Deletions: deletions,
		Step: step, At: time.Now(),
	})
	s.lastEditStep = step
	s.actionSeq++
	s.lastEditSeq = s.actionSeq
}

// RecordCommand notes an executed command. Test detection is supplied by the
// caller so the tools package stays independent from the analyzer.
func (s *State) RecordCommand(cmd string, exitCode int, timedOut, isTest bool, step int, dur time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := CommandRecord{
		Command: cmd, ExitCode: exitCode, TimedOut: timedOut, IsTest: isTest,
		Duration: dur, Step: step, At: time.Now(), Summary: commandSummary(cmd),
	}
	s.commands = append(s.commands, rec)
	if len(s.commands) > 100 {
		s.commands = s.commands[len(s.commands)-100:]
	}
	if isTest {
		s.lastTestStep = step
		s.lastTestExit = exitCode
		s.lastTestCommand = cmd
		s.lastTestTimedOut = timedOut
		s.verificationRuns++
		s.actionSeq++
		s.lastTestSeq = s.actionSeq
		if exitCode != 0 || timedOut {
			s.failedTests++
			s.consecutiveFailed++
		} else {
			s.consecutiveFailed = 0
		}
	}
}

func commandSummary(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if len(cmd) > 120 {
		return cmd[:117] + "..."
	}
	return cmd
}

// MarkSubmitted marks the run as finished successfully.
func (s *State) MarkSubmitted(summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submitted = true
	s.submitSummary = strings.TrimSpace(summary)
}

// Submitted reports whether submit was called.
func (s *State) Submitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.submitted
}

// SubmitSummary returns the summary supplied at submission.
func (s *State) SubmitSummary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.submitSummary
}

// LastEditStep returns the step of the most recent edit (0 if none).
func (s *State) LastEditStep() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEditStep
}

// LastTestStep returns the step of the most recent test command.
func (s *State) LastTestStep() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTestStep
}

// VerifiedAfterLastEdit reports whether a successful test ran after the last
// edit. This is the invariant enforced by the verification gate.
func (s *State) VerifiedAfterLastEdit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEditSeq > 0 && s.lastTestSeq > s.lastEditSeq && s.lastTestExit == 0 && !s.lastTestTimedOut
}

// NeedsVerification reports whether there are unverified edits.
func (s *State) NeedsVerification() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.editRecords) > 0 && !(s.lastTestSeq > s.lastEditSeq && s.lastTestExit == 0 && !s.lastTestTimedOut)
}

// HasEdits reports whether any edit occurred.
func (s *State) HasEdits() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.editRecords) > 0
}

// EditPaths returns edited paths and counts sorted by path.
func (s *State) EditPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.editedFiles))
	for p := range s.editedFiles {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ReadPaths returns read paths sorted by path.
func (s *State) ReadPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.readFiles))
	for p := range s.readFiles {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ReadCount returns how many times path was read.
func (s *State) ReadCount(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.readFiles[path]; ok {
		return r.Count
	}
	return 0
}

// WasEditedSinceRead reports whether path was edited at or after its last read.
func (s *State) WasEditedSinceRead(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.readFiles[path]
	if !ok {
		return false
	}
	for _, e := range s.editRecords {
		if e.Path == path && e.Step >= r.Step {
			return true
		}
	}
	return false
}

// LastTest returns the last test record if any.
func (s *State) LastTest() (CommandRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.commands) - 1; i >= 0; i-- {
		if s.commands[i].IsTest {
			return s.commands[i], true
		}
	}
	return CommandRecord{}, false
}

// Snapshot is a read-only copy of state for context assembly and reporting.
type Snapshot struct {
	RunID            string
	InstanceID       string
	Task             string
	Phase            string
	Step             int
	Plan             []PlanItem
	Notes            []string
	Reads            []ReadRecord
	Edits            []EditRecord
	Commands         []CommandRecord
	Searches         []SearchRecord
	Listed           []ListRecord
	LastEditStep     int
	LastTestStep     int
	LastTestExit     int
	LastTestCommand  string
	LastTestTimedOut bool
	VerificationRuns int
	FailedTests      int
	Submitted        bool
	SubmitSummary    string
	StartedAt        time.Time
}

// Snapshot returns a consistent copy of the state.
func (s *State) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{
		RunID:            s.RunID,
		InstanceID:       s.InstanceID,
		Task:             s.Task,
		Phase:            s.Phase,
		Step:             s.Step,
		Notes:            append([]string(nil), s.Notes...),
		LastEditStep:     s.lastEditStep,
		LastTestStep:     s.lastTestStep,
		LastTestExit:     s.lastTestExit,
		LastTestCommand:  s.lastTestCommand,
		LastTestTimedOut: s.lastTestTimedOut,
		VerificationRuns: s.verificationRuns,
		FailedTests:      s.failedTests,
		Submitted:        s.submitted,
		SubmitSummary:    s.submitSummary,
		StartedAt:        s.startedAt,
	}
	snap.Plan = append(snap.Plan, s.Plan...)
	for _, r := range s.readFiles {
		snap.Reads = append(snap.Reads, *r)
	}
	sort.Slice(snap.Reads, func(i, j int) bool { return snap.Reads[i].Path < snap.Reads[j].Path })
	snap.Edits = append(snap.Edits, s.editRecords...)
	snap.Commands = append(snap.Commands, s.commands...)
	snap.Searches = append(snap.Searches, s.searches...)
	snap.Listed = append(snap.Listed, s.listed...)
	return snap
}

// KnowledgeDigest renders a compact, bounded description of everything the
// agent has learned so far. This is the "key information retention" layer: it
// survives context compression and prevents repeated exploration.
func (s Snapshot) KnowledgeDigest(maxFiles, maxCommands int) string {
	var b strings.Builder
	if len(s.Reads) > 0 {
		b.WriteString("Files already read (do not re-read unless the file changed or its content was compressed out of the context):\n")
		limit := min(len(s.Reads), maxFiles)
		for i := 0; i < limit; i++ {
			r := s.Reads[i]
			rangeTxt := ""
			if r.Start > 0 || r.End > 0 {
				rangeTxt = fmt.Sprintf(" lines %d-%d", r.Start, r.End)
			}
			b.WriteString(fmt.Sprintf("- %s%s (read %dx)\n", r.Path, rangeTxt, r.Count))
		}
		if len(s.Reads) > limit {
			b.WriteString(fmt.Sprintf("- ... and %d more files\n", len(s.Reads)-limit))
		}
	}
	if len(s.Edits) > 0 {
		b.WriteString("Files modified:\n")
		counts := map[string]int{}
		for _, e := range s.Edits {
			counts[e.Path]++
		}
		paths := make([]string, 0, len(counts))
		for p := range counts {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			b.WriteString(fmt.Sprintf("- %s (%d edit(s))\n", p, counts[p]))
		}
	}
	if len(s.Commands) > 0 {
		b.WriteString("Commands already executed:\n")
		start := max(0, len(s.Commands)-maxCommands)
		for _, c := range s.Commands[start:] {
			status := "exit=0"
			if c.TimedOut {
				status = "TIMEOUT"
			} else if c.ExitCode != 0 {
				status = fmt.Sprintf("exit=%d", c.ExitCode)
			}
			tag := ""
			if c.IsTest {
				tag = " [test]"
			}
			b.WriteString(fmt.Sprintf("- `%s`%s -> %s (step %d)\n", c.Summary, tag, status, c.Step))
		}
	}
	if len(s.Searches) > 0 {
		b.WriteString("Searches already performed: ")
		start := max(0, len(s.Searches)-8)
		parts := make([]string, 0, len(s.Searches)-start)
		for _, q := range s.Searches[start:] {
			scope := q.Path
			if scope == "" {
				scope = "."
			}
			parts = append(parts, fmt.Sprintf("%q in %s (%d hits)", q.Pattern, scope, q.Matches))
		}
		b.WriteString(strings.Join(parts, "; "))
		b.WriteString("\n")
	}
	if len(s.Listed) > 0 {
		b.WriteString("Directories already listed: ")
		start := max(0, len(s.Listed)-8)
		parts := make([]string, 0, len(s.Listed)-start)
		for _, l := range s.Listed[start:] {
			parts = append(parts, fmt.Sprintf("%s (%d entries)", l.Path, l.Entries))
		}
		b.WriteString(strings.Join(parts, "; "))
		b.WriteString("\n")
	}
	if len(s.Plan) > 0 {
		b.WriteString("Current plan:\n")
		for _, p := range s.Plan {
			b.WriteString(fmt.Sprintf("- [%s] %s\n", p.Status, p.Description))
		}
	}
	if len(s.Notes) > 0 {
		b.WriteString("Notes:\n")
		for _, n := range s.Notes {
			b.WriteString("- " + n + "\n")
		}
	}
	if s.LastTestStep > 0 {
		status := "passed"
		if s.LastTestTimedOut {
			status = "timed out"
		} else if s.LastTestExit != 0 {
			status = fmt.Sprintf("failed (exit=%d)", s.LastTestExit)
		}
		b.WriteString(fmt.Sprintf("Last test: `%s` %s at step %d. ", s.LastTestCommand, status, s.LastTestStep))
		if s.LastEditStep > s.LastTestStep {
			b.WriteString("WARNING: the last edit is NOT verified by a test run.")
		} else if s.LastTestExit != 0 {
			b.WriteString("Tests are currently failing.")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// SummaryLine returns a one-line progress summary for logs.
func (s Snapshot) SummaryLine() string {
	return fmt.Sprintf("step=%d phase=%s reads=%d edits=%d cmds=%d tests=%d",
		s.Step, s.Phase, len(s.Reads), len(s.Edits), len(s.Commands), s.VerificationRuns)
}
