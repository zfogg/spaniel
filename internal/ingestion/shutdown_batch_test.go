package ingestion

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

func TestShutdownExpeditesSequentialSelfExports(t *testing.T) {
	b := newIngestBatcher(func(context.Context, bool) error { return nil }, func() {})
	b.window = time.Minute
	p := &Pipeline{batches: b}
	p.StopExternalIntake()
	defer b.Close(context.Background())
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		work, err := b.enqueue(ctx, 1, 1, func(context.Context) error { return nil })
		if err == nil {
			err = b.wait(work)
		}
		cancel()
		if err != nil {
			t.Fatalf("self export waited for the collection window during shutdown: %v", err)
		}
	}
}

func TestTimerTailBufferFailureIsReportedOnClose(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipelineWithSampler(db, ws.NewHub(), NewSampler(100, KeepNPlusOne))
	span := &storage.Span{TraceID: "timer-trace", SpanID: "timer-span", SessionID: "session", ServiceName: "test", Attributes: "{}", Resource: "{}"}
	if err := p.bufferSpan(span.TraceID, span, nil, nil); err != nil {
		t.Fatal(err)
	}
	p.scheduleDetectors(span.TraceID, span.SessionID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.debounceMu.Lock()
		pending := len(p.debounce)
		p.debounceMu.Unlock()
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tail buffer timer did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := p.Close(context.Background()); err == nil || !strings.Contains(err.Error(), "tail-sampling timer flush for trace timer-trace") {
		t.Fatalf("tail-buffer timer failure was not reported during close: %v", err)
	}
}

func TestSelfTelemetryDoesNotWaitForBatchWindow(t *testing.T) {
	db := openTestDB(t)
	p := NewPipeline(db, ws.NewHub())
	p.SetSelfService("spaniel-self-test")
	p.batches.window = time.Minute
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	traces := makeTraces("spaniel-self-test", func(spans ptrace.ScopeSpans) {
		putSpan(spans, "a", "1", "", "self.trace", ptrace.SpanKindInternal, nil)
	})
	ctx, cancel := context.WithTimeout(WithTrustedSelfTelemetry(context.Background()), time.Second)
	defer cancel()
	if err := p.IngestTraces(ctx, traces); err != nil {
		t.Fatalf("self export waited for the collection window: %v", err)
	}
}

func TestSelfTelemetryDoesNotWaitBehindQueuedExternalExports(t *testing.T) {
	b := newIngestBatcher(func(context.Context, bool) error { return nil }, func() {})
	b.window = time.Minute
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	immediate := context.WithValue(context.Background(), immediateBatchKey{}, true)
	started, release := make(chan struct{}), make(chan struct{})
	if _, err := b.enqueue(immediate, 1, 1, func(context.Context) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-started
	order := make(chan string, 2)
	if _, err := b.enqueue(context.Background(), 1, 1, func(context.Context) error { order <- "external"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := b.enqueue(immediate, 1, 1, func(context.Context) error { order <- "self"; return nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case first := <-order:
		if first != "self" {
			t.Fatalf("first queued export = %q, want self telemetry", first)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("self telemetry did not run promptly")
	}
}

// A full diagnostics queue can block an external group's post-flush callback.
// Self telemetry must still be able to cross its own persistence barrier.
func TestSelfTelemetryDoesNotWaitForBlockedDiagnostics(t *testing.T) {
	db := openTestDB(t)
	p := closeTestPipeline(t, NewPipeline(db, ws.NewHub()))
	p.SetSelfService("spaniel-self-test")
	p.batches.window = 0
	blocked := make(chan struct{})
	release := make(chan struct{})
	w, err := p.batches.enqueue(context.Background(), 1, 1, func(ctx context.Context) error {
		effects(ctx).after = append(effects(ctx).after, func() {
			close(blocked)
			<-release
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-blocked
	defer close(release)
	self := makeTraces("spaniel-self-test", func(spans ptrace.ScopeSpans) {
		putSpan(spans, "b", "2", "", "self.trace", ptrace.SpanKindInternal, nil)
	})
	ctx, cancel := context.WithTimeout(WithTrustedSelfTelemetry(context.Background()), time.Second)
	defer cancel()
	if err := p.IngestTraces(ctx, self); err != nil {
		t.Fatalf("self export blocked behind diagnostic scheduling: %v", err)
	}
	id := self.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	if spans, err := db.GetTrace(id); err != nil || len(spans) != 1 {
		t.Fatalf("self export acknowledged without its span persisted: spans=%d err=%v", len(spans), err)
	}
	_ = w
}
