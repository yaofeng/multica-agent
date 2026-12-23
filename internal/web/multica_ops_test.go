package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSnapshotOperationPreservesEmptyStepsArray(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	m := &OperationManager{
		now:        func() time.Time { return now },
		operations: make(map[string]*Operation),
	}
	m.operations["op-empty-steps"] = &Operation{
		ID:        "op-empty-steps",
		Kind:      "login",
		Status:    "running",
		Steps:     []OperationStep{},
		CreatedAt: now.UTC().Format(time.RFC3339Nano),
		UpdatedAt: now.UTC().Format(time.RFC3339Nano),
		SessionID: "session-test",
	}
	snapshot, ok := m.snapshotOperation("op-empty-steps", "session-test")
	if !ok {
		t.Fatal("snapshotOperation did not find operation")
	}
	if snapshot.Steps == nil || len(snapshot.Steps) != 0 {
		t.Fatalf("snapshot steps = %#v, want non-nil empty slice", snapshot.Steps)
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"steps":[]`) || strings.Contains(string(payload), `"steps":null`) {
		t.Fatalf("snapshot JSON = %s, want empty steps array", payload)
	}
}
