package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zfogg/spaniel/internal/goroutine"
	"github.com/zfogg/spaniel/internal/ingestion/detectors"
	"github.com/zfogg/spaniel/internal/storage"
	"go.opentelemetry.io/otel/trace"
)

const metricSeriesLimit = storage.MetricSeriesLimit

// Only immutable stream identities cross the durability barrier. Never
// retain the exporting request, its pdata or its cancellation deadline.
type cardinalityQueue struct {
	mu      sync.Mutex
	jobs    chan func(context.Context)
	cancel  context.CancelFunc
	closed  bool
	workers sync.WaitGroup
}

func (q *cardinalityQueue) submit(job func(context.Context)) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if q.jobs == nil {
		jobs := make(chan func(context.Context), 4096)
		ctx, cancel := context.WithCancel(context.Background())
		q.jobs, q.cancel = jobs, cancel
		q.workers.Add(1)
		goroutine.Go(func() {
			defer q.workers.Done()
			for run := range jobs {
				if ctx.Err() != nil {
					return
				}
				run(ctx)
			}
		}, "subsystem", "metric-cardinality")
	}
	select {
	case q.jobs <- job:
		return true
	default:
		// Diagnostic only. A subsequent evaluation can read the same durable history.
		slog.Warn("metric cardinality queue full")
		return false
	}
}

func (q *cardinalityQueue) stop() {
	q.mu.Lock()
	if !q.closed && q.jobs != nil {
		q.cancel()
		close(q.jobs)
		q.jobs = nil
	}
	q.closed = true
	q.mu.Unlock()
}

// Spend the query budget only while the database is serving. The one
// diagnostic worker waits without opening a connection during a rewrite.
func waitForDiagnosticSlot(ctx context.Context, begin func() bool) bool {
	for ctx.Err() == nil {
		if begin() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return false
}

type metricEvaluationSlot struct {
	key uint64
	at  int64
}

type metricCardinalityStream struct {
	session, service, name string
}

func metricEvaluationKey(session, service, name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(session))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(service))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(name))
	key := h.Sum64()
	if key == 0 {
		return 1
	}
	return key
}

// A fixed-size throttle bounds diagnostic work independently of stream count.
// Open addressing keeps hash collisions from permanently hiding busy streams.
// Per-batch coalescing avoids queuing redundant post-persist checks, while the
// cooldown slot is reserved only after the batch is durable and the diagnostic
// queue accepts the job.
func (p *Pipeline) scheduleMetricCardinality(ctx context.Context, session, service, name string) {
	if stage := effects(ctx); stage != nil {
		stream := metricCardinalityStream{session: session, service: service, name: name}
		if _, seen := stage.cardinalitySeen[stream]; seen {
			return
		}
		if len(stage.cardinalitySeen) >= len(p.metricEvaluation) {
			return
		}
		if stage.cardinalitySeen == nil {
			stage.cardinalitySeen = make(map[metricCardinalityStream]struct{})
		}
		stage.cardinalitySeen[stream] = struct{}{}
	}
	epoch := p.store.MetricCatalogEpoch()
	parentSpan := trace.SpanContextFromContext(ctx)
	p.afterPersist(ctx, func() {
		p.admitMetricCardinality(session, service, name, epoch, parentSpan)
	})
}

func (p *Pipeline) admitMetricCardinality(session, service, name string, epoch uint64, parentSpan trace.SpanContext) bool {
	if p.store.MetricCatalogEpoch() != epoch {
		return false
	}
	key := metricEvaluationKey(session, service, name)
	now := time.Now().UnixNano()
	p.metricEvaluationMu.Lock()
	defer p.metricEvaluationMu.Unlock()
	available := -1
	for offset := range p.metricEvaluation {
		i := int((key + uint64(offset)) % uint64(len(p.metricEvaluation)))
		slot := p.metricEvaluation[i]
		if slot.key == key {
			if now >= slot.at && now-slot.at < int64(time.Minute) {
				return false
			}
			available = i
			break
		}
		if available < 0 && (slot.key == 0 || now < slot.at || now-slot.at >= int64(time.Minute)) {
			available = i
		}
	}
	if available < 0 {
		return false
	}
	if !p.cardinality.submit(func(worker context.Context) {
		if !waitForDiagnosticSlot(worker, p.store.TryBeginIngestion) {
			return
		}
		defer p.store.EndIngestion()
		if p.store.MetricCatalogEpoch() != epoch {
			return
		}
		diagnosticCtx := worker
		if parentSpan.IsValid() {
			diagnosticCtx = trace.ContextWithSpanContext(worker, parentSpan)
		}
		diagnostic, cancel := context.WithTimeout(diagnosticCtx, 30*time.Second)
		defer cancel()
		p.evaluateMetricCardinality(diagnostic, session, service, name, now)
	}) {
		return false
	}
	p.metricEvaluation[available] = metricEvaluationSlot{key: key, at: now}
	return true
}

func (p *Pipeline) evaluateMetricCardinality(ctx context.Context, session, service, name string, now int64) {
	p.evaluateMetricCardinalityWithLimit(ctx, session, service, name, now, metricSeriesLimit)
}

func (p *Pipeline) evaluateMetricCardinalityWithLimit(ctx context.Context, session, service, name string, now int64, limit int) {
	store := p.store.WithContext(ctx)
	history, err := store.ObserveMetricAdmissions(session, service, name, now, limit)
	if err != nil {
		slog.Warn("metric cardinality history read failed", "error", err)
		return
	}
	if len(history.Series) > limit {
		return
	}
	e := detectors.CardinalityEvidence{Active: len(history.Series), Limit: limit, StartedAt: history.StartedAtNs, Now: now}
	keys := map[string]struct{}{}
	for _, row := range history.Series {
		if row.AdmittedAtNs != nil {
			t := *row.AdmittedAtNs
			if t >= now-int64(time.Hour) && t < now-int64(30*time.Minute) {
				e.OlderHalf++
			}
			if t >= now-int64(30*time.Minute) && t <= now {
				e.NewerHalf++
			}
		}
		var attrs map[string]json.RawMessage
		if json.Unmarshal([]byte(row.SeriesAttributes), &attrs) == nil {
			for key := range attrs {
				keys[key] = struct{}{}
			}
		}
	}
	result := detectors.EvaluateCardinality(e)
	if result.Status != "growth" && result.Status != "approaching_limit" {
		return
	}
	keyList := make([]string, 0, len(keys))
	for key := range keys {
		keyList = append(keyList, key)
	}
	sort.Strings(keyList)
	id := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", session, service, name, result.Status, history.StartedAtNs)))
	query := url.Values{"session": {session}, "service": {service}, "metric": {name}}
	err = store.RecordNotification(&storage.NotificationRecord{Source: "issue", SourceID: fmt.Sprintf("%x", id), Severity: "warning", Title: "Metric cardinality " + strings.ReplaceAll(result.Status, "_", " "), Body: fmt.Sprintf("%s / %s: %d series, %d admitted in the last hour (%d then %d); limit %d. Attribute keys: %s", service, name, e.Active, result.Growth, e.OlderHalf, e.NewerHalf, e.Limit, strings.Join(keyList, ", ")), Link: "/metrics?" + query.Encode(), DedupeKey: fmt.Sprintf("metric-cardinality:%x", id), CreatedAt: now})
	if err != nil {
		slog.Warn("metric cardinality finding write failed", "error", err)
	}
}
