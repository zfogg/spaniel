package receiver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/zfogg/spaniel/internal/telemetry"
)

func TestShutdownStopsExternalIntakeButAllowsFinalSelfExport(t *testing.T) {
	h, _ := newTestReceiver(t)
	h.pipeline.SetSelfTelemetryToken("test-internal-token")
	h.pipeline.StopExternalIntake()
	for _, handler := range []http.HandlerFunc{h.HandleTraces, h.HandleLogs, h.HandleMetrics} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("external HTTP status=%d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
		}
	}
	spoof := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	spoof.Header.Set(telemetry.SelfTelemetryHeader, "true")
	if h.markTrustedSelf(spoof) != spoof {
		t.Fatal("unauthenticated self marker received priority")
	}
	spoofW := httptest.NewRecorder()
	h.HandleTraces(spoofW, spoof)
	if spoofW.Code != http.StatusServiceUnavailable {
		t.Fatalf("unauthenticated self marker status=%d", spoofW.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(telemetry.SelfTelemetryHeader, "true")
	req.Header.Set("Authorization", "Bearer test-internal-token")
	if h.markTrustedSelf(req) == req {
		t.Fatal("authenticated self export did not receive priority")
	}
	w := httptest.NewRecorder()
	h.HandleTraces(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("self HTTP status=%d body=%s", w.Code, w.Body.String())
	}
	server := &traceServer{pipeline: h.pipeline}
	if _, err := server.Export(context.Background(), ptraceotlp.NewExportRequest()); status.Code(err) != codes.Unavailable {
		t.Fatalf("external gRPC error=%v", err)
	}
	self := metadata.NewIncomingContext(context.Background(), metadata.Pairs(telemetry.SelfTelemetryHeader, "true", "authorization", "Bearer test-internal-token"))
	if _, err := server.Export(self, ptraceotlp.NewExportRequest()); err != nil {
		t.Fatalf("self gRPC: %v", err)
	}
}
