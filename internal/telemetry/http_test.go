package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestHTTPClientPropagatesTraceparent(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = provider.Shutdown(context.Background())
	})

	var gotTraceparent string
	srv := httptest.NewServer(otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("Traceparent")
		w.WriteHeader(http.StatusOK)
	}), "spaniel.server"))
	defer srv.Close()

	ctx, root := provider.Tracer("spaniel/cli").Start(context.Background(), "spaniel compact")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/settings/compact", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := HTTPClient(0).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	root.End()

	if gotTraceparent == "" {
		t.Fatal("expected W3C traceparent header on outbound CLI request")
	}
	var clientSpan, serverSpan sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		switch s.SpanKind() {
		case trace.SpanKindClient:
			clientSpan = s
		case trace.SpanKindServer:
			serverSpan = s
		}
	}
	if clientSpan == nil || serverSpan == nil {
		t.Fatalf("missing client or server span (client=%v server=%v)", clientSpan != nil, serverSpan != nil)
	}
	if clientSpan.Parent().SpanID() != root.SpanContext().SpanID() {
		t.Fatalf("client span parent=%s want root=%s", clientSpan.Parent().SpanID(), root.SpanContext().SpanID())
	}
	if serverSpan.Parent().SpanID() != clientSpan.SpanContext().SpanID() || serverSpan.SpanContext().TraceID() != root.SpanContext().TraceID() {
		t.Fatalf("server span did not continue CLI trace waterfall")
	}
}

func TestCLIServiceIsOwnService(t *testing.T) {
	if CLIService != "spaniel-cli" {
		t.Fatalf("CLIService = %q, want spaniel-cli", CLIService)
	}
	if !IsOwnService(CLIService) {
		t.Fatal("expected IsOwnService(CLIService) to be true")
	}
}
