package ingestion

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
	"github.com/zfogg/spaniel/internal/ws"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type slowSelfTraceServer struct {
	ptraceotlp.UnimplementedGRPCServer
	pipeline *Pipeline
}

func TestSelfTimingOperationsRemainDistinctInStorage(t *testing.T) {
	db := openTestDB(t)
	p := testPipeline(t, db, ws.NewHub())
	p.SetSelfService("spaniel-self-test")
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("service.name", "spaniel-self-test")
	m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	m.SetName("spaniel.ingest.self.duration")
	points := m.SetEmptyHistogram().DataPoints()
	for _, operation := range []string{"queue", "flush"} {
		point := points.AppendEmpty()
		point.Attributes().PutStr("operation", operation)
		point.Attributes().PutStr("result", "ok")
		point.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
		point.SetCount(1)
		point.SetSum(1)
	}
	if err := p.IngestMetrics(WithTrustedSelfTelemetry(context.Background()), md); err != nil {
		t.Fatal(err)
	}
	rows, err := db.GetMetricSeries(storage.MetricSeriesFilter{Name: "spaniel.ingest.self.duration"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("points = %d, error = %v", len(rows), err)
	}
	if rows[0].SeriesAttributes == rows[1].SeriesAttributes || !strings.Contains(rows[0].SeriesAttributes+rows[1].SeriesAttributes, `"operation"`) {
		t.Fatalf("self timing operations collapsed: %q, %q", rows[0].SeriesAttributes, rows[1].SeriesAttributes)
	}
}

func (s *slowSelfTraceServer) Export(ctx context.Context, req ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	err := s.pipeline.IngestTraces(WithTrustedSelfTelemetry(ctx), req.Traces())
	return ptraceotlp.NewExportResponse(), err
}

func TestSelfExportDeadlineCanPrecedeCommittedFlush(t *testing.T) {
	previousProvider := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(provider)
	telemetry.InitMetrics()
	t.Cleanup(func() {
		otel.SetMeterProvider(previousProvider)
		telemetry.InitMetrics()
		_ = provider.Shutdown(context.Background())
	})
	db := openTestDB(t)
	p := closeTestPipeline(t, NewPipeline(db, ws.NewHub()))
	p.SetSelfService("spaniel-self-test")
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	flush := p.selfBatches.flush
	p.selfBatches.flush = func(ctx context.Context, instrument bool) error {
		close(started)
		<-release
		return flush(ctx, instrument)
	}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	ptraceotlp.RegisterGRPCServer(server, &slowSelfTraceServer{pipeline: p})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///self-test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return listener.Dial()
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	td := makeTraces("spaniel-self-test", func(spans ptrace.ScopeSpans) {
		putSpan(spans, "d", "1", "", "slow-self-export", ptrace.SpanKindInternal, nil)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := ptraceotlp.NewGRPCClient(conn).Export(ctx, ptraceotlp.NewExportRequestFromTraces(td))
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("self export did not reach its storage barrier")
	}
	if err := <-result; status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("client error = %v, want deadline exceeded", err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := p.selfBatches.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	if spans, err := db.GetTrace(id); err != nil || len(spans) != 1 {
		t.Fatalf("started flush did not persist after client timeout: spans=%d err=%v", len(spans), err)
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	stages := map[string]bool{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "spaniel.ingest.self.duration" {
				continue
			}
			if histogram, ok := m.Data.(metricdata.Histogram[float64]); ok {
				for _, point := range histogram.DataPoints {
					stage, _ := point.Attributes.Value(attribute.Key("operation"))
					stages[stage.AsString()] = true
				}
			}
		}
	}
	for _, stage := range []string{"queue", "write", "flush"} {
		if !stages[stage] {
			t.Errorf("missing self ingestion stage %q in %v", stage, stages)
		}
	}
}
