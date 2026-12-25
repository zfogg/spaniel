package ingestion

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zfogg/spaniel/internal/goroutine"
	"github.com/zfogg/spaniel/internal/ingestion/detectors"
	"github.com/zfogg/spaniel/internal/ingestion/linter"
	"github.com/zfogg/spaniel/internal/querydiagnostics"
	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
	"github.com/zfogg/spaniel/internal/ws"
)

type Pipeline struct {
	policy         atomic.Pointer[ingestPolicy]
	filtered       atomic.Int64
	rejected       atomic.Int64
	externalClosed atomic.Bool
	selfToken      string
	batches        *ingestBatcher
	selfBatches    *ingestBatcher
	store          *storage.DB
	hub            *ws.Hub
	tp             *throughputCounter
	sampler        *Sampler
	limiter        *SourceLimiter

	debounce      map[detectorKey]*time.Timer
	debounceMu    sync.Mutex
	timerFlushErr error // first timer failure, protected by debounceMu
	traceBuffers  sync.Map
	traceBufferMu sync.Mutex
	// Bound diagnostic work and apply backpressure instead of discarding lints
	// or retaining an unbounded goroutine and span payload for each arrival.
	lintQueue    chan *storage.Span
	lintWorkers  sync.WaitGroup
	lintMu       sync.Mutex
	lintClosed   bool
	detectors    detectorQueue
	redeliveries redeliveryDetector

	tracer trace.Tracer

	// selfService is the service.name Spaniel uses for its own self-telemetry.
	// Batches from it are stored "quietly" (no instrumentation spans, linter, or
	// detectors) so self-monitoring doesn't feed back on itself. Empty disables.
	selfService        string
	metricSeries       *metricSeriesLimiter
	metricSeriesMu     sync.Mutex
	metricSeriesEpoch  uint64
	cardinality        cardinalityQueue
	metricEvaluationMu sync.Mutex
	metricEvaluation   [4096]metricEvaluationSlot
	poolMetrics        poolMetricQueue
	liveNotify         func()
}

// StopExternalIntake rejects new receiver calls while allowing the internal
// self-telemetry exporter to finish before the pipeline is drained.
func (p *Pipeline) StopExternalIntake() {
	p.externalClosed.Store(true)
	if p.batches != nil {
		p.batches.expedite()
	}
	if p.selfBatches != nil {
		p.selfBatches.expedite()
	}
}

func (p *Pipeline) ExternalIntakeStopped() bool { return p.externalClosed.Load() }

// SetSelfTelemetryToken is called before receivers start.
func (p *Pipeline) SetSelfTelemetryToken(token string) { p.selfToken = token }

func (p *Pipeline) IsSelfTelemetryToken(token string) bool {
	return p.selfToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(p.selfToken)) == 1
}

const (
	maxConcurrentLinters   = 2
	lintBatchSize          = 512
	maxConcurrentDetectors = 2
)

// SetSelfService configures the service.name treated as Spaniel's own
// self-telemetry; ingests from it are stored without generating new spans.
func (p *Pipeline) SetSelfService(name string) { p.selfService = name }

// SetLiveNotifier wires the server-owned footer snapshot publisher. Keeping
// this optional leaves ingestion usable in focused tests and embedders.
func (p *Pipeline) SetLiveNotifier(notify func()) { p.liveNotify = notify }

func (p *Pipeline) notifyLiveState() {
	if p.liveNotify != nil {
		p.liveNotify()
	}
}

// isSelfTraces reports whether every resource in the batch is Spaniel's own
// self-telemetry, in which case it's stored without re-instrumentation.
func (p *Pipeline) isSelfTraces(traces ptrace.Traces) bool {
	if p.selfService == "" {
		return false
	}
	rss := traces.ResourceSpans()
	if rss.Len() == 0 {
		return false
	}
	for i := 0; i < rss.Len(); i++ {
		v, ok := rss.At(i).Resource().Attributes().Get("service.name")
		if !ok || (v.Str() != p.selfService && !telemetry.IsOwnService(v.Str())) {
			return false
		}
	}
	return true
}

func (p *Pipeline) isSelfLogs(logs plog.Logs) bool {
	if p.selfService == "" {
		return false
	}
	rls := logs.ResourceLogs()
	if rls.Len() == 0 {
		return false
	}
	for i := 0; i < rls.Len(); i++ {
		v, ok := rls.At(i).Resource().Attributes().Get("service.name")
		if !ok || (v.Str() != p.selfService && !telemetry.IsOwnService(v.Str())) {
			return false
		}
	}
	return true
}

func (p *Pipeline) isSelfMetrics(md pmetric.Metrics) bool {
	if p.selfService == "" {
		return false
	}
	rms := md.ResourceMetrics()
	if rms.Len() == 0 {
		return false
	}
	for i := 0; i < rms.Len(); i++ {
		v, ok := rms.At(i).Resource().Attributes().Get("service.name")
		if !ok || (v.Str() != p.selfService && !telemetry.IsOwnService(v.Str())) {
			return false
		}
	}
	return true
}

func NewPipeline(store *storage.DB, hub *ws.Hub) *Pipeline {
	return NewPipelineWithSampler(store, hub, NewSampler(0, KeepErrors|KeepNPlusOne|KeepSlow))
}

func NewPipelineWithSampler(store *storage.DB, hub *ws.Hub, s *Sampler) *Pipeline {
	return NewPipelineFull(store, hub, s, NewSourceLimiter(0, 0))
}

func NewPipelineFull(store *storage.DB, hub *ws.Hub, s *Sampler, lim *SourceLimiter) *Pipeline {
	p := &Pipeline{
		store:        store,
		hub:          hub,
		tp:           newThroughputCounter(),
		sampler:      s,
		limiter:      lim,
		debounce:     make(map[detectorKey]*time.Timer),
		tracer:       telemetry.Tracer("ingestion"),
		metricSeries: newMetricSeriesLimiter(storage.MetricSeriesLimit),
	}
	if persisted, err := store.MetricSeriesCatalog(); err == nil {
		for _, row := range persisted {
			p.metricSeries.Seed(row.SessionID+"\x00"+row.Service+"\x00"+row.Name, row.Attributes)
		}
	}
	p.batches = newIngestBatcher(p.flush, p.notifyLiveState)
	p.batches.failureVersion = store.BatchFailureVersion
	p.batches.beginWrite = store.TryBeginIngestion
	p.batches.endWrite = store.EndIngestion
	// Self exports use a separately bounded lane: external post-commit
	// diagnostics can block on their own bounded queues, but must not prevent
	// the exporter from reaching its storage barrier.
	p.selfBatches = newIngestBatcher(p.flush, p.notifyLiveState)
	p.selfBatches.reportQueue = false
	p.selfBatches.failureVersion = store.BatchFailureVersion
	p.selfBatches.beginWrite = store.TryBeginIngestion
	p.selfBatches.endWrite = store.EndIngestion
	return p
}

// Sources returns a per-second stats snapshot for every source seen.
func (p *Pipeline) Sources() []storage.SourceStats { return p.limiter.Snapshot() }

// Throughput returns the current rolling per-second ingest rates.
func (p *Pipeline) Throughput() storage.Throughput {
	return p.tp.Throughput()
}

// DropCounters returns the sampler's drop counters for surfacing in /api/stats.
func (p *Pipeline) DropCounters() *Counters { return &p.sampler.Counters }

// flush stages a request barrier inside a shared group, or persists the group
// outside it. The db.flush span exposes the DuckDB columnar write in the
// ingestion trace (the Appender bypasses
// GORM, so it isn't covered by the storage OTel plugin).
func (p *Pipeline) flush(ctx context.Context, instrument bool) error {
	if stage := effects(ctx); stage != nil {
		stage.flushCtx = ctx
		stage.instrument = instrument
		return nil
	}
	inFlight := telemetry.Catalog()
	inFlight.AddFlushInFlight(1)
	defer inFlight.AddFlushInFlight(-1)
	started := time.Now()
	if !instrument {
		err := p.classifyFlush(p.flushStore(ctx))
		result := "ok"
		if err != nil {
			result = "error"
		}
		telemetry.Catalog().RecordFlush(ctx, result, float64(time.Since(started).Microseconds())/1000)
		return err
	}
	_, span := p.tracer.Start(ctx, "db.flush",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system.name", "duckdb")),
	)
	defer span.End()
	if err := p.classifyFlush(p.flushStore(ctx)); err != nil {
		telemetry.Catalog().RecordFlush(ctx, "error", float64(time.Since(started).Microseconds())/1000)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	telemetry.Catalog().RecordFlush(ctx, "ok", float64(time.Since(started).Microseconds())/1000)
	return nil
}

// classifyFlush maps an out-of-space write failure to ErrStorageFull and flips
// the storage into the full state so subsequent ingests are rejected (503).
func (p *Pipeline) classifyFlush(err error) error {
	if err != nil && storage.IsStorageFull(err) {
		p.store.SetFull(true)
		return storage.ErrStorageFull
	}
	return err
}

func (p *Pipeline) ingestTraces(ctx context.Context, traces ptrace.Traces) error {
	// Spaniel's own self-telemetry is stored "quietly" — no instrumentation
	// span, linter, or detectors — so self-monitoring doesn't generate new spans
	// from ingesting its own spans (which would feed back on itself).
	self := p.isSelfTraces(traces)

	// Reject when storage is full so the exporter retries (503/RESOURCE_EXHAUSTED)
	// rather than us dropping data. Self-telemetry is tiny and best-effort.
	if !self && p.store.Full() {
		telemetry.Catalog().RecordIngestStorageFull(ctx, "traces")
		return storage.ErrStorageFull
	}

	var ingestSpan trace.Span
	if self {
		ingestSpan = trace.SpanFromContext(context.Background()) // no-op span
		ctx = storage.WithoutTracing(ctx)
	} else {
		// Build OTel links to the root span of every received trace so this
		// processing span is causally connected to the application spans it
		// handles. Navigating from the ingestSpan to the app trace (or vice
		// versa) shows the full picture: app span → Spaniel collected → stored.
		var receivedLinks []trace.Link
		for i := 0; i < traces.ResourceSpans().Len(); i++ {
			rs := traces.ResourceSpans().At(i)
			for j := 0; j < rs.ScopeSpans().Len(); j++ {
				ss := rs.ScopeSpans().At(j)
				for k := 0; k < ss.Spans().Len(); k++ {
					span := ss.Spans().At(k)
					if !span.ParentSpanID().IsEmpty() {
						continue
					}
					sc := trace.NewSpanContext(trace.SpanContextConfig{
						TraceID:    trace.TraceID(span.TraceID()),
						SpanID:     trace.SpanID(span.SpanID()),
						TraceFlags: trace.FlagsSampled,
						Remote:     true,
					})
					if sc.IsValid() {
						receivedLinks = append(receivedLinks, trace.Link{SpanContext: sc})
					}
				}
			}
		}
		ctx, ingestSpan = p.tracer.Start(ctx, "IngestTraces",
			trace.WithAttributes(attribute.Int("otel.span_count", traces.SpanCount())),
			trace.WithLinks(receivedLinks...),
		)
	}
	defer p.endIngest(ctx, ingestSpan)

	// Events and links use the reserved appenders along with their span rows.
	// General-purpose SQL connections may all be occupied by dashboard reads.
	store := p.store.WithContext(ctx)

	sessionID := p.ingestSession(ctx).id

	sessionLabel := p.ingestSession(ctx).label

	spansSeen := 0
	var droppedRateLimit, droppedSampled, clockSkewFuture, clockSkewPast int
	now := time.Now().UnixNano()
	defer func() { p.tp.addSpans(spansSeen) }()

	for i := 0; i < traces.ResourceSpans().Len(); i++ {
		rs := traces.ResourceSpans().At(i)
		svcName := serviceNameFromAttrs(rs.Resource().Attributes())
		resourceJSON := mapToJSON(rs.Resource().Attributes())

		for j := 0; j < rs.ScopeSpans().Len(); j++ {
			ss := rs.ScopeSpans().At(j)
			for k := 0; k < ss.Spans().Len(); k++ {
				span := ss.Spans().At(k)

				// Clock skew detection: flag spans timestamped far in the future
				// (sender clock ahead) or more than 24h in the past (stale data).
				if startNs := int64(span.StartTimestamp()); startNs > 0 {
					const minAhead = 60_000_000_000     // 1 minute
					const maxBehind = 86400_000_000_000 // 24 hours
					if startNs > now+minAhead {
						clockSkewFuture++
					} else if now-startNs > maxBehind {
						clockSkewPast++
					}
				}

				s := &storage.Span{
					TraceID:       span.TraceID().String(),
					SpanID:        span.SpanID().String(),
					ParentSpanID:  span.ParentSpanID().String(),
					ServiceName:   svcName,
					Name:          span.Name(),
					Kind:          int(span.Kind()),
					StartNs:       int64(span.StartTimestamp()),
					EndNs:         int64(span.EndTimestamp()),
					StatusCode:    int(span.Status().Code()),
					StatusMessage: span.Status().Message(),
					Attributes:    spanAttributesJSON(span.Attributes()),
					Resource:      resourceJSON,
					SessionID:     sessionID,
					SessionLabel:  sessionLabel,
					ReceivedAt:    time.Now().UnixNano(),
					Sampled:       true,
				}

				var events []*storage.SpanEvent
				if span.Events().Len() > 0 {
					events = make([]*storage.SpanEvent, 0, span.Events().Len())
					for ei := 0; ei < span.Events().Len(); ei++ {
						ev := span.Events().At(ei)
						events = append(events, &storage.SpanEvent{
							SpanID:     s.SpanID,
							TraceID:    s.TraceID,
							SessionID:  sessionID,
							TimeNs:     int64(ev.Timestamp()),
							Name:       ev.Name(),
							Attributes: mapToJSON(ev.Attributes()),
						})
					}
				}

				var links []*storage.SpanLink
				if span.Links().Len() > 0 {
					links = make([]*storage.SpanLink, 0, span.Links().Len())
					for li := 0; li < span.Links().Len(); li++ {
						ln := span.Links().At(li)
						links = append(links, &storage.SpanLink{
							SpanID:        s.SpanID,
							TraceID:       s.TraceID,
							SessionID:     sessionID,
							LinkedTraceID: ln.TraceID().String(),
							LinkedSpanID:  ln.SpanID().String(),
							TraceState:    ln.TraceState().AsRaw(),
							Attributes:    mapToJSON(ln.Attributes()),
						})
					}
				}

				// Per-source rate limit (tracks stats regardless of RPS setting).
				spanBytes := int64(len(s.Attributes) + len(s.Resource) + len(s.Name))
				// Self-telemetry bypasses rate-limiting, buffering, and sampling —
				// it's always stored, quietly.
				if !self && !p.limiter.Allow(svcName, s.StatusCode == 2, spanBytes) {
					p.sampler.Counters.bumpSpans(1)
					droppedRateLimit++
					telemetry.Catalog().RecordIngestRateLimited(ctx, "traces", 1)
					continue
				}

				if !self && p.sampler.NeedsBuffer() {
					if err := p.bufferSpan(s.TraceID, s, events, links); err != nil {
						return err
					}
					if stage := effects(ctx); stage != nil {
						if stage.prepare == nil {
							stage.prepare = make(map[detectorKey]func() error)
						}
						key := detectorKey{s.TraceID, s.SessionID}
						stage.prepare[key] = func() error { return p.prepareBuffer(key.traceID, key.sessionID, stage) }
					} else if err := p.flushBuffer(s.TraceID, s.SessionID); err != nil {
						return err
					}
					continue
				}

				// Fast path: per-span decision.
				if !self && !p.sampler.DecideSpan(s) {
					p.sampler.Counters.bumpSpans(1)
					droppedSampled++
					telemetry.Catalog().RecordIngestSampledOut(ctx, "traces", 1)
					continue
				}

				t0 := time.Now()
				if err := store.AppendSpan(s); err != nil {
					ingestSpan.RecordError(err)
					ingestSpan.SetStatus(codes.Error, err.Error())
					return err
				}
				telemetry.Catalog().RecordStorageAppend(ctx, "spans", float64(time.Since(t0).Microseconds())/1000)
				spansSeen++
				if len(events) > 0 {
					t1 := time.Now()
					if err := store.AppendSpanEvents(events); err != nil {
						ingestSpan.RecordError(err)
						ingestSpan.SetStatus(codes.Error, err.Error())
						return err
					}
					telemetry.Catalog().RecordStorageAppend(ctx, "span_events", float64(time.Since(t1).Microseconds())/1000)
				}
				if len(links) > 0 {
					t1 := time.Now()
					if err := store.AppendSpanLinks(links); err != nil {
						ingestSpan.RecordError(err)
						ingestSpan.SetStatus(codes.Error, err.Error())
						return err
					}
					telemetry.Catalog().RecordStorageAppend(ctx, "span_links", float64(time.Since(t1).Microseconds())/1000)
				}
				if self && s.ParentSpanID == "" {
					// Self-observability must not use the normal "span" event: the
					// browser invalidates that event by refetching /api/traces, which
					// would generate another self trace. Send a complete list row so
					// the browser can patch its cache without an HTTP request instead.
					p.broadcast(ctx, ws.NewSelfTraceEvent(&ws.SelfTracePayload{
						TraceID:      s.TraceID,
						ServiceName:  s.ServiceName,
						Name:         s.Name,
						Attributes:   s.Attributes,
						StatusCode:   s.StatusCode,
						StartNs:      s.StartNs,
						EndNs:        s.EndNs,
						DurationNs:   s.DurationNs,
						SessionID:    s.SessionID,
						SessionLabel: s.SessionLabel,
						SpanCount:    1,
						IssueKinds:   []string{},
					}))
				}
				if self {
					p.broadcast(ctx, ws.NewSelfSpanEvent(&ws.SelfSpanPayload{
						TraceID:       s.TraceID,
						SpanID:        s.SpanID,
						ParentSpanID:  s.ParentSpanID,
						ServiceName:   s.ServiceName,
						Name:          s.Name,
						Kind:          s.Kind,
						StartNs:       s.StartNs,
						EndNs:         s.EndNs,
						DurationNs:    s.DurationNs,
						StatusCode:    s.StatusCode,
						StatusMessage: s.StatusMessage,
						Attributes:    s.Attributes,
						Resource:      s.Resource,
						SessionID:     s.SessionID,
						SessionLabel:  s.SessionLabel,
						ReceivedAt:    s.ReceivedAt,
						Events:        []any{},
						Links:         []any{},
					}))
				}
				if !self {
					p.afterPersist(ctx, func() { p.scheduleLint(s) })
				}
				if !self {
					spanRow := &ws.SelfSpanPayload{
						TraceID: s.TraceID, SpanID: s.SpanID, ParentSpanID: s.ParentSpanID,
						ServiceName: s.ServiceName, Name: s.Name, Kind: s.Kind,
						StartNs: s.StartNs, EndNs: s.EndNs, DurationNs: s.EndNs - s.StartNs,
						StatusCode: s.StatusCode, StatusMessage: s.StatusMessage,
						Attributes: s.Attributes, Resource: s.Resource,
						SessionID: s.SessionID, SessionLabel: s.SessionLabel, ReceivedAt: s.ReceivedAt,
						Events: asAnySlice(events), Links: asAnySlice(links),
					}
					var traceRow *ws.SelfTracePayload
					if s.ParentSpanID == "" {
						traceRow = &ws.SelfTracePayload{
							TraceID: s.TraceID, ServiceName: s.ServiceName, Name: s.Name,
							Attributes: s.Attributes, StatusCode: s.StatusCode,
							StartNs: s.StartNs, EndNs: s.EndNs, DurationNs: s.EndNs - s.StartNs,
							SessionID: s.SessionID, SessionLabel: s.SessionLabel,
							SpanCount: 1, IssueKinds: []string{},
						}
					}
					p.broadcast(ctx, ws.NewSpanEvent(&ws.SpanPayload{
						TraceID:     s.TraceID,
						SpanID:      s.SpanID,
						ServiceName: s.ServiceName,
						Name:        s.Name,
						DurationNs:  s.EndNs - s.StartNs,
						StatusCode:  s.StatusCode,
						SessionID:   sessionID,
						Row:         spanRow,
						Trace:       traceRow,
					}))
				}
				if !self {
					p.afterPersist(ctx, func() { p.scheduleDetectors(s.TraceID, s.SessionID) })
				}
			}
		}
	}
	// Stage this request's shared flush barrier so reads-after-ingest
	// (API queries, the post-debounce detectors) observe them.
	if err := p.flush(ctx, !self); err != nil {
		ingestSpan.RecordError(err)
		ingestSpan.SetStatus(codes.Error, err.Error())
		return err
	}
	if !self && spansSeen > 0 {
		p.notifyPersisted(ctx)
	}
	p.afterPersist(ctx, func() { telemetry.Catalog().RecordIngest(ctx, "traces", "accepted", int64(spansSeen)) })
	if droppedRateLimit+droppedSampled > 0 {
		telemetry.Catalog().RecordIngest(ctx, "traces", "dropped", int64(droppedRateLimit+droppedSampled))
	}
	ingestSpan.SetAttributes(attribute.Int("ingest.stored_count", spansSeen))
	if droppedRateLimit > 0 || droppedSampled > 0 {
		ingestSpan.AddEvent("spans.dropped", trace.WithAttributes(
			attribute.Int("dropped.rate_limited", droppedRateLimit),
			attribute.Int("dropped.sampled", droppedSampled),
		))
	}
	if clockSkewFuture > 0 || clockSkewPast > 0 {
		ingestSpan.AddEvent("spans.clock_skew", trace.WithAttributes(
			attribute.Int("skew.future_count", clockSkewFuture),
			attribute.Int("skew.past_24h_count", clockSkewPast),
		))
	}
	return nil
}

func (p *Pipeline) ingestLogs(ctx context.Context, logs plog.Logs) error {
	self := p.isSelfLogs(logs)
	if !self && p.store.Full() {
		telemetry.Catalog().RecordIngestStorageFull(ctx, "logs")
		return storage.ErrStorageFull
	}
	var ingestSpan trace.Span
	if self {
		ingestSpan = trace.SpanFromContext(context.Background())
		ctx = storage.WithoutTracing(ctx)
	} else {
		ctx, ingestSpan = p.tracer.Start(ctx, "IngestLogs",
			trace.WithAttributes(attribute.Int("otel.log_record_count", logs.LogRecordCount())))
	}
	defer p.endIngest(ctx, ingestSpan)

	sessionID := p.ingestSession(ctx).id

	logsSeen := 0
	defer func() { p.tp.addLogs(logsSeen) }()

	for i := 0; i < logs.ResourceLogs().Len(); i++ {
		rl := logs.ResourceLogs().At(i)
		svcName := serviceNameFromAttrs(rl.Resource().Attributes())
		resource := mapToJSON(rl.Resource().Attributes())

		for j := 0; j < rl.ScopeLogs().Len(); j++ {
			sl := rl.ScopeLogs().At(j)
			for k := 0; k < sl.LogRecords().Len(); k++ {
				lr := sl.LogRecords().At(k)

				if !self && !p.sampler.DecideLog() {
					p.sampler.Counters.bumpLogs(1)
					telemetry.Catalog().RecordIngestSampledOut(ctx, "logs", 1)
					continue
				}

				l := &storage.Log{
					TimestampNs: int64(lr.Timestamp()),
					TraceID:     lr.TraceID().String(),
					SpanID:      lr.SpanID().String(),
					Severity:    int(lr.SeverityNumber()),
					Body:        lr.Body().AsString(),
					Attributes:  mapToJSON(lr.Attributes()),
					Resource:    resource,
					ServiceName: svcName,
					SessionID:   sessionID,
					ReceivedAt:  time.Now().UnixNano(),
				}

				t0 := time.Now()
				if err := p.store.AppendLog(l); err != nil {
					ingestSpan.RecordError(err)
					ingestSpan.SetStatus(codes.Error, err.Error())
					return err
				}
				telemetry.Catalog().RecordStorageAppend(ctx, "logs", float64(time.Since(t0).Microseconds())/1000)
				logsSeen++
				if self {
					p.broadcast(ctx, ws.NewSelfLogEvent(&ws.SelfLogPayload{
						TimestampNs: l.TimestampNs,
						TraceID:     l.TraceID,
						SpanID:      l.SpanID,
						Severity:    l.Severity,
						Body:        l.Body,
						Attributes:  l.Attributes,
						ServiceName: l.ServiceName,
						SessionID:   l.SessionID,
						ReceivedAt:  l.ReceivedAt,
					}))
				}
				if !self {
					p.broadcast(ctx, ws.NewLogEvent(&ws.LogPayload{
						TraceID:     l.TraceID,
						SpanID:      l.SpanID,
						Severity:    l.Severity,
						Body:        l.Body,
						ServiceName: l.ServiceName,
						SessionID:   l.SessionID,
						Row: &ws.SelfLogPayload{
							TimestampNs: l.TimestampNs, TraceID: l.TraceID, SpanID: l.SpanID,
							Severity: l.Severity, Body: l.Body, Attributes: l.Attributes,
							ServiceName: l.ServiceName, SessionID: l.SessionID, ReceivedAt: l.ReceivedAt,
						},
					}))
				}
			}
		}
	}
	if err := p.flush(ctx, !self); err != nil {
		ingestSpan.RecordError(err)
		ingestSpan.SetStatus(codes.Error, err.Error())
		return err
	}
	if !self && logsSeen > 0 {
		p.notifyPersisted(ctx)
	}
	p.afterPersist(ctx, func() { telemetry.Catalog().RecordIngest(ctx, "logs", "accepted", int64(logsSeen)) })
	ingestSpan.SetAttributes(attribute.Int("ingest.stored_count", logsSeen))
	return nil
}

func (p *Pipeline) ingestMetrics(ctx context.Context, md pmetric.Metrics) error {
	self := p.isSelfMetrics(md)
	if !self && p.store.Full() {
		telemetry.Catalog().RecordIngestStorageFull(ctx, "metrics")
		return storage.ErrStorageFull
	}
	var ingestSpan trace.Span
	if self {
		ingestSpan = trace.SpanFromContext(context.Background())
		ctx = storage.WithoutTracing(ctx)
	} else {
		ctx, ingestSpan = p.tracer.Start(ctx, "IngestMetrics",
			trace.WithAttributes(attribute.Int("otel.metric_point_count", md.DataPointCount())))
	}
	defer p.endIngest(ctx, ingestSpan)
	t0 := time.Now()
	err := p.ingestMetricsTree(ctx, md, p.ingestSession(ctx).id, self)
	if err == nil {
		err = p.flush(ctx, !self)
	}
	if err == nil && !self && md.DataPointCount() > 0 {
		p.notifyPersisted(ctx)
	}
	telemetry.Catalog().RecordStorageAppend(ctx, "metrics", float64(time.Since(t0).Microseconds())/1000)
	if err != nil {
		ingestSpan.RecordError(err)
		ingestSpan.SetStatus(codes.Error, err.Error())
	}
	result := "accepted"
	if err != nil {
		result = "dropped"
	}
	p.afterPersist(ctx, func() { telemetry.Catalog().RecordIngest(ctx, "metrics", result, int64(md.DataPointCount())) })
	return err
}

func (p *Pipeline) scheduleDetectors(traceID, sessionID string) {
	key := detectorKey{traceID, sessionID}
	p.debounceMu.Lock()
	defer p.debounceMu.Unlock()
	if old := p.debounce[key]; old != nil {
		old.Stop()
	} else if len(p.debounce) >= maxPendingDetectors {
		// Apply bounded backpressure instead of silently discarding analysis.
		// Holding debounceMu also bounds timer callbacks waiting to enqueue.
		p.scheduleDetectorRun(traceID, sessionID)
		return
	}
	// A timer that has already fired must not delete or run a newer timer.
	var timer *time.Timer
	timer = time.AfterFunc(500*time.Millisecond, func() {
		p.debounceMu.Lock()
		if p.debounce[key] != timer {
			p.debounceMu.Unlock()
			return
		}
		if p.sampler.NeedsBuffer() {
			if err := p.flushBuffer(traceID, sessionID); err != nil {
				if p.timerFlushErr == nil {
					p.timerFlushErr = fmt.Errorf("tail-sampling timer flush for trace %s: %w", traceID, err)
				}
				slog.Error("tail-sampling timer flush failed", "trace_id", traceID, "session_id", sessionID, "error", err)
			}
		} else {
			p.scheduleDetectorRun(traceID, sessionID)
		}
		delete(p.debounce, key)
		telemetry.Catalog().SetDetectorDebounceDepth(len(p.debounce))
		p.debounceMu.Unlock()
	})
	p.debounce[key] = timer
	telemetry.Catalog().SetDetectorDebounceDepth(len(p.debounce))
}

const maxBufferSpansPerTrace = 10_000

type pendingSpan struct {
	span   *storage.Span
	events []*storage.SpanEvent
	links  []*storage.SpanLink
}

func asAnySlice[T any](items []*T) []any {
	result := make([]any, len(items))
	for i, item := range items {
		result[i] = item
	}
	return result
}

type traceBuffer struct {
	mu       sync.Mutex
	entries  []*pendingSpan
	services map[string]struct{}
}

func (p *Pipeline) bufferSpan(traceID string, s *storage.Span, events []*storage.SpanEvent, links []*storage.SpanLink) error {
	p.traceBufferMu.Lock()
	defer p.traceBufferMu.Unlock()
	val, _ := p.traceBuffers.LoadOrStore(detectorKey{traceID, s.SessionID}, &traceBuffer{services: map[string]struct{}{}})
	buf := val.(*traceBuffer)
	buf.mu.Lock()
	defer buf.mu.Unlock()
	if len(buf.entries) >= maxBufferSpansPerTrace {
		return ErrIngestBusy
	}
	buf.entries = append(buf.entries, &pendingSpan{span: s, events: events, links: links})
	buf.services[s.ServiceName] = struct{}{}
	return nil
}

func (p *Pipeline) flushBuffer(traceID, sessionID string) error {
	return p.prepareBuffer(traceID, sessionID, nil)
}

func (p *Pipeline) prepareBuffer(traceID, sessionID string, stage *batchEffects) error {
	p.traceBufferMu.Lock()
	val, ok := p.traceBuffers.LoadAndDelete(detectorKey{traceID, sessionID})
	if !ok {
		p.traceBufferMu.Unlock()
		return nil
	}
	buf := val.(*traceBuffer)
	buf.mu.Lock()
	entries := buf.entries
	services := buf.services
	buf.mu.Unlock()
	p.traceBufferMu.Unlock()

	if len(entries) == 0 {
		return nil
	}

	spans := make([]*storage.Span, len(entries))
	for i, e := range entries {
		spans[i] = e.span
	}

	now := time.Now().UnixNano()
	// Run N+1 detection inline (pre-storage) to inform the sampler.
	issues := new(detectors.N1Detector).Analyze(traceID, sessionID, spans, now)

	serviceP95 := map[string]int64{}
	if p.sampler.alwaysKeep&KeepSlow != 0 {
		for svc := range services {
			if p95, err := p.store.GetServiceP95(svc); err == nil {
				serviceP95[svc] = p95
			}
		}
	}

	if !p.sampler.DecideTrace(spans, len(issues) > 0, serviceP95) {
		p.sampler.Counters.bumpSpans(int64(len(entries)))
		return nil
	}

	// Accept: store all spans.
	var accepted []*pendingSpan
	for _, e := range entries {
		if err := p.store.AppendSpan(e.span); err != nil {
			return err
		}
		p.tp.addSpans(1)
		if len(e.events) > 0 {
			if err := p.store.AppendSpanEvents(e.events); err != nil {
				return err
			}
		}
		if len(e.links) > 0 {
			if err := p.store.AppendSpanLinks(e.links); err != nil {
				return err
			}
		}
		accepted = append(accepted, e)
	}

	// A shared ingest group has one durability barrier for every trace. Only
	// publish its effects after that barrier succeeds.
	if stage == nil {
		if err := p.classifyFlush(p.store.FlushBatch()); err != nil {
			return err
		}
	}
	publish := func() {
		for _, e := range accepted {
			sp := e.span // capture for goroutine closure
			p.scheduleLint(sp)
			spanRow := &ws.SelfSpanPayload{
				TraceID: sp.TraceID, SpanID: sp.SpanID, ParentSpanID: sp.ParentSpanID,
				ServiceName: sp.ServiceName, Name: sp.Name, Kind: sp.Kind,
				StartNs: sp.StartNs, EndNs: sp.EndNs, DurationNs: sp.EndNs - sp.StartNs,
				StatusCode: sp.StatusCode, StatusMessage: sp.StatusMessage,
				Attributes: sp.Attributes, Resource: sp.Resource,
				SessionID: sp.SessionID, SessionLabel: sp.SessionLabel, ReceivedAt: sp.ReceivedAt,
				Events: asAnySlice(e.events), Links: asAnySlice(e.links),
			}
			var traceRow *ws.SelfTracePayload
			if sp.ParentSpanID == "" {
				traceRow = &ws.SelfTracePayload{
					TraceID: sp.TraceID, ServiceName: sp.ServiceName, Name: sp.Name,
					Attributes: sp.Attributes, StatusCode: sp.StatusCode,
					StartNs: sp.StartNs, EndNs: sp.EndNs, DurationNs: sp.EndNs - sp.StartNs,
					SessionID: sp.SessionID, SessionLabel: sp.SessionLabel,
					SpanCount: 1, IssueKinds: []string{},
				}
			}
			p.hub.Broadcast(ws.NewSpanEvent(&ws.SpanPayload{
				TraceID:     e.span.TraceID,
				SpanID:      e.span.SpanID,
				ServiceName: e.span.ServiceName,
				Name:        e.span.Name,
				DurationNs:  e.span.EndNs - e.span.StartNs,
				StatusCode:  e.span.StatusCode,
				SessionID:   e.span.SessionID,
				Row:         spanRow,
				Trace:       traceRow,
			}))
		}
		p.notifyLiveState()
		// The inline N+1 result only decides sampling. Analyze the persisted tree
		// once for all findings, including across earlier accepted batches.
		if len(accepted) > 0 {
			p.scheduleDetectorRun(traceID, sessionID)
		}
	}
	if stage != nil {
		stage.after = append(stage.after, publish)
	} else {
		publish()
	}
	return nil
}

func (p *Pipeline) scheduleLint(s *storage.Span) {
	p.lintMu.Lock()
	defer p.lintMu.Unlock()
	if p.lintClosed {
		return
	}
	if p.lintQueue == nil {
		p.lintQueue = make(chan *storage.Span, 1024)
		for range maxConcurrentLinters {
			p.lintWorkers.Add(1)
			goroutine.Go(func() {
				defer p.lintWorkers.Done()
				for first := range p.lintQueue {
					spans := []*storage.Span{first}
				collect:
					for len(spans) < lintBatchSize {
						select {
						case span, ok := <-p.lintQueue:
							if !ok {
								break collect
							}
							spans = append(spans, span)
						default:
							break collect
						}
					}
					telemetry.AdjustLintQueue(-int64(len(spans)))
					linter.LintSpans(spans, p.store, p.tracer)
				}
			}, "subsystem", "linter")
		}
	}
	// Keep the lock through the send so Close cannot close the queue while an
	// accepted span is being admitted. Workers do not need this lock to drain.
	telemetry.AdjustLintQueue(1)
	p.lintQueue <- s
}

func (p *Pipeline) scheduleDetectorRun(traceID, sessionID string) {
	p.detectors.enqueue(detectorKey{traceID, sessionID}, p.runDetectorBatch)
}

func serviceNameFromAttrs(attrs pcommon.Map) string {
	if v, ok := attrs.Get("service.name"); ok {
		return v.AsString()
	}
	return "unknown_service"
}

func mapToJSON(m pcommon.Map) string {
	raw := make(map[string]any, m.Len())
	m.Range(func(k string, v pcommon.Value) bool {
		raw[k] = v.AsRaw()
		return true
	})
	b, _ := json.Marshal(raw)
	return string(b)
}

func spanAttributesJSON(m pcommon.Map) string {
	raw := m.AsRaw()
	querydiagnostics.Normalize(raw)
	b, _ := json.Marshal(raw)
	return string(b)
}

func extractAttrString(attrsJSON, key string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(attrsJSON), &m); err != nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	buf := [20]byte{}
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}
