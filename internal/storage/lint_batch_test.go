package storage

import (
	"path/filepath"
	"testing"
)

func TestLintBatchPersistsWarningsAndDeduplicatesNotifications(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lint-batch.duckdb")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordNotification(&NotificationRecord{Source: "alert", DedupeKey: "lint:rule:span-a"}); err != nil {
		t.Fatal(err)
	}
	warnings := []*LintWarning{
		{SessionID: "session", TraceID: "trace-a", SpanID: "span-a", RuleID: "rule", Message: "first", Severity: "warning", CreatedAt: 1},
		{SessionID: "session", TraceID: "trace-b", SpanID: "span-b", RuleID: "rule", Message: "second", Severity: "warning", CreatedAt: 2},
		{SessionID: "session", TraceID: "trace-b", SpanID: "span-b", RuleID: "rule", Message: "second again", Severity: "warning", CreatedAt: 3},
		{SessionID: "session", TraceID: "trace-c", SpanID: "span-c", RuleID: "other", Message: "third", Severity: "info", CreatedAt: 4},
	}
	if err := db.InsertLintWarnings(warnings); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InsertLintWarnings(warnings[1:2]); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListLintWarnings("session")
	if err != nil || len(got) != 5 {
		t.Fatalf("persisted warnings = %d, err=%v; want 5", len(got), err)
	}
	items, total, err := db.ListNotifications("lint", 1, 30)
	if err != nil || total != 2 {
		t.Fatalf("lint notifications = %d, err=%v; want 2", total, err)
	}
	seen := make(map[string]bool)
	for _, item := range items {
		seen[item.DedupeKey] = true
	}
	if !seen["lint:rule:span-b"] || !seen["lint:other:span-c"] {
		t.Fatalf("unexpected notification keys: %v", seen)
	}
}
