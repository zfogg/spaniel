package ingestion

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// TestIngestLintBurstCPUBudget guards against high-CPU regressions when
// sustained OTLP trace batches trigger lint warnings on every span.
// At 512 spans/sec, Spaniel must stay well below 20% of a single core
// (< 0.4ms CPU per span, including background linting and detection).
func TestIngestLintBurstCPUBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CPU budget test in -short mode")
	}
	if raceDetectorEnabled {
		t.Skip("skipping strict CPU budget assertion under -race instrumentation")
	}
	db, err := storage.Open(filepath.Join(t.TempDir(), "cpu-budget.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	p := NewPipeline(db, ws.NewHub())

	const (
		batches        = 20
		tracesPerBatch = 128 // 4 spans/trace = 512 spans/batch (10,240 spans total)
		spansPerTrace  = 4
		totalSpans     = batches * tracesPerBatch * spansPerTrace
	)

	// Pre-build payloads so protobuf construction is excluded from the CPU measurement.
	payloads := make([]ptrace.Traces, batches)
	now := time.Now().UnixNano()
	for b := range batches {
		tr := ptrace.NewTraces()
		rs := tr.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", "zdirstat-server")
		ss := rs.ScopeSpans().AppendEmpty()
		for i := range tracesPerBatch {
			var tid pcommon.TraceID
			tid[0] = byte(b + 1)
			tid[1] = byte(i + 1)
			tid[15] = 1
			var rootID pcommon.SpanID
			rootID[0] = byte(b + 1)
			rootID[1] = byte(i + 1)
			rootID[7] = 1

			root := ss.Spans().AppendEmpty()
			root.SetTraceID(tid)
			root.SetSpanID(rootID)
			root.SetName("zdirstat.sqlite.read.open")
			root.SetKind(ptrace.SpanKindServer)
			root.Attributes().PutStr("operation.outcome", "success")
			root.Attributes().PutStr("zdirstat.mode", "daemon")
			root.SetStartTimestamp(pcommon.Timestamp(now))
			root.SetEndTimestamp(pcommon.Timestamp(now + 1_000_000))

			for c := 1; c < spansPerTrace; c++ {
				var cid pcommon.SpanID
				cid[0] = byte(b + 1)
				cid[1] = byte(i + 1)
				cid[7] = byte(c + 1)
				child := ss.Spans().AppendEmpty()
				child.SetTraceID(tid)
				child.SetSpanID(cid)
				child.SetParentSpanID(rootID)
				child.SetName("sqlite.query")
				child.SetKind(ptrace.SpanKindClient)
				child.Attributes().PutStr("db.system.name", "sqlite")
				child.SetStartTimestamp(pcommon.Timestamp(now + int64(c)*300_000))
				child.SetEndTimestamp(pcommon.Timestamp(now + int64(c)*300_000 + 200_000))
			}
		}
		payloads[b] = tr
	}

	cpuStart := processCPUTime()
	wallStart := time.Now()

	// Send batches concurrently in groups of 4 so ingestBatcher hits batchRows
	// without sleeping for batchWindow.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for b := range batches {
		sem <- struct{}{}
		wg.Add(1)
		go func(tr ptrace.Traces) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := p.IngestTraces(context.Background(), tr); err != nil {
				t.Errorf("IngestTraces: %v", err)
			}
		}(payloads[b])
	}
	wg.Wait()
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	cpuElapsed := processCPUTime() - cpuStart
	wallElapsed := time.Since(wallStart)
	cpuPerSpan := cpuElapsed / totalSpans

	t.Logf("ingested %d spans in %v wall, %v CPU (%v/span)", totalSpans, wallElapsed, cpuElapsed, cpuPerSpan)

	const maxCPUPerSpan = 250 * time.Microsecond // 512 spans/s => < 12.8% of 1 core
	if cpuPerSpan > maxCPUPerSpan {
		t.Fatalf("CPU per span = %v (> %v budget); 512 spans/s would use %.1f%% CPU",
			cpuPerSpan, maxCPUPerSpan, float64(cpuPerSpan*512)/float64(time.Second)*100)
	}
}
