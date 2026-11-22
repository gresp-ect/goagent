package session

import (
	"strings"
	"testing"
)

func TestVerificationUsesExecutionOrder(t *testing.T) {
	s := New("run", "inst", "task")
	s.SetStep(1)
	s.RecordEdit("a.go", "edit_file", 1, 1, s.StepValue())
	s.RecordCommand("go test ./...", 0, false, true, s.StepValue(), 0)
	if !s.VerifiedAfterLastEdit() {
		t.Fatal("a test executed after an edit in the same step must count as verification")
	}
	s.RecordEdit("a.go", "edit_file", 1, 1, s.StepValue())
	if s.VerifiedAfterLastEdit() {
		t.Fatal("a later edit must invalidate previous verification")
	}
	s.RecordCommand("go test ./...", 1, false, true, s.StepValue(), 0)
	if s.VerifiedAfterLastEdit() {
		t.Fatal("a failing test must not count as verification")
	}
	s.RecordCommand("go test ./...", 0, false, true, s.StepValue(), 0)
	if !s.VerifiedAfterLastEdit() {
		t.Fatal("a later passing test must restore verification")
	}
}

func TestKnowledgeDigest(t *testing.T) {
	s := New("run", "inst", "task")
	s.SetStep(2)
	s.RecordList(".", 12, 1)
	s.RecordRead("pkg/a.go", 1, 20, 2)
	s.RecordSearch("func Add", ".", "*.go", 3, 2)
	s.RecordEdit("pkg/a.go", "edit_file", 2, 1, 3)
	s.RecordCommand("go test ./...", 0, false, true, 4, 0)
	digest := s.Snapshot().KnowledgeDigest(10, 5)
	for _, want := range []string{"Files already read", "pkg/a.go", "Files modified", "Commands already executed", "go test", "Last test"} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q:\n%s", want, digest)
		}
	}
}
