package storage

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestBatcherPendingDedupeConcurrentFlushInterleaving(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "dedupe-interleave.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const workers = 4
	const perWorker = 100
	var workerWG, flushWG sync.WaitGroup
	workerWG.Add(workers)
	flushWG.Add(1)

	// Concurrent timer-style flusher racing with appends.
	stopFlush := make(chan struct{})
	go func() {
		defer flushWG.Done()
		for {
			select {
			case <-stopFlush:
				return
			default:
				_ = db.batcher.flush(false)
			}
		}
	}()

	for w := range workers {
		go func(worker int) {
			defer workerWG.Done()
			for i := range perWorker {
				traceID := fmt.Sprintf("trace-%d", worker)
				spanID := fmt.Sprintf("span-%d-%d", worker, i)
				dedupeKey := fmt.Sprintf("lint:rule:%s", spanID)
				if err := db.batcher.AppendLintWarnings([]*LintWarning{{
					SpanID: spanID, TraceID: traceID, SessionID: "s",
					RuleID: "rule", Message: "m", Severity: "warning", CreatedAt: int64(i + 1),
				}}); err != nil {
					t.Errorf("AppendLintWarnings: %v", err)
					return
				}
				if err := db.batcher.AppendNotificationRecords([]*NotificationRecord{{
					ID: fmt.Sprintf("n-%d-%d", worker, i), Source: "lint", SourceID: spanID,
					Severity: "warning", Title: "t", DedupeKey: dedupeKey, CreatedAt: int64(i + 1),
				}}); err != nil {
					t.Errorf("AppendNotificationRecords: %v", err)
					return
				}
			}
		}(w)
	}

	workerWG.Wait()
	close(stopFlush)
	flushWG.Wait()

	if err := db.batcher.FlushTable("lint_warnings"); err != nil {
		t.Fatalf("FlushTable(lint_warnings): %v", err)
	}
	if err := db.batcher.FlushTable("notification_records"); err != nil {
		t.Fatalf("FlushTable(notification_records): %v", err)
	}
	for w := range workers {
		for i := range perWorker {
			spanID := fmt.Sprintf("span-%d-%d", w, i)
			if db.batcher.HasPendingLint(fmt.Sprintf("trace-%d", w), "rule", spanID) {
				t.Fatalf("stale pending lint after flush for %s", spanID)
			}
			if db.batcher.HasPendingNotification("lint:rule:" + spanID) {
				t.Fatalf("stale pending notification after flush for %s", spanID)
			}
		}
	}
	warnings, err := db.ListLintWarnings("s")
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != workers*perWorker {
		t.Fatalf("persisted warnings = %d, want %d", len(warnings), workers*perWorker)
	}
	_, total, err := db.ListNotifications("lint", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if total != workers*perWorker {
		t.Fatalf("persisted notifications = %d, want %d", total, workers*perWorker)
	}
}

func TestBatcherPendingDedupeClearsOnFailedAppendAndRetries(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "dedupe-retry.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed a pending key, then close the underlying appender so the next append
	// fails and triggers recreateLocked.
	if err := db.batcher.AppendLintWarnings([]*LintWarning{{
		SpanID: "span-ok", TraceID: "trace-1", SessionID: "s",
		RuleID: "rule", Message: "ok", Severity: "warning", CreatedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.batcher.AppendNotificationRecords([]*NotificationRecord{{
		ID: "n-ok", Source: "lint", SourceID: "span-ok",
		Severity: "warning", Title: "ok", DedupeKey: "lint:rule:span-ok", CreatedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}

	// Corrupt both appenders by closing their native handles while leaving the
	// tableAppender wrappers in place so AppendRow returns an error and
	// recreateLocked runs.
	db.batcher.mu.Lock()
	_ = db.batcher.apps["lint_warnings"].app.Close()
	_ = db.batcher.apps["notification_records"].app.Close()
	db.batcher.mu.Unlock()

	if err := db.batcher.AppendLintWarnings([]*LintWarning{{
		SpanID: "span-fail", TraceID: "trace-1", SessionID: "s",
		RuleID: "rule", Message: "fail", Severity: "warning", CreatedAt: 2,
	}}); err == nil {
		t.Fatal("expected AppendLintWarnings to fail on closed appender")
	}
	if db.batcher.HasPendingLint("trace-1", "rule", "span-fail") {
		t.Fatal("failed append left stale pending lint key")
	}
	if db.batcher.HasPendingLint("trace-1", "rule", "span-ok") {
		t.Fatal("recreated appender left stale pending lint key")
	}

	if err := db.batcher.AppendNotificationRecords([]*NotificationRecord{{
		ID: "n-fail", Source: "lint", SourceID: "span-fail",
		Severity: "warning", Title: "fail", DedupeKey: "lint:rule:span-fail", CreatedAt: 2,
	}}); err == nil {
		t.Fatal("expected AppendNotificationRecords to fail on closed appender")
	}
	if db.batcher.HasPendingNotification("lint:rule:span-fail") {
		t.Fatal("failed append left stale pending notification key")
	}
	if db.batcher.HasPendingNotification("lint:rule:span-ok") {
		t.Fatal("recreated appender left stale pending notification key")
	}

	// Retrying the previously failed items must succeed after appender recreation.
	if err := db.batcher.AppendLintWarnings([]*LintWarning{{
		SpanID: "span-fail", TraceID: "trace-1", SessionID: "s",
		RuleID: "rule", Message: "retry", Severity: "warning", CreatedAt: 3,
	}}); err != nil {
		t.Fatalf("retry AppendLintWarnings: %v", err)
	}
	if !db.batcher.HasPendingLint("trace-1", "rule", "span-fail") {
		t.Fatal("expected retried lint key to be pending before flush")
	}
	if err := db.batcher.AppendNotificationRecords([]*NotificationRecord{{
		ID: "n-fail", Source: "lint", SourceID: "span-fail",
		Severity: "warning", Title: "retry", DedupeKey: "lint:rule:span-fail", CreatedAt: 3,
	}}); err != nil {
		t.Fatalf("retry AppendNotificationRecords: %v", err)
	}
	if !db.batcher.HasPendingNotification("lint:rule:span-fail") {
		t.Fatal("expected retried notification key to be pending before flush")
	}
	if err := db.batcher.FlushTable("lint_warnings"); err != nil {
		t.Fatalf("FlushTable(lint_warnings): %v", err)
	}
	if err := db.batcher.FlushTable("notification_records"); err != nil {
		t.Fatalf("FlushTable(notification_records): %v", err)
	}

	warnings, err := db.ListLintWarnings("s")
	if err != nil {
		t.Fatal(err)
	}
	foundRetryWarning := false
	for _, w := range warnings {
		if w.SpanID == "span-fail" && w.Message == "retry" {
			foundRetryWarning = true
		}
	}
	if !foundRetryWarning {
		t.Fatalf("expected retried warning span-fail in %+v", warnings)
	}
	items, _, err := db.ListNotifications("lint", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundRetryNotif := false
	for _, item := range items {
		if item.DedupeKey == "lint:rule:span-fail" && item.Title == "retry" {
			foundRetryNotif = true
		}
	}
	if !foundRetryNotif {
		t.Fatalf("expected retried notification lint:rule:span-fail in %+v", items)
	}
}
