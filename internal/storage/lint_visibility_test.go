package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestLintVisibilityBarriersAndFlushCost(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "lint-visibility.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sess, err := db.CreateSession("lint-vis", false)
	if err != nil {
		t.Fatal(err)
	}
	const now = int64(1_000_000_000)
	span := &Span{
		TraceID:     "trace-vis-1",
		SpanID:      "span-vis-1",
		ServiceName: "api",
		Name:        "GET /items",
		Kind:        2,
		StartNs:     now,
		EndNs:       now + 10_000_000,
		DurationNs:  10_000_000,
		Attributes:  "{}",
		Resource:    "{}",
		SessionID:   sess.ID,
	}
	if err := db.InsertSpan(span); err != nil {
		t.Fatal(err)
	}
	if err := db.FlushBatch(); err != nil {
		t.Fatal(err)
	}

	// Verify deferred lints become visible on ListSpans without an explicit FlushBatch.
	makeLint := func(idx int, rule string) *LintWarning {
		return &LintWarning{
			SpanID:    span.SpanID,
			TraceID:   span.TraceID,
			SessionID: sess.ID,
			RuleID:    rule,
			Message:   fmt.Sprintf("msg-%d", idx),
			Severity:  "warning",
			CreatedAt: now + int64(idx),
		}
	}

	if err := db.InsertLintWarning(makeLint(1, "db.system_required")); err != nil {
		t.Fatal(err)
	}
	spans, err := db.ListSpans(SpanFilter{SessionID: sess.ID, Tag: "lint"})
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 1 || spans[0].Tag != "lint" {
		t.Fatalf("ListSpans(tag=lint) = %+v, want 1 lint-tagged span", spans)
	}

	// Verify searchLint flushes pending lint_warnings.
	if err := db.InsertLintWarning(makeLint(2, "http.method_required")); err != nil {
		t.Fatal(err)
	}
	searchRes, err := db.searchLint("http.method_required", sess.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(searchRes) != 1 || searchRes[0].TraceID != span.TraceID {
		t.Fatalf("searchLint = %+v, want trace %s", searchRes, span.TraceID)
	}

	// Verify GetServiceSummary flushes pending lint_warnings.
	if err := db.InsertLintWarning(makeLint(3, "rpc.system_required")); err != nil {
		t.Fatal(err)
	}
	summary, err := db.GetServiceSummary(sess.ID, "api", 0, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range summary.Findings {
		if f.RuleID == "rpc.system_required" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("GetServiceSummary missing rpc.system_required: %+v", summary.Findings)
	}

	// Measure deferred append vs visibility-barrier flush separately.
	const burst = 512
	batch := make([]*LintWarning, burst)
	for i := range burst {
		batch[i] = makeLint(100+i, "burst.rule")
	}
	appendStart := time.Now()
	if err := db.InsertLintWarnings(batch); err != nil {
		t.Fatal(err)
	}
	appendElapsed := time.Since(appendStart)

	barrierStart := time.Now()
	if err := db.flushPendingLints(); err != nil {
		t.Fatal(err)
	}
	barrierElapsed := time.Since(barrierStart)

	t.Logf("deferred lint burst (%d rows): append=%v (%.2fµs/row), visibility_barrier=%v (%.2fµs/row)",
		burst,
		appendElapsed, float64(appendElapsed.Microseconds())/burst,
		barrierElapsed, float64(barrierElapsed.Microseconds())/burst,
	)
}
