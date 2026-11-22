package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Prediction is the official SWE-bench prediction record.
type Prediction struct {
	InstanceID      string `json:"instance_id"`
	ModelNameOrPath string `json:"model_name_or_path"`
	ModelPatch      string `json:"model_patch"`
}

// AppendPrediction appends one prediction as a JSON line.
func AppendPrediction(path string, p Prediction) error {
	if path == "" {
		return fmt.Errorf("predictions path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// LoadPredictions reads a predictions JSONL file.
func LoadPredictions(path string) ([]Prediction, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Prediction
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var p Prediction
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, p)
	}
	return out, scanner.Err()
}

// CompletedIDs returns instance ids already present in a predictions file.
func CompletedIDs(path string) (map[string]bool, error) {
	done := map[string]bool{}
	if path == "" {
		return done, nil
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return done, nil
		}
		return nil, err
	}
	preds, err := LoadPredictions(path)
	if err != nil {
		return nil, err
	}
	for _, p := range preds {
		done[p.InstanceID] = true
	}
	return done, nil
}

// ValidatePredictions checks that a predictions file is usable by the official
// harness: non-empty records with an instance id and string patch.
func ValidatePredictions(path string) (int, error) {
	preds, err := LoadPredictions(path)
	if err != nil {
		return 0, err
	}
	if len(preds) == 0 {
		return 0, fmt.Errorf("%s contains no predictions", path)
	}
	seen := map[string]bool{}
	for i, p := range preds {
		if strings.TrimSpace(p.InstanceID) == "" {
			return 0, fmt.Errorf("prediction %d: instance_id is empty", i+1)
		}
		if seen[p.InstanceID] {
			return 0, fmt.Errorf("prediction %d: duplicate instance_id %s", i+1, p.InstanceID)
		}
		seen[p.InstanceID] = true
		if strings.TrimSpace(p.ModelNameOrPath) == "" {
			return 0, fmt.Errorf("prediction %s: model_name_or_path is empty", p.InstanceID)
		}
	}
	return len(preds), nil
}
