package receiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/zfogg/spaniel/internal/ingestion"
	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
)

// ingestGRPCError maps capacity, shutdown and write-barrier failures to
// retryable gRPC statuses; unexpected errors pass through (Unknown).
func ingestGRPCError(err error) error {
	if errors.Is(err, ingestion.ErrIngestTooLarge) {
		return status.Error(codes.ResourceExhausted, "export exceeds configured request size")
	}
	if errors.Is(err, ingestion.ErrIngestBusy) || errors.Is(err, ingestion.ErrIngestMaintenance) || storage.IsStorageFull(err) {
		retry, detailErr := status.New(codes.ResourceExhausted, err.Error()).WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Second)})
		if detailErr != nil {
			return status.Error(codes.Unavailable, err.Error())
		}
		return retry.Err()
	}
	if errors.Is(err, ingestion.ErrIngestClosed) || errors.Is(err, ingestion.ErrIngestWrite) {
		return status.Error(codes.Unavailable, err.Error())
	}
	return err
}

type GRPCReceiver struct {
	pipeline *ingestion.Pipeline
	server   *grpc.Server
}

func NewGRPCReceiver(pipeline *ingestion.Pipeline, opts ...grpc.ServerOption) *GRPCReceiver {
	// A durable flush can leave an active stream silent past the observed
	// one-minute TCP idle reset. HTTP/2 PING keeps both directions active
	// independently of the storage worker and the export deadline.
	opts = append([]grpc.ServerOption{
		grpc.StatsHandler(newOTLPStatsHandler()),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 20 * time.Second, Timeout: 90 * time.Second}),
	}, opts...)
	srv := grpc.NewServer(opts...)
	r := &GRPCReceiver{pipeline: pipeline, server: srv}
	ptraceotlp.RegisterGRPCServer(srv, &traceServer{pipeline: pipeline})
	plogotlp.RegisterGRPCServer(srv, &logServer{pipeline: pipeline})
	pmetricotlp.RegisterGRPCServer(srv, &metricServer{pipeline: pipeline})
	return r
}

type selfTelemetryContextKey struct{}

func authorizedSelfTelemetry(ctx context.Context, p *ingestion.Pipeline) bool {
	if !isSelfTelemetryContext(ctx) {
		return false
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	for _, auth := range md.Get("authorization") {
		if strings.HasPrefix(auth, "Bearer ") && p.IsSelfTelemetryToken(strings.TrimPrefix(auth, "Bearer ")) {
			return true
		}
	}
	return false
}

// filteredOTLPStatsHandler avoids tracing Spaniel's own OTLP exporter RPCs.
// otelgrpc.Filter cannot inspect the RPC context, so it cannot see exporter
// metadata. This small wrapper makes the decision in TagRPC, where metadata is
// available, and then skips every RPC event for marked requests.
type filteredOTLPStatsHandler struct{ delegate stats.Handler }

func newOTLPStatsHandler() stats.Handler {
	return filteredOTLPStatsHandler{delegate: otelgrpc.NewServerHandler()}
}

func (h filteredOTLPStatsHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	if isSelfTelemetryContext(ctx) {
		return context.WithValue(ctx, selfTelemetryContextKey{}, true)
	}
	return h.delegate.TagRPC(ctx, info)
}

func (h filteredOTLPStatsHandler) HandleRPC(ctx context.Context, rpcStats stats.RPCStats) {
	if selfTelemetryRequest(ctx) {
		return
	}
	h.delegate.HandleRPC(ctx, rpcStats)
}

func (h filteredOTLPStatsHandler) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return h.delegate.TagConn(ctx, info)
}

func (h filteredOTLPStatsHandler) HandleConn(ctx context.Context, connStats stats.ConnStats) {
	h.delegate.HandleConn(ctx, connStats)
}

func isSelfTelemetryContext(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	for _, value := range md.Get(telemetry.SelfTelemetryHeader) {
		if value == "true" {
			return true
		}
	}
	return false
}

func selfTelemetryRequest(ctx context.Context) bool {
	marked, _ := ctx.Value(selfTelemetryContextKey{}).(bool)
	return marked
}

func (r *GRPCReceiver) ListenAndServe(addr string) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("grpc listen %s: %w", addr, err)
	}
	return r.server.Serve(lis)
}

// Serve runs the gRPC server on an already-bound listener. Safe to call from
// multiple goroutines with different listeners (e.g. one per IP family).
func (r *GRPCReceiver) Serve(lis net.Listener) error {
	return r.server.Serve(lis)
}

func (r *GRPCReceiver) Stop() {
	r.server.GracefulStop()
}

type traceServer struct {
	ptraceotlp.UnimplementedGRPCServer
	pipeline *ingestion.Pipeline
}

func (s *traceServer) Export(ctx context.Context, req ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	started := time.Now()
	self := authorizedSelfTelemetry(ctx, s.pipeline)
	if s.pipeline.ExternalIntakeStopped() && !self {
		return ptraceotlp.NewExportResponse(), ingestGRPCError(ingestion.ErrIngestClosed)
	}
	if self {
		ctx = ingestion.WithTrustedSelfTelemetry(ctx)
	}
	if err := s.pipeline.IngestTraces(ctx, req.Traces()); err != nil {
		telemetry.Catalog().RecordIngestRejected(ctx, "traces", "ingest_error")
		groups := req.Traces().ResourceSpans()
		host := ""
		if groups.Len() > 0 {
			if v, ok := groups.At(0).Resource().Attributes().Get("host.name"); ok {
				host = v.Str()
			}
		}
		logOTLPIngestFailure(ctx, "traces", err, started, host)
		return ptraceotlp.NewExportResponse(), ingestGRPCError(err)
	}
	logOTLPIngest(ctx, "traces", req.Traces().SpanCount())
	return ptraceotlp.NewExportResponse(), nil
}

type logServer struct {
	plogotlp.UnimplementedGRPCServer
	pipeline *ingestion.Pipeline
}

func (s *logServer) Export(ctx context.Context, req plogotlp.ExportRequest) (plogotlp.ExportResponse, error) {
	started := time.Now()
	self := authorizedSelfTelemetry(ctx, s.pipeline)
	if s.pipeline.ExternalIntakeStopped() && !self {
		return plogotlp.NewExportResponse(), ingestGRPCError(ingestion.ErrIngestClosed)
	}
	if self {
		ctx = ingestion.WithTrustedSelfTelemetry(ctx)
	}
	if err := s.pipeline.IngestLogs(ctx, req.Logs()); err != nil {
		telemetry.Catalog().RecordIngestRejected(ctx, "logs", "ingest_error")
		groups := req.Logs().ResourceLogs()
		host := ""
		if groups.Len() > 0 {
			if v, ok := groups.At(0).Resource().Attributes().Get("host.name"); ok {
				host = v.Str()
			}
		}
		logOTLPIngestFailure(ctx, "logs", err, started, host)
		return plogotlp.NewExportResponse(), ingestGRPCError(err)
	}
	logOTLPIngest(ctx, "logs", req.Logs().LogRecordCount())
	return plogotlp.NewExportResponse(), nil
}

type metricServer struct {
	pmetricotlp.UnimplementedGRPCServer
	pipeline *ingestion.Pipeline
}

func (s *metricServer) Export(ctx context.Context, req pmetricotlp.ExportRequest) (pmetricotlp.ExportResponse, error) {
	started := time.Now()
	self := authorizedSelfTelemetry(ctx, s.pipeline)
	if s.pipeline.ExternalIntakeStopped() && !self {
		return pmetricotlp.NewExportResponse(), ingestGRPCError(ingestion.ErrIngestClosed)
	}
	if self {
		ctx = ingestion.WithTrustedSelfTelemetry(ctx)
	}
	if err := s.pipeline.IngestMetrics(ctx, req.Metrics()); err != nil {
		telemetry.Catalog().RecordIngestRejected(ctx, "metrics", "ingest_error")
		groups := req.Metrics().ResourceMetrics()
		host := ""
		if groups.Len() > 0 {
			if v, ok := groups.At(0).Resource().Attributes().Get("host.name"); ok {
				host = v.Str()
			}
		}
		logOTLPIngestFailure(ctx, "metrics", err, started, host)
		return pmetricotlp.NewExportResponse(), ingestGRPCError(err)
	}
	logOTLPIngest(ctx, "metrics", req.Metrics().DataPointCount())
	return pmetricotlp.NewExportResponse(), nil
}

// logOTLPIngest makes received telemetry visible in Spaniel's own Logs view.
// Never log the records exported by Spaniel itself: the slog bridge would
// export that new message too and create an infinite feedback loop.
func logOTLPIngest(ctx context.Context, signal string, count int) {
	if isSelfTelemetryContext(ctx) {
		return
	}
	slog.InfoContext(ctx, "OTLP telemetry ingested", "spaniel.log.source", "receiver", "otel.signal", signal, "otel.record_count", count)
}

func logOTLPIngestFailure(ctx context.Context, signal string, err error, started time.Time, host string) {
	if isSelfTelemetryContext(ctx) {
		return
	}
	var budget time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		budget = deadline.Sub(started)
	}
	slog.ErrorContext(ctx, "OTLP telemetry ingest failed", "host.name", host, "elapsed", time.Since(started), "rpc_budget", budget, "spaniel.log.source", "receiver", "otel.signal", signal, "error", err)
}
