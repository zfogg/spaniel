package ingestion

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

func TestDetectorBatchSharesInstrumentationTrace(t *testing.T) {
	db := openTestDB(t)
	for _, id := range []string{"one", "two"} {
		if err := db.InsertSpan(&storage.Span{SessionID: "session", TraceID: id, SpanID: id, Name: "operation", ServiceName: "service", Attributes: "{}", Resource: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	p := testPipeline(t, db, ws.NewHub())
	p.tracer = provider.Tracer("detector-test")
	p.runDetectorBatch([]detectorKey{{"one", "session"}, {"two", "session"}})
	var parent sdktrace.ReadOnlySpan
	var children []sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		switch span.Name() {
		case "runDetectorBatch":
			parent = span
		case "runDetectors":
			children = append(children, span)
		}
	}
	if parent == nil || len(children) != 2 {
		t.Fatalf("batch span=%v, trace analyses=%d; want one parent and two children", parent, len(children))
	}
	for _, child := range children {
		if child.SpanContext().TraceID() != parent.SpanContext().TraceID() || child.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Fatalf("analysis span %s is not a child of its batch", child.Name())
		}
	}
}
