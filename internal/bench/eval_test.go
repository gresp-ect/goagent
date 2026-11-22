package bench

import (
	"strings"
	"testing"
)

func TestBuildEvalArgs(t *testing.T) {
	args := BuildEvalArgs(EvalOptions{
		PredictionsPath: "/tmp/p.jsonl",
		RunID:           "run-1",
		Namespace:       "ns",
		MaxWorkers:      4,
		ExtraArgs:       []string{"--report_dir", "/tmp/reports"},
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"swebench.harness.run_evaluation",
		"--dataset_name SWE-bench/SWE-bench_Verified",
		"--predictions_path /tmp/p.jsonl",
		"--max_workers 4",
		"--run_id run-1",
		"--namespace ns",
		"--report_dir /tmp/reports",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q: %s", want, joined)
		}
	}
}

func TestExtractReportEntry(t *testing.T) {
	raw := map[string]any{
		"django__django-1": map[string]any{
			"resolved":                   true,
			"patch_successfully_applied": true,
			"patch_exists":               true,
		},
	}
	entry := extractReportEntry(raw, "django__django-1")
	if entry == nil || !entry.resolved || !entry.patchApplied || !entry.patchExists {
		t.Fatalf("unexpected entry: %+v", entry)
	}
}
