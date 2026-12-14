package receiver

import (
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"github.com/zfogg/spaniel/internal/forwarder"
	"github.com/zfogg/spaniel/internal/ingestion"
	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
)

// writeIngestError maps capacity, shutdown and write-barrier failures to a
// retryable OTLP/HTTP status. Unexpected failures remain 500.
func writeIngestError(w http.ResponseWriter, err error) {
	if errors.Is(err, ingestion.ErrIngestTooLarge) {
		http.Error(w, "export exceeds configured request size", http.StatusRequestEntityTooLarge)
		return
	}

	if storage.IsStorageFull(err) || errors.Is(err, ingestion.ErrIngestBusy) || errors.Is(err, ingestion.ErrIngestMaintenance) || errors.Is(err, ingestion.ErrIngestClosed) || errors.Is(err, ingestion.ErrIngestWrite) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "ingest: "+err.Error(), http.StatusInternalServerError)
}

// maxOTLPBodyBytes caps a single OTLP/HTTP export request body, matching the
// 64 MB ceiling the JSON import endpoint uses. Without it, io.ReadAll would
// buffer an unbounded payload and a single oversized (or malicious) request
// could exhaust process memory.
const maxOTLPBodyBytes = 64 << 20

// readBody decodes an OTLP request body with hard caps on both the compressed
// wire payload and the decompressed payload. OTLP/HTTP exporters may use gzip;
// bounding both sides prevents a large request or compression bomb from
// exhausting process memory.
func readBody(w http.ResponseWriter, r *http.Request, limits ...int) (body []byte, ok bool) {
	limit := int64(maxOTLPBodyBytes)
	if len(limits) > 0 {
		limit = int64(limits[0])
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	reader := io.Reader(r.Body)
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	switch encoding {
	case "", "identity":
	case "gzip":
		compressed, err := gzip.NewReader(reader)
		if err != nil {
			http.Error(w, "invalid gzip request body", http.StatusBadRequest)
			return nil, false
		}
		defer compressed.Close()
		reader = compressed
	default:
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "request body exceeds configured size limit", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "read body", http.StatusBadRequest)
		}
		return nil, false
	}
	if int64(len(body)) > limit {
		http.Error(w, "request body exceeds configured size limit", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return body, true
}

type HTTPReceiver struct {
	pipeline  *ingestion.Pipeline
	forwarder *forwarder.Forwarder // nil when no upstream configured
}

func NewHTTPReceiver(pipeline *ingestion.Pipeline) *HTTPReceiver {
	return &HTTPReceiver{pipeline: pipeline}
}

func (h *HTTPReceiver) SetForwarder(f *forwarder.Forwarder) {
	h.forwarder = f
}

func (h *HTTPReceiver) authorizedSelf(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	return r.Header.Get(telemetry.SelfTelemetryHeader) == "true" && strings.HasPrefix(auth, "Bearer ") && h.pipeline.IsSelfTelemetryToken(strings.TrimPrefix(auth, "Bearer "))
}

func (h *HTTPReceiver) rejectStopped(w http.ResponseWriter, r *http.Request) bool {
	if h.pipeline.ExternalIntakeStopped() && !h.authorizedSelf(r) {
		writeIngestError(w, ingestion.ErrIngestClosed)
		return true
	}
	return false
}

func (h *HTTPReceiver) markTrustedSelf(r *http.Request) *http.Request {
	if h.authorizedSelf(r) {
		return r.WithContext(ingestion.WithTrustedSelfTelemetry(r.Context()))
	}
	return r
}

func (h *HTTPReceiver) HandleTraces(w http.ResponseWriter, r *http.Request) {
	if h.rejectStopped(w, r) {
		return
	}
	r = h.markTrustedSelf(r)
	started, result, payloadBytes := time.Now(), "rejected", int64(0)
	defer func() {
		telemetry.Catalog().RecordReceive(r.Context(), "traces", result, payloadBytes, float64(time.Since(started).Microseconds())/1000)
	}()
	body, ok := readBody(w, r, h.pipeline.MaxRequestBytes())
	if !ok {
		h.pipeline.RecordRejectedRequest()
		telemetry.Catalog().RecordIngestRejected(r.Context(), "traces", "body_read")
		logOTLPHTTPFailure(r, "traces", "request body rejected", nil)
		return
	}
	payloadBytes = int64(len(body))
	req := ptraceotlp.NewExportRequest()
	var err error
	if isJSON(r.Header.Get("Content-Type")) {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		telemetry.Catalog().RecordIngestDecodeError(r.Context(), "traces", map[bool]string{true: "http_json", false: "http_protobuf"}[isJSON(r.Header.Get("Content-Type"))])
		telemetry.Catalog().RecordIngestRejected(r.Context(), "traces", "decode")
		logOTLPHTTPFailure(r, "traces", "request decode failed", err)
		http.Error(w, "unmarshal traces: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.pipeline.IngestTraces(r.Context(), req.Traces()); err != nil {
		telemetry.Catalog().RecordIngestRejected(r.Context(), "traces", "ingest_error")
		logOTLPHTTPFailure(r, "traces", "ingest failed", err)
		writeIngestError(w, err)
		return
	}
	logOTLPHTTPIngest(r, "traces", req.Traces().SpanCount())
	if h.forwarder != nil {
		if isJSON(r.Header.Get("Content-Type")) {
			body, _ = req.MarshalJSON()
		} else {
			body, _ = req.MarshalProto()
		}
		h.forwarder.Forward("/v1/traces", r.Header.Get("Content-Type"), body)
	}
	writeOTLPResponse(w, ptraceotlp.NewExportResponse(), isJSON(r.Header.Get("Content-Type")))
	result = "accepted"
}

func (h *HTTPReceiver) HandleLogs(w http.ResponseWriter, r *http.Request) {
	if h.rejectStopped(w, r) {
		return
	}
	r = h.markTrustedSelf(r)
	started, result, payloadBytes := time.Now(), "rejected", int64(0)
	defer func() {
		telemetry.Catalog().RecordReceive(r.Context(), "logs", result, payloadBytes, float64(time.Since(started).Microseconds())/1000)
	}()
	body, ok := readBody(w, r, h.pipeline.MaxRequestBytes())
	if !ok {
		h.pipeline.RecordRejectedRequest()
		telemetry.Catalog().RecordIngestRejected(r.Context(), "logs", "body_read")
		logOTLPHTTPFailure(r, "logs", "request body rejected", nil)
		return
	}
	payloadBytes = int64(len(body))
	req := plogotlp.NewExportRequest()
	var err error
	if isJSON(r.Header.Get("Content-Type")) {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		telemetry.Catalog().RecordIngestDecodeError(r.Context(), "logs", map[bool]string{true: "http_json", false: "http_protobuf"}[isJSON(r.Header.Get("Content-Type"))])
		telemetry.Catalog().RecordIngestRejected(r.Context(), "logs", "decode")
		logOTLPHTTPFailure(r, "logs", "request decode failed", err)
		http.Error(w, "unmarshal logs: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.pipeline.IngestLogs(r.Context(), req.Logs()); err != nil {
		telemetry.Catalog().RecordIngestRejected(r.Context(), "logs", "ingest_error")
		logOTLPHTTPFailure(r, "logs", "ingest failed", err)
		writeIngestError(w, err)
		return
	}
	logOTLPHTTPIngest(r, "logs", req.Logs().LogRecordCount())
	if h.forwarder != nil {
		if isJSON(r.Header.Get("Content-Type")) {
			body, _ = req.MarshalJSON()
		} else {
			body, _ = req.MarshalProto()
		}
		h.forwarder.Forward("/v1/logs", r.Header.Get("Content-Type"), body)
	}
	writeOTLPResponse(w, plogotlp.NewExportResponse(), isJSON(r.Header.Get("Content-Type")))
	result = "accepted"
}

func (h *HTTPReceiver) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	if h.rejectStopped(w, r) {
		return
	}
	r = h.markTrustedSelf(r)
	started, result, payloadBytes := time.Now(), "rejected", int64(0)
	defer func() {
		telemetry.Catalog().RecordReceive(r.Context(), "metrics", result, payloadBytes, float64(time.Since(started).Microseconds())/1000)
	}()
	body, ok := readBody(w, r, h.pipeline.MaxRequestBytes())
	if !ok {
		h.pipeline.RecordRejectedRequest()
		telemetry.Catalog().RecordIngestRejected(r.Context(), "metrics", "body_read")
		logOTLPHTTPFailure(r, "metrics", "request body rejected", nil)
		return
	}
	payloadBytes = int64(len(body))
	req := pmetricotlp.NewExportRequest()
	var err error
	if isJSON(r.Header.Get("Content-Type")) {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		telemetry.Catalog().RecordIngestDecodeError(r.Context(), "metrics", map[bool]string{true: "http_json", false: "http_protobuf"}[isJSON(r.Header.Get("Content-Type"))])
		telemetry.Catalog().RecordIngestRejected(r.Context(), "metrics", "decode")
		logOTLPHTTPFailure(r, "metrics", "request decode failed", err)
		http.Error(w, "unmarshal metrics: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.pipeline.IngestMetrics(r.Context(), req.Metrics()); err != nil {
		telemetry.Catalog().RecordIngestRejected(r.Context(), "metrics", "ingest_error")
		logOTLPHTTPFailure(r, "metrics", "ingest failed", err)
		writeIngestError(w, err)
		return
	}
	logOTLPHTTPIngest(r, "metrics", req.Metrics().DataPointCount())
	if h.forwarder != nil {
		if isJSON(r.Header.Get("Content-Type")) {
			body, _ = req.MarshalJSON()
		} else {
			body, _ = req.MarshalProto()
		}
		h.forwarder.Forward("/v1/metrics", r.Header.Get("Content-Type"), body)
	}
	writeOTLPResponse(w, pmetricotlp.NewExportResponse(), isJSON(r.Header.Get("Content-Type")))
	result = "accepted"
}

func isJSON(ct string) bool {
	return strings.Contains(ct, "application/json")
}

// logOTLPHTTPIngest is the HTTP counterpart to logOTLPIngest. The explicit
// header guard preserves the same no-feedback-loop guarantee for a manually
// configured HTTP self-telemetry endpoint.
func logOTLPHTTPIngest(r *http.Request, signal string, count int) {
	if r.Header.Get("x-spaniel-self-telemetry") == "true" {
		return
	}
	slog.InfoContext(r.Context(), "OTLP telemetry ingested", "otel.signal", signal, "otel.record_count", count)
}

func logOTLPHTTPFailure(r *http.Request, signal, message string, err error) {
	if r.Header.Get("x-spaniel-self-telemetry") == "true" {
		return
	}
	args := []any{"spaniel.log.source", "receiver", "otel.signal", signal}
	if err != nil {
		args = append(args, "error", err)
	}
	slog.ErrorContext(r.Context(), message, args...)
}

type otlpMarshaler interface {
	MarshalProto() ([]byte, error)
	MarshalJSON() ([]byte, error)
}

func writeOTLPResponse(w http.ResponseWriter, resp otlpMarshaler, json bool) {
	if json {
		data, _ := resp.MarshalJSON()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(data) //nolint:errcheck
	} else {
		data, _ := resp.MarshalProto()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		w.Write(data) //nolint:errcheck
	}
}
