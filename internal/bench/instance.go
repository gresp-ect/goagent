// Package bench integrates Go Code with the SWE-bench evaluation workflow:
// dataset loading, per-instance workspaces, prediction export in the official
// format, and invocation of the official evaluation harness.
package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Instance is one SWE-bench task.
type Instance struct {
	InstanceID             string     `json:"instance_id"`
	Repo                   string     `json:"repo"`
	BaseCommit             string     `json:"base_commit"`
	Version                string     `json:"version"`
	ProblemStatement       string     `json:"problem_statement"`
	HintsText              string     `json:"hints_text"`
	CreatedAt              string     `json:"created_at"`
	Patch                  string     `json:"patch"`
	TestPatch              string     `json:"test_patch"`
	FAILToPass             stringList `json:"FAIL_TO_PASS"`
	PASSToPass             stringList `json:"PASS_TO_PASS"`
	EnvironmentSetupCommit string     `json:"environment_setup_commit"`
	// Image is the prebuilt evaluation image named by the current SWE-bench
	// dataset (for example "swebench/sweb.eval.x86_64.django_1776_django-16082:latest").
	// Older exports omit it; the runner then falls back to benchmark.image_template.
	Image    string `json:"image"`
	EvalType string `json:"eval_type"`
}

// stringList accepts either a JSON array of strings or a JSON-encoded string
// containing an array (both shapes occur in exported datasets).
type stringList []string

func (s *stringList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var inner string
		if err := json.Unmarshal(data, &inner); err != nil {
			return err
		}
		inner = strings.TrimSpace(inner)
		if inner == "" {
			*s = nil
			return nil
		}
		var arr []string
		if err := json.Unmarshal([]byte(inner), &arr); err == nil {
			*s = arr
			return nil
		}
		*s = []string{inner}
		return nil
	}
	var arr []string
	if err := json.Unmarshal(data, &arr); err != nil {
		return err
	}
	*s = arr
	return nil
}

// LoadInstances reads a JSONL file or a JSON array of instances.
func LoadInstances(path string) ([]Instance, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %s: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, fmt.Errorf("dataset %s is empty", path)
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []Instance
		if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
			return nil, fmt.Errorf("parse dataset %s: %w", path, err)
		}
		return arr, nil
	}
	var out []Instance
	scanner := bufio.NewScanner(strings.NewReader(trimmed))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var inst Instance
		if err := json.Unmarshal([]byte(text), &inst); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, line, err)
		}
		out = append(out, inst)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Filter selects instances by id, preserving dataset order, and applies limit.
func Filter(instances []Instance, ids []string, limit int) []Instance {
	wanted := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			wanted[id] = true
		}
	}
	var out []Instance
	for _, inst := range instances {
		if len(wanted) > 0 && !wanted[inst.InstanceID] {
			continue
		}
		out = append(out, inst)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Validate checks that an instance has the fields the runner needs.
func (i Instance) Validate() error {
	if i.InstanceID == "" {
		return fmt.Errorf("instance_id is required")
	}
	if i.ProblemStatement == "" {
		return fmt.Errorf("%s: problem_statement is empty", i.InstanceID)
	}
	if i.Repo == "" {
		return fmt.Errorf("%s: repo is empty", i.InstanceID)
	}
	if i.BaseCommit == "" {
		return fmt.Errorf("%s: base_commit is empty", i.InstanceID)
	}
	return nil
}

// TestHint summarizes the target tests for the agent prompt. The test patch is
// applied by the official harness, not by the agent, so these names are hints
// about the affected area rather than commands the agent can always run.
func (i Instance) TestHint() string {
	if len(i.FAILToPass) == 0 {
		return ""
	}
	const maxShown = 6
	names := i.FAILToPass
	shown := names
	if len(shown) > maxShown {
		shown = shown[:maxShown]
	}
	hint := "Target tests from the issue metadata (the hidden test patch is applied at evaluation time): " + strings.Join(shown, ", ")
	if len(names) > maxShown {
		hint += fmt.Sprintf(" and %d more", len(names)-maxShown)
	}
	hint += ". Locate the affected module and run its existing tests after your edit."
	return hint
}

// ExtraContext returns optional hints for the agent prompt.
func (i Instance) ExtraContext() string {
	var parts []string
	if strings.TrimSpace(i.HintsText) != "" {
		parts = append(parts, "Hints:\n"+strings.TrimSpace(i.HintsText))
	}
	if i.Version != "" {
		parts = append(parts, "Repository version: "+i.Version)
	}
	return strings.Join(parts, "\n\n")
}
