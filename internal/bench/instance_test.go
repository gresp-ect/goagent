package bench

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadInstancesShapes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "instances.jsonl")
	lines := `{"instance_id":"a__a-1","repo":"a/a","base_commit":"abc","problem_statement":"fix","FAIL_TO_PASS":["t1","t2"],"PASS_TO_PASS":[]}
{"instance_id":"b__b-2","repo":"b/b","base_commit":"def","problem_statement":"fix","FAIL_TO_PASS":"[\"t3\"]","PASS_TO_PASS":"[]"}
`
	if err := os.WriteFile(path, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	instances, err := LoadInstances(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(instances) != 2 {
		t.Fatalf("got %d instances", len(instances))
	}
	if got := instances[0].FAILToPass; len(got) != 2 || got[0] != "t1" {
		t.Fatalf("array FAIL_TO_PASS parsed as %v", got)
	}
	if got := instances[1].FAILToPass; len(got) != 1 || got[0] != "t3" {
		t.Fatalf("string FAIL_TO_PASS parsed as %v", got)
	}
	if instances[0].TestHint() == "" {
		t.Fatal("expected a test hint")
	}
}

func TestFilterAndValidate(t *testing.T) {
	instances := []Instance{
		{InstanceID: "a", Repo: "r", BaseCommit: "c", ProblemStatement: "p"},
		{InstanceID: "b", Repo: "r", BaseCommit: "c", ProblemStatement: "p"},
		{InstanceID: "c", Repo: "r", BaseCommit: "c", ProblemStatement: "p"},
	}
	got := Filter(instances, []string{"a", "c"}, 0)
	if len(got) != 2 || got[0].InstanceID != "a" || got[1].InstanceID != "c" {
		t.Fatalf("filter result %+v", got)
	}
	if err := (Instance{}).Validate(); err == nil {
		t.Fatal("empty instance should be invalid")
	}
}

func TestValidatePredictions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.jsonl")
	content := `{"instance_id":"a","model_name_or_path":"m","model_patch":"diff"}
{"instance_id":"b","model_name_or_path":"m","model_patch":""}
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := ValidatePredictions(path)
	if err != nil || n != 2 {
		t.Fatalf("validate = %d, %v", n, err)
	}
	done, err := CompletedIDs(path)
	if err != nil || !done["a"] || !done["b"] {
		t.Fatalf("completed ids = %v, %v", done, err)
	}
}
