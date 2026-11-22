package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// EvalOptions configures the official SWE-bench evaluation harness.
type EvalOptions struct {
	PredictionsPath string
	DatasetName     string
	RunID           string
	Namespace       string
	Python          string
	MaxWorkers      int
	ExtraArgs       []string
	DryRun          bool
	Stdout          io.Writer
	Stderr          io.Writer
}

// BuildEvalArgs returns the argv passed to python, excluding the executable.
func BuildEvalArgs(opt EvalOptions) []string {
	if opt.DatasetName == "" {
		opt.DatasetName = "princeton-nlp/SWE-bench_Verified"
	}
	if opt.RunID == "" {
		opt.RunID = "goc"
	}
	if opt.MaxWorkers <= 0 {
		opt.MaxWorkers = 4
	}
	args := []string{
		"-m", "swebench.harness.run_evaluation",
		"--dataset_name", opt.DatasetName,
		"--predictions_path", opt.PredictionsPath,
		"--max_workers", fmt.Sprintf("%d", opt.MaxWorkers),
		"--run_id", opt.RunID,
	}
	if opt.Namespace != "" {
		args = append(args, "--namespace", opt.Namespace)
	}
	args = append(args, opt.ExtraArgs...)
	return args
}

// RunEval invokes the official harness. It requires the `swebench` Python
// package and a working Docker daemon (the harness builds/uses instance images).
func RunEval(ctx context.Context, opt EvalOptions) error {
	if _, err := os.Stat(opt.PredictionsPath); err != nil {
		return fmt.Errorf("predictions file %s: %w", opt.PredictionsPath, err)
	}
	n, err := ValidatePredictions(opt.PredictionsPath)
	if err != nil {
		return err
	}
	python := opt.Python
	if python == "" {
		python = "python"
	}
	if _, err := exec.LookPath(python); err != nil {
		return fmt.Errorf("python executable %q not found: install the harness with `pip install swebench` and pass --python", python)
	}
	args := BuildEvalArgs(opt)
	if opt.DryRun {
		fmt.Fprintf(writerOr(opt.Stdout), "would run: %s %s\n", python, strings.Join(quoteArgs(args), " "))
		fmt.Fprintf(writerOr(opt.Stdout), "predictions: %d valid record(s)\n", n)
		return nil
	}
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.Stdout = writerOr(opt.Stdout)
	cmd.Stderr = writerOr(opt.Stderr)
	cmd.Env = os.Environ()
	fmt.Fprintf(cmd.Stdout, "running official SWE-bench harness with %d prediction(s)...\n", n)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("swebench evaluation failed: %w", err)
	}
	return nil
}

func writerOr(w io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return os.Stdout
}

func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			out[i] = fmt.Sprintf("%q", a)
		} else {
			out[i] = a
		}
	}
	return out
}

// EvalInstance is one parsed report.
type EvalInstance struct {
	InstanceID   string
	Resolved     bool
	PatchApplied bool
	PatchExists  bool
	ReportPath   string
}

// EvalReport aggregates official harness reports.
type EvalReport struct {
	Instances  []EvalInstance
	Resolved   int
	Unresolved int
}

// ResolvedRate is resolved / total.
func (r EvalReport) ResolvedRate() float64 {
	if len(r.Instances) == 0 {
		return 0
	}
	return float64(r.Resolved) / float64(len(r.Instances)) * 100
}

// ParseEvalReports scans a logs directory for the official harness's
// per-instance report.json files.
func ParseEvalReports(logsDir string) (*EvalReport, error) {
	report := &EvalReport{}
	seen := map[string]bool{}
	err := filepath.Walk(logsDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() || info.Name() != "report.json" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil
		}
		instanceID := filepath.Base(filepath.Dir(p))
		entry := extractReportEntry(raw, instanceID)
		if entry == nil {
			return nil
		}
		id := entry.instanceID
		if id == "" {
			id = instanceID
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		report.Instances = append(report.Instances, EvalInstance{
			InstanceID:   id,
			Resolved:     entry.resolved,
			PatchApplied: entry.patchApplied,
			PatchExists:  entry.patchExists,
			ReportPath:   p,
		})
		if entry.resolved {
			report.Resolved++
		} else {
			report.Unresolved++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(report.Instances, func(i, j int) bool {
		return report.Instances[i].InstanceID < report.Instances[j].InstanceID
	})
	return report, nil
}

type reportEntry struct {
	instanceID   string
	resolved     bool
	patchApplied bool
	patchExists  bool
}

func extractReportEntry(raw map[string]any, fallbackID string) *reportEntry {
	// Shape 1: {"instance_id": {...report...}}
	if nested, ok := raw[fallbackID].(map[string]any); ok {
		return entryFromMap(nested, fallbackID)
	}
	// Shape 2: the report object itself.
	if _, ok := raw["resolved"]; ok {
		return entryFromMap(raw, fallbackID)
	}
	// Shape 3: any single nested object with resolved.
	for key, v := range raw {
		if m, ok := v.(map[string]any); ok {
			if _, has := m["resolved"]; has {
				id, _ := m["instance_id"].(string)
				if id == "" {
					id = key
				}
				return entryFromMap(m, id)
			}
		}
	}
	return nil
}

func entryFromMap(m map[string]any, id string) *reportEntry {
	e := &reportEntry{instanceID: id}
	if v, ok := m["instance_id"].(string); ok && v != "" {
		e.instanceID = v
	}
	e.resolved, _ = m["resolved"].(bool)
	e.patchApplied, _ = m["patch_successfully_applied"].(bool)
	e.patchExists, _ = m["patch_exists"].(bool)
	return e
}

// WriteEvalReport writes a Markdown summary of parsed official reports.
func WriteEvalReport(path string, report *EvalReport) error {
	var b strings.Builder
	b.WriteString("# SWE-bench evaluation report\n\n")
	b.WriteString(fmt.Sprintf("- Instances: %d\n- Resolved: %d\n- Unresolved: %d\n- Resolved rate: %.2f%%\n\n",
		len(report.Instances), report.Resolved, report.Unresolved, report.ResolvedRate()))
	b.WriteString("| Instance | Resolved | Patch applied |\n|---|---|---|\n")
	for _, inst := range report.Instances {
		b.WriteString(fmt.Sprintf("| %s | %t | %t |\n", inst.InstanceID, inst.Resolved, inst.PatchApplied))
	}
	if path == "" {
		fmt.Print(b.String())
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
