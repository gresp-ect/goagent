package trajectory

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Metrics summarizes one run.
type Metrics struct {
	RunID      string
	TracePath  string
	InstanceID string
	Model      string
	Policy     string

	Steps           int
	LLMCalls        int
	ToolCalls       int
	ToolCallsByName map[string]int
	Compressions    int
	Nudges          int

	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	TotalTokens     int

	ReadCalls        int
	UniqueReads      int
	DuplicateReads   int
	SearchCalls      int
	EmptySearches    int
	RepeatedSearches int
	ListCalls        int

	Commands       int
	FailedCommands int
	Edits          int
	TestRuns       int
	FailedTestRuns int

	FirstEditStep int
	LastEditStep  int
	LastTestStep  int

	Submitted             bool
	VerifiedAfterLastEdit bool
	TestAfterLastEdit     bool
	MaxStepsHit           bool
	PatchBytes            int
	DurationMS            int64

	InvalidExploration  []string
	VerificationDefects []string
}

// Analyze derives metrics from a trace.
func Analyze(trace RunTrace) Metrics {
	m := Metrics{
		TracePath:       trace.Path,
		ToolCallsByName: map[string]int{},
	}
	start, _ := FindRunStart(trace.Events)
	m.RunID = start.RunID
	if v := str(start.Data, "instance_id"); v != "" {
		m.InstanceID = v
	}
	m.Model = str(start.Data, "model")
	m.Policy = str(start.Data, "policy")
	maxSteps := int(num(start.Data, "max_steps"))

	readCount := map[string]int{}
	readStep := map[string]int{}
	editStep := map[string]int{}
	searchSeen := map[string]int{}
	cmdSeen := map[string]int{}
	uniqueFiles := map[string]bool{}

	lastTestExit := 0
	lastTestTimedOut := false
	actionSeq := 0
	lastEditSeq := 0
	lastTestSeq := 0

	for _, ev := range trace.Events {
		switch ev.Type {
		case EventLLMResponse:
			m.LLMCalls++
			usage, _ := ev.Data["usage"].(map[string]any)
			m.InputTokens += int(num(usage, "input_tokens"))
			m.OutputTokens += int(num(usage, "output_tokens"))
			m.CacheReadTokens += int(num(usage, "cache_read_tokens"))
		case EventToolCall:
			m.ToolCalls++
			name := str(ev.Data, "name")
			if name != "" {
				m.ToolCallsByName[name]++
			}
		case EventToolResult:
			name := str(ev.Data, "name")
			isErr := boolVal(ev.Data, "is_error")
			switch name {
			case "read_file":
				m.ReadCalls++
				if !isErr {
					path := str(ev.Data, "path")
					key := path + "|" + str(ev.Data, "range")
					readCount[key]++
					if readCount[key] > 1 && editStep[path] < readStep[key] {
						m.DuplicateReads++
					}
					readStep[key] = ev.Step
					uniqueFiles[path] = true
				}
			case "search_code":
				m.SearchCalls++
				matches := int(num(ev.Data, "matches"))
				if matches == 0 {
					m.EmptySearches++
				}
				key := str(ev.Data, "pattern") + "|" + str(ev.Data, "glob") + "|" + str(ev.Data, "path")
				searchSeen[key]++
				if searchSeen[key] == 2 {
					m.RepeatedSearches++
				}
			case "list_dir":
				m.ListCalls++
			case "run_command":
				m.Commands++
				if isErr || int(num(ev.Data, "exit_code")) != 0 || boolVal(ev.Data, "timed_out") {
					m.FailedCommands++
				}
				if boolVal(ev.Data, "is_test") {
					m.TestRuns++
					m.LastTestStep = ev.Step
					lastTestExit = int(num(ev.Data, "exit_code"))
					lastTestTimedOut = boolVal(ev.Data, "timed_out")
					actionSeq++
					lastTestSeq = actionSeq
					if lastTestExit != 0 || lastTestTimedOut {
						m.FailedTestRuns++
					}
				}
				cmd := str(ev.Data, "command")
				if cmd != "" {
					cmdSeen[cmd]++
				}
			case "edit_file", "apply_patch", "write_file":
				if !isErr {
					m.Edits++
					if m.FirstEditStep == 0 {
						m.FirstEditStep = ev.Step
					}
					m.LastEditStep = ev.Step
					actionSeq++
					lastEditSeq = actionSeq
					path := str(ev.Data, "path")
					if path != "" {
						editStep[path] = ev.Step
					}
					if paths, ok := ev.Data["paths"].([]any); ok {
						for _, p := range paths {
							if ps, ok := p.(string); ok {
								editStep[ps] = ev.Step
							}
						}
					}
				}
			case "submit":
				if !isErr {
					m.Submitted = true
				}
			}
		case EventCompression:
			m.Compressions++
		case EventNudge:
			m.Nudges++
		case EventRunEnd:
			m.Steps = int(num(ev.Data, "steps"))
			m.PatchBytes = int(num(ev.Data, "patch_bytes"))
			m.DurationMS = int64(num(ev.Data, "duration_ms"))
			if v, ok := ev.Data["submitted"].(bool); ok {
				m.Submitted = v
			}
			m.MaxStepsHit = str(ev.Data, "stop_reason") == "max_steps"
			if usage, ok := ev.Data["usage"].(map[string]any); ok {
				if m.InputTokens == 0 {
					m.InputTokens = int(num(usage, "input_tokens"))
				}
				if m.OutputTokens == 0 {
					m.OutputTokens = int(num(usage, "output_tokens"))
				}
			}
		}
	}
	if m.Steps == 0 {
		for _, ev := range trace.Events {
			if ev.Step > m.Steps {
				m.Steps = ev.Step
			}
		}
	}
	m.UniqueReads = len(uniqueFiles)
	m.TotalTokens = m.InputTokens + m.OutputTokens
	m.TestAfterLastEdit = m.Edits > 0 && lastTestSeq > lastEditSeq
	m.VerifiedAfterLastEdit = m.TestAfterLastEdit && lastTestExit == 0 && !lastTestTimedOut

	if maxSteps > 0 && m.Steps >= maxSteps && !m.Submitted {
		m.MaxStepsHit = true
	}
	m.InvalidExploration = detectInvalidExploration(trace.Events, m, searchSeen, cmdSeen)
	m.VerificationDefects = detectVerificationDefects(m)
	return m
}

func detectInvalidExploration(events []Event, m Metrics, searchSeen, cmdSeen map[string]int) []string {
	var out []string
	if m.DuplicateReads > 0 {
		out = append(out, fmt.Sprintf("re-read files %d time(s) without an intervening edit", m.DuplicateReads))
	}
	if m.RepeatedSearches > 0 {
		out = append(out, fmt.Sprintf("repeated %d identical code search(es)", m.RepeatedSearches))
	}
	if m.ListCalls > 5 && m.Edits == 0 {
		out = append(out, fmt.Sprintf("%d directory listings before any edit", m.ListCalls))
	}
	if m.Edits > 0 && m.FirstEditStep > 8 {
		out = append(out, fmt.Sprintf("first edit only at step %d (prolonged exploration)", m.FirstEditStep))
	}
	if m.Edits == 0 && m.Steps > 0 {
		out = append(out, "no edit was produced")
	}
	if m.EmptySearches >= 3 {
		out = append(out, fmt.Sprintf("%d searches returned no matches", m.EmptySearches))
	}
	for cmd, n := range cmdSeen {
		if n < 2 {
			continue
		}
		failed := 0
		for _, ev := range events {
			if ev.Type == EventToolResult && str(ev.Data, "name") == "run_command" && str(ev.Data, "command") == cmd && int(num(ev.Data, "exit_code")) != 0 {
				failed++
			}
		}
		if failed >= 2 {
			out = append(out, fmt.Sprintf("command failed %d times: %s", failed, truncate(cmd, 80)))
		}
	}
	sort.Strings(out)
	return out
}

func detectVerificationDefects(m Metrics) []string {
	var out []string
	if m.Edits > 0 && m.TestRuns == 0 {
		out = append(out, "edits were made but no test command was ever run")
	} else if m.Edits > 0 && !m.TestAfterLastEdit {
		out = append(out, "no test run after the final edit")
	}
	if m.Edits > 0 && m.TestAfterLastEdit && !m.VerifiedAfterLastEdit {
		out = append(out, "run ended with failing tests")
	}
	if m.Submitted && m.Edits > 0 && !m.VerifiedAfterLastEdit {
		out = append(out, "submitted without a passing verification run after the last edit")
	}
	if m.MaxStepsHit {
		out = append(out, "step budget exhausted before completion")
	}
	return out
}

// Aggregate summarizes a set of runs.
type Aggregate struct {
	Runs int

	TotalSteps       int
	MeanSteps        float64
	TotalInput       int
	TotalOutput      int
	TotalTokens      int
	MeanInput        float64
	MeanOutput       float64
	MeanTokens       float64
	MeanLLMCalls     float64
	MeanToolCalls    float64
	MeanDurationMS   float64
	MeanCompressions float64
	MeanNudges       float64

	DuplicateReads         int
	EmptySearches          int
	RepeatedSearches       int
	InvalidExplorationRuns int
	VerificationDefectRuns int
	RunsWithEdits          int
	SubmittedRuns          int
	VerifiedRuns           int
}

// AggregateMetrics computes aggregate statistics.
func AggregateMetrics(items []Metrics) Aggregate {
	a := Aggregate{Runs: len(items)}
	if len(items) == 0 {
		return a
	}
	for _, m := range items {
		a.TotalSteps += m.Steps
		a.TotalInput += m.InputTokens
		a.TotalOutput += m.OutputTokens
		a.TotalTokens += m.TotalTokens
		a.DuplicateReads += m.DuplicateReads
		a.EmptySearches += m.EmptySearches
		a.RepeatedSearches += m.RepeatedSearches
		if len(m.InvalidExploration) > 0 {
			a.InvalidExplorationRuns++
		}
		if len(m.VerificationDefects) > 0 {
			a.VerificationDefectRuns++
		}
		if m.Edits > 0 {
			a.RunsWithEdits++
		}
		if m.Submitted {
			a.SubmittedRuns++
		}
		if m.VerifiedAfterLastEdit {
			a.VerifiedRuns++
		}
		a.MeanLLMCalls += float64(m.LLMCalls)
		a.MeanToolCalls += float64(m.ToolCalls)
		a.MeanDurationMS += float64(m.DurationMS)
		a.MeanCompressions += float64(m.Compressions)
		a.MeanNudges += float64(m.Nudges)
	}
	n := float64(a.Runs)
	a.MeanSteps = float64(a.TotalSteps) / n
	a.MeanInput = float64(a.TotalInput) / n
	a.MeanOutput = float64(a.TotalOutput) / n
	a.MeanTokens = float64(a.TotalTokens) / n
	a.MeanLLMCalls /= n
	a.MeanToolCalls /= n
	a.MeanDurationMS /= n
	a.MeanCompressions /= n
	a.MeanNudges /= n
	return a
}

// Comparison is an A/B delta between two policies.
type Comparison struct {
	Baseline         Aggregate
	Optimized        Aggregate
	StepDeltaPct     float64
	TokenDeltaPct    float64
	InputDeltaPct    float64
	ToolCallDeltaPct float64
	DurationDeltaPct float64
}

// Compare computes relative reductions (positive = optimized is smaller).
func Compare(baseline, optimized Aggregate) Comparison {
	c := Comparison{Baseline: baseline, Optimized: optimized}
	c.StepDeltaPct = pct(baseline.MeanSteps, optimized.MeanSteps)
	c.TokenDeltaPct = pct(baseline.MeanTokens, optimized.MeanTokens)
	c.InputDeltaPct = pct(baseline.MeanInput, optimized.MeanInput)
	c.ToolCallDeltaPct = pct(baseline.MeanToolCalls, optimized.MeanToolCalls)
	c.DurationDeltaPct = pct(baseline.MeanDurationMS, optimized.MeanDurationMS)
	return c
}

func pct(base, opt float64) float64 {
	if base <= 0 {
		return 0
	}
	return (base - opt) / base * 100
}

// Report renders a Markdown report for a set of runs, grouped by policy.
func Report(traces []RunTrace) string {
	var metrics []Metrics
	for _, t := range traces {
		metrics = append(metrics, Analyze(t))
	}
	var b strings.Builder
	b.WriteString("# Go Code trajectory report\n\n")
	b.WriteString(fmt.Sprintf("Generated: %s\n\n", time.Now().Format(time.RFC3339)))
	b.WriteString("## Per-run metrics\n\n")
	b.WriteString("| Run | Policy | Steps | Tokens (in/out) | Tools | Reads (dup) | Tests (fail) | Edits | Submitted | Verified | Invalid exploration | Verification defects |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---|---|---|---|\n")
	for _, m := range metrics {
		b.WriteString(fmt.Sprintf("| %s | %s | %d | %d/%d | %d | %d (%d) | %d (%d) | %d | %t | %t | %d | %d |\n",
			shortRun(m), m.Policy, m.Steps, m.InputTokens, m.OutputTokens, m.ToolCalls,
			m.UniqueReads, m.DuplicateReads, m.TestRuns, m.FailedTestRuns, m.Edits,
			m.Submitted, m.VerifiedAfterLastEdit, len(m.InvalidExploration), len(m.VerificationDefects)))
	}
	byPolicy := map[string][]Metrics{}
	for _, m := range metrics {
		p := m.Policy
		if p == "" {
			p = "(default)"
		}
		byPolicy[p] = append(byPolicy[p], m)
	}
	policies := make([]string, 0, len(byPolicy))
	for p := range byPolicy {
		policies = append(policies, p)
	}
	sort.Strings(policies)
	b.WriteString("\n## Aggregate by policy\n\n")
	b.WriteString("| Policy | Runs | Mean steps | Mean tokens | Mean tool calls | Invalid exploration runs | Verification defect runs | Submitted | Verified |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, p := range policies {
		a := AggregateMetrics(byPolicy[p])
		b.WriteString(fmt.Sprintf("| %s | %d | %.1f | %.0f | %.1f | %d | %d | %d | %d |\n",
			p, a.Runs, a.MeanSteps, a.MeanTokens, a.MeanToolCalls, a.InvalidExplorationRuns, a.VerificationDefectRuns, a.SubmittedRuns, a.VerifiedRuns))
	}
	if base, ok := byPolicy["baseline"]; ok {
		if opt, ok2 := byPolicy["optimized"]; ok2 {
			cmp := Compare(AggregateMetrics(base), AggregateMetrics(opt))
			b.WriteString("\n## Baseline vs optimized\n\n")
			b.WriteString(fmt.Sprintf("- Mean steps: %.1f → %.1f (%.1f%% reduction)\n", cmp.Baseline.MeanSteps, cmp.Optimized.MeanSteps, cmp.StepDeltaPct))
			b.WriteString(fmt.Sprintf("- Mean tokens: %.0f → %.0f (%.1f%% reduction)\n", cmp.Baseline.MeanTokens, cmp.Optimized.MeanTokens, cmp.TokenDeltaPct))
			b.WriteString(fmt.Sprintf("- Mean input tokens: %.0f → %.0f (%.1f%% reduction)\n", cmp.Baseline.MeanInput, cmp.Optimized.MeanInput, cmp.InputDeltaPct))
			b.WriteString(fmt.Sprintf("- Mean tool calls: %.1f → %.1f (%.1f%% reduction)\n", cmp.Baseline.MeanToolCalls, cmp.Optimized.MeanToolCalls, cmp.ToolCallDeltaPct))
			b.WriteString(fmt.Sprintf("- Mean duration: %.0f ms → %.0f ms (%.1f%% reduction)\n", cmp.Baseline.MeanDurationMS, cmp.Optimized.MeanDurationMS, cmp.DurationDeltaPct))
		}
	}
	b.WriteString("\n## Findings\n\n")
	for _, m := range metrics {
		if len(m.InvalidExploration) == 0 && len(m.VerificationDefects) == 0 {
			continue
		}
		b.WriteString(fmt.Sprintf("### %s (%s)\n\n", shortRun(m), m.Policy))
		for _, item := range m.InvalidExploration {
			b.WriteString("- **invalid exploration:** " + item + "\n")
		}
		for _, item := range m.VerificationDefects {
			b.WriteString("- **verification defect:** " + item + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// WriteReport writes the Markdown report to path.
func WriteReport(path string, traces []RunTrace) error {
	report := Report(traces)
	if path == "" {
		fmt.Print(report)
		return nil
	}
	if err := os.MkdirAll(dirOf(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(report), 0o644)
}

func shortRun(m Metrics) string {
	if m.InstanceID != "" {
		return m.InstanceID
	}
	if m.RunID != "" {
		return m.RunID
	}
	return strings.TrimSuffix(baseName(m.TracePath), ".jsonl")
}

func baseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func dirOf(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return "."
}

func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func num(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case float64:
		return v
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

func boolVal(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
