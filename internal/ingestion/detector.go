package ingestion

import (
	"context"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zfogg/spaniel/internal/goroutine"
	"github.com/zfogg/spaniel/internal/ingestion/detectors"
	"github.com/zfogg/spaniel/internal/ingestion/linter"
	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
	"github.com/zfogg/spaniel/internal/ws"
)

var detectorTraceLocks [64]sync.Mutex

func detectorLockIndex(traceID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(traceID))
	return int(h.Sum32() % uint32(len(detectorTraceLocks)))
}

// runDetectors runs all registered detectors on the trace identified by traceID,
// persists any issues, and broadcasts WS events for each new finding.
func runDetectors(traceID, sessionID string, store *storage.DB, hub *ws.Hub, tracer trace.Tracer) []*storage.Span {
	lock := &detectorTraceLocks[detectorLockIndex(traceID)]
	lock.Lock()
	defer lock.Unlock()
	spans, err := store.GetTraceInSessionForDetection(traceID, sessionID)
	if err != nil {
		slog.Warn("trace detector read failed", "trace_id", traceID, "error", err)
		return nil
	}
	return analyzeTrace(context.Background(), traceID, sessionID, spans, store, hub, tracer, nil)
}

// runDetectorBatch locks trace stripes in a stable order so that a bulk read
// and reconciliation cannot race another analysis of any included trace.
func (p *Pipeline) runDetectorBatch(keys []detectorKey) {
	if len(keys) == 0 {
		return
	}
	ctx, batchSpan := p.tracer.Start(context.Background(), "runDetectorBatch",
		trace.WithAttributes(attribute.Int("trace.count", len(keys))))
	defer batchSpan.End()
	var locked [len(detectorTraceLocks)]bool
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		locked[detectorLockIndex(key.traceID)] = true
		ids = append(ids, key.traceID)
	}
	for i, needed := range locked {
		if needed {
			detectorTraceLocks[i].Lock()
		}
	}
	defer func() {
		for i := len(locked) - 1; i >= 0; i-- {
			if locked[i] {
				detectorTraceLocks[i].Unlock()
			}
		}
	}()
	spans, err := p.store.GetTracesInSessionForDetection(ids, keys[0].sessionID)
	if err != nil {
		slog.Warn("trace detector batch read failed", "traces", len(keys), "error", err)
		return
	}
	byTrace := make(map[string][]*storage.Span, len(keys))
	for _, span := range spans {
		byTrace[span.TraceID] = append(byTrace[span.TraceID], span)
	}
	var reconcileTraces, keepIssues []string
	collect := func(traceID string, ids []string) {
		reconcileTraces = append(reconcileTraces, traceID)
		keepIssues = append(keepIssues, ids...)
	}
	for _, key := range keys {
		traceSpans := analyzeTrace(ctx, key.traceID, key.sessionID, byTrace[key.traceID], p.store, p.hub, p.tracer, collect)
		p.analyzeRedelivery(traceSpans)
	}
	if err := p.store.DeleteObsoleteTraceIssuesBatch(reconcileTraces, keys[0].sessionID, "timeout", keepIssues); err != nil {
		slog.Warn("trace detector batch reconciliation failed", "traces", len(reconcileTraces), "kind", "timeout", "error", err)
	}
}

func analyzeTrace(ctx context.Context, traceID, sessionID string, spans []*storage.Span, store *storage.DB, hub *ws.Hub, tracer trace.Tracer, reconcile func(string, []string)) []*storage.Span {
	if len(spans) == 0 {
		return nil
	}
	_, dspan := tracer.Start(ctx, "runDetectors",
		trace.WithAttributes(attribute.String("trace_id", traceID)))
	defer dspan.End()
	sessID := sessionID
	now := time.Now().UnixNano()
	linter.PersistStorageQueryNameLints(traceID, store, spans, now)
	linter.PersistDuplicateSpanLints(traceID, store, spans, now)
	linter.PersistChildStartsBeforeParentLints(traceID, store, spans, now)

	for _, d := range detectors.Registry() {
		if !detectors.SupportsTrace(d, spans) {
			continue
		}
		issues := d.Analyze(traceID, sessID, spans, now)
		succeeded := true
		for _, issue := range issues {
			if err := store.UpsertTraceIssue(issue); err == nil {
				telemetry.Catalog().RecordDetectorIssue(context.Background(), issue.Kind)
				goroutine.Go(func() {
					hub.Broadcast(ws.NewIssueEvent(&ws.IssuePayload{
						TraceID:     issue.TraceID,
						Kind:        issue.Kind,
						Fingerprint: issue.Fingerprint,
						Count:       issue.Count,
						WastedNs:    issue.WastedNs,
					}))
				}, "subsystem", "detectors")
			} else {
				succeeded = false
				slog.Warn("trace detector finding write failed", "trace_id", traceID, "kind", issue.Kind, "error", err)
			}
		}
		if d.Kind() == "timeout" && succeeded {
			ids := make([]string, 0, len(issues))
			for _, issue := range issues {
				ids = append(ids, issue.ID)
			}
			if reconcile != nil {
				reconcile(traceID, ids)
			} else if err := store.DeleteObsoleteTraceIssues(traceID, sessionID, d.Kind(), ids); err != nil {
				slog.Warn("trace detector reconciliation failed", "trace_id", traceID, "kind", d.Kind(), "error", err)
			}
		}
	}
	return spans
}
