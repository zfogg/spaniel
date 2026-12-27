package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

func TestCardinalityFindingDeduplicatesAndOmitsLabelValues(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UnixNano()
	if _, err := db.ObserveMetricAdmissions("s", "api", "requests", now-int64(2*time.Hour), 2); err != nil {
		t.Fatal(err)
	}
	for _, attrs := range []string{`{"http.route":"secret-a"}`, `{"http.route":"secret-b"}`} {
		if _, err := db.RecordMetricSeries("s", "api", "requests", attrs, 1); err != nil {
			t.Fatal(err)
		}
	}
	p := &Pipeline{store: db}
	p.evaluateMetricCardinalityWithLimit(context.Background(), "s", "api", "requests", now, 2)
	p.evaluateMetricCardinalityWithLimit(context.Background(), "s", "api", "requests", now+int64(time.Minute), 2)
	items, _, err := db.ListNotifications("issue", 1, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("notifications = %+v, %v", items, err)
	}
	if !strings.Contains(items[0].Body, "http.route") || strings.Contains(items[0].Body, "secret-") || !strings.Contains(items[0].Link, "metric=requests") {
		t.Fatalf("unsafe or incomplete finding: %+v", items[0])
	}
}

func TestCardinalityGrowthUsesAdmissionTimeForLatePoints(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UnixNano()
	if _, err := db.ObserveMetricAdmissions("s", "api", "requests", now-int64(2*time.Hour), 2000); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		attrs := fmt.Sprintf(`{"http.route":"private-%d"}`, i)
		if _, err := db.RecordMetricSeries("s", "api", "requests", attrs, 1); err != nil {
			t.Fatal(err)
		}
		age := 15 * time.Minute
		if i < 25 {
			age = 45 * time.Minute
		}
		if _, err := db.SQL().Exec(`UPDATE metric_series_catalog SET admitted_at_ns = ? WHERE series_attributes = ?`, now-int64(age), attrs); err != nil {
			t.Fatal(err)
		}
	}
	p := &Pipeline{store: db}
	p.evaluateMetricCardinality(context.Background(), "s", "api", "requests", now)
	items, _, err := db.ListNotifications("issue", 1, 10)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Title, "growth") || strings.Contains(items[0].Body, "private-") {
		t.Fatalf("growth notifications = %+v, %v", items, err)
	}
}

func TestMetricSeriesLimiterReloadsAfterReset(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := &Pipeline{store: db, metricSeries: newMetricSeriesLimiter(2)}
	stream, attrs := "s\x00api\x00requests", `{"http.route":"a"}`
	if ok, fresh := p.metricSeries.Admit(stream, attrs); !ok || !fresh {
		t.Fatal("first admission failed")
	}
	if _, err := db.RecordMetricSeries("s", "api", "requests", attrs, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Reset(); err != nil {
		t.Fatal(err)
	}
	limiter, err := p.currentMetricSeriesLimiter()
	if err != nil {
		t.Fatal(err)
	}
	if ok, fresh := limiter.Admit(stream, attrs); !ok || !fresh {
		t.Fatal("reset left a stale admission in memory")
	}
}

func seedCardinalityGrowthHistory(t *testing.T, db *storage.DB, sessionID, service, name string) {
	t.Helper()
	now := time.Now().UnixNano()
	if _, err := db.ObserveMetricAdmissions(sessionID, service, name, now-int64(2*time.Hour), metricSeriesLimit); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		attrs := fmt.Sprintf(`{"http.route":"route-%d"}`, i)
		if _, err := db.RecordMetricSeries(sessionID, service, name, attrs, 1); err != nil {
			t.Fatal(err)
		}
		age := 15 * time.Minute
		if i < 25 {
			age = 45 * time.Minute
		}
		if _, err := db.SQL().Exec(`UPDATE metric_series_catalog SET admitted_at_ns = ? WHERE session_id = ? AND service_name = ? AND name = ? AND series_attributes = ?`, now-int64(age), sessionID, service, name, attrs); err != nil {
			t.Fatal(err)
		}
	}
}

func makeCardinalityBatch(service, name string, points int) pmetric.Metrics {
	return makeMetrics(service, func(rm pmetric.ResourceMetrics) {
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName(name)
		g := m.SetEmptyGauge()
		for i := range points {
			dp := g.DataPoints().AppendEmpty()
			dp.SetDoubleValue(float64(i + 1))
			dp.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
			dp.Attributes().PutStr("http.route", "route-0")
		}
	})
}

func waitForCardinalityQueue(t *testing.T, q *cardinalityQueue) {
	t.Helper()
	done := make(chan struct{})
	if !q.submit(func(context.Context) { close(done) }) {
		t.Fatal("cardinality queue rejected barrier job")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cardinality queue")
	}
}

func TestScheduleMetricCardinalityFailedFlushAllowsImmediateRetry(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	db := openTestDB(t)
	sess, err := db.CreateSession("cardinality-retry", false)
	if err != nil {
		t.Fatal(err)
	}
	db.SetActiveSession(sess.ID, sess.Label)
	seedCardinalityGrowthHistory(t, db, sess.ID, "api", "requests")

	p := NewPipeline(db, ws.NewHub())
	t.Cleanup(func() {
		if err := p.Close(context.Background()); err != nil {
			t.Errorf("close pipeline: %v", err)
		}
	})
	p.batches.window = 0

	var failedOnce atomic.Bool
	p.batches.flush = func(ctx context.Context, instrument bool) error {
		if failedOnce.CompareAndSwap(false, true) {
			return errors.New("transient flush failure")
		}
		return p.flush(ctx, instrument)
	}

	md := makeCardinalityBatch("api", "requests", 5)

	failCtx, failSpan := otel.Tracer("test").Start(context.Background(), "failed metrics request")
	err = p.IngestMetrics(failCtx, md)
	failSpan.End()
	if !errors.Is(err, ErrIngestWrite) {
		t.Fatalf("first flush err = %v, want ErrIngestWrite", err)
	}
	if items, _, err := db.ListNotifications("issue", 1, 10); err != nil || len(items) != 0 {
		t.Fatalf("unexpected notifications after failed flush: %+v, %v", items, err)
	}

	// Hold the cardinality worker until after the retry request context is
	// canceled so the test proves the detached parent span context survives.
	workerBlocked := make(chan struct{})
	releaseWorker := make(chan struct{})
	if !p.cardinality.submit(func(context.Context) {
		close(workerBlocked)
		<-releaseWorker
	}) {
		t.Fatal("failed to submit worker blocker")
	}
	<-workerBlocked

	beforeRetry := len(recorder.Ended())
	retryCtx, cancelRetry := context.WithCancel(context.Background())
	retryCtx, retrySpan := otel.Tracer("test").Start(retryCtx, "retry metrics request")
	if err := p.IngestMetrics(retryCtx, md); err != nil {
		close(releaseWorker)
		cancelRetry()
		retrySpan.End()
		t.Fatalf("retry IngestMetrics failed: %v", err)
	}
	retrySpan.End()
	cancelRetry()
	close(releaseWorker)
	waitForCardinalityQueue(t, &p.cardinality)

	items, _, err := db.ListNotifications("issue", 1, 10)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Title, "growth") {
		t.Fatalf("notifications after retry = %+v, %v", items, err)
	}

	var ingestSpanID trace.SpanID
	var observedSpans []sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended()[beforeRetry:] {
		if span.Name() == "spaniel.IngestMetrics" && span.SpanContext().TraceID() == retrySpan.SpanContext().TraceID() {
			ingestSpanID = span.SpanContext().SpanID()
		}
		if span.Name() == "storage.duckdb.ObserveMetricAdmissions" {
			observedSpans = append(observedSpans, span)
		}
	}
	if !ingestSpanID.IsValid() {
		t.Fatalf("missing retry IngestMetrics span; recorded %v", names(recorder))
	}
	if len(observedSpans) == 0 {
		t.Fatalf("missing ObserveMetricAdmissions spans; recorded %v", names(recorder))
	}
	for _, span := range observedSpans {
		if got := span.SpanContext().TraceID(); got != retrySpan.SpanContext().TraceID() {
			t.Fatalf("ObserveMetricAdmissions trace = %s, want retry trace %s", got, retrySpan.SpanContext().TraceID())
		}
		if got := span.Parent().SpanID(); got != ingestSpanID {
			t.Fatalf("ObserveMetricAdmissions parent = %s, want retry IngestMetrics %s", got, ingestSpanID)
		}
	}

	// Durable queue admission must now hold the 1-minute cooldown.
	beforeCooldownCheck := len(recorder.Ended())
	if err := p.IngestMetrics(context.Background(), md); err != nil {
		t.Fatalf("cooldown IngestMetrics failed: %v", err)
	}
	waitForCardinalityQueue(t, &p.cardinality)
	for _, span := range recorder.Ended()[beforeCooldownCheck:] {
		if span.Name() == "storage.duckdb.ObserveMetricAdmissions" {
			t.Fatalf("cooldown did not suppress repeat evaluation: %v", span.Name())
		}
	}
}

func TestScheduleMetricCardinalityFullQueueAllowsRetryAfterSlotFrees(t *testing.T) {
	db := openTestDB(t)
	sess, err := db.CreateSession("cardinality-full-queue", false)
	if err != nil {
		t.Fatal(err)
	}
	db.SetActiveSession(sess.ID, sess.Label)
	seedCardinalityGrowthHistory(t, db, sess.ID, "api", "requests")

	p := NewPipeline(db, ws.NewHub())
	t.Cleanup(func() {
		if err := p.Close(context.Background()); err != nil {
			t.Errorf("close pipeline: %v", err)
		}
	})
	p.batches.window = 0

	started := make(chan struct{})
	unblock := make(chan struct{})
	if !p.cardinality.submit(func(context.Context) {
		close(started)
		<-unblock
	}) {
		t.Fatal("failed to submit blocker job")
	}
	<-started
	drained := make(chan struct{})
	noop := func(context.Context) {}
	for i := range 4096 {
		job := noop
		if i == 4095 {
			job = func(context.Context) { close(drained) }
		}
		if !p.cardinality.submit(job) {
			t.Fatalf("queue filled early at %d", i)
		}
	}

	md := makeCardinalityBatch("api", "requests", 3)
	if err := p.IngestMetrics(context.Background(), md); err != nil {
		close(unblock)
		t.Fatalf("IngestMetrics with full cardinality queue failed: %v", err)
	}

	close(unblock)
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out draining full cardinality queue")
	}

	if items, _, err := db.ListNotifications("issue", 1, 10); err != nil || len(items) != 0 {
		t.Fatalf("unexpected notifications while queue was full: %+v, %v", items, err)
	}

	if err := p.IngestMetrics(context.Background(), md); err != nil {
		t.Fatalf("retry IngestMetrics after queue drained failed: %v", err)
	}
	waitForCardinalityQueue(t, &p.cardinality)

	items, _, err := db.ListNotifications("issue", 1, 10)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Title, "growth") {
		t.Fatalf("notifications after free slot retry = %+v, %v", items, err)
	}

	if p.admitMetricCardinality(sess.ID, "api", "requests", db.MetricCatalogEpoch(), trace.SpanContext{}) {
		t.Fatal("cooldown was not reserved after durable queue admission")
	}
}

func TestScheduleMetricCardinalityCoalescesAndBoundsBatch(t *testing.T) {
	db := openTestDB(t)
	p := NewPipeline(db, ws.NewHub())
	t.Cleanup(func() {
		if err := p.Close(context.Background()); err != nil {
			t.Errorf("close pipeline: %v", err)
		}
	})

	stage := &batchEffects{}
	ctx := context.WithValue(context.Background(), batchContextKey{}, stage)
	for range 100 {
		p.scheduleMetricCardinality(ctx, "s", "api", "requests")
	}
	if len(stage.after) != 1 {
		t.Fatalf("coalesced callbacks = %d, want 1", len(stage.after))
	}

	boundedStage := &batchEffects{}
	boundedCtx := context.WithValue(context.Background(), batchContextKey{}, boundedStage)
	for i := range len(p.metricEvaluation) + 100 {
		p.scheduleMetricCardinality(boundedCtx, "s", "api", fmt.Sprintf("metric-%d", i))
	}
	if len(boundedStage.after) != len(p.metricEvaluation) {
		t.Fatalf("bounded callbacks = %d, want %d", len(boundedStage.after), len(p.metricEvaluation))
	}

	p.metricEvaluationMu.Lock()
	defer p.metricEvaluationMu.Unlock()
	for i, slot := range p.metricEvaluation {
		if slot.key != 0 {
			t.Fatalf("cooldown slot %d reserved before durability barrier: %+v", i, slot)
		}
	}
}
