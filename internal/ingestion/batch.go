package ingestion

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zfogg/spaniel/internal/telemetry"
	"github.com/zfogg/spaniel/internal/ws"
)

// These limits cover queued AND executing exports. Bytes are protobuf size,
// not a claim about the Go heap size of decoded pdata or HTTP request bodies.
const (
	batchWindow   = time.Second
	batchRows     = 4096
	batchBytes    = 4 << 20
	queueRequests = 256
	queueBytes    = 64 << 20
)

var (
	ErrIngestTooLarge    = errors.New("export exceeds configured ingestion request limit")
	ErrIngestBusy        = errors.New("ingestion queue capacity exceeded; retry export")
	ErrIngestMaintenance = errors.New("storage retention maintenance in progress; retry export")
	ErrIngestClosed      = errors.New("ingestion is shutting down; retry export")
	ErrIngestWrite       = errors.New("ingestion write failed; retry export")
)

type batchWork struct {
	ctx         context.Context
	run         func(context.Context) error
	rows, bytes int
	queued      time.Time
	done        chan struct{}
	err         error
	started     bool
	finished    bool
	immediate   bool
}

// The worker is lazy and exits when idle, so embedders need not maintain an
// idle goroutine. All ownership transitions, including cancellation, use mu.
type ingestBatcher struct {
	limitRequests, limitBytes int
	mu                        sync.Mutex
	pending                   []*batchWork
	requests, bytes           int
	running, closed, draining bool
	wake                      chan struct{}
	idle                      chan struct{}
	window                    time.Duration
	flush                     func(context.Context, bool) error
	failureVersion            func() uint64
	beginWrite                func() bool
	endWrite                  func()
	notify                    func()
	reportQueue               bool
}

func newIngestBatcher(flush func(context.Context, bool) error, notify func()) *ingestBatcher {
	return &ingestBatcher{wake: make(chan struct{}, 1), window: batchWindow, limitRequests: queueRequests, limitBytes: queueBytes, flush: flush, notify: notify, reportQueue: true}
}

func (b *ingestBatcher) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// expedite stops waiting for collection windows without closing admission.
// Shutdown still needs to accept the process's final self-telemetry exports.
func (b *ingestBatcher) expedite() {
	b.mu.Lock()
	b.draining = true
	b.signal()
	b.mu.Unlock()
}

func (b *ingestBatcher) enqueue(ctx context.Context, rows, size int, run func(context.Context) error) (*batchWork, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.closed {
		return nil, ErrIngestClosed
	}
	if b.requests >= b.limitRequests || size > b.limitBytes-b.bytes {
		return nil, ErrIngestBusy
	}
	immediate, _ := ctx.Value(immediateBatchKey{}).(bool)
	w := &batchWork{ctx: ctx, run: run, rows: rows, bytes: size, queued: time.Now(), done: make(chan struct{}), immediate: immediate}
	if immediate {
		// Keep internal self exports ahead of queued external work, preserving
		// FIFO order within each class. The running group is never interrupted.
		i := 0
		for i < len(b.pending) && b.pending[i].immediate {
			i++
		}
		b.pending = append(b.pending, nil)
		copy(b.pending[i+1:], b.pending[i:])
		b.pending[i] = w
	} else {
		b.pending = append(b.pending, w)
	}
	b.requests++
	b.bytes += size
	if b.reportQueue {
		telemetry.Catalog().SetIngestBatchQueue(b.requests, b.limitRequests, b.bytes)
	} else {
		telemetry.Catalog().SetSelfIngestBatchQueue(b.requests, b.bytes)
	}
	if !b.running {
		b.running = true
		b.idle = make(chan struct{})
		go b.loop()
	}
	b.signal()
	return w, nil
}

func (b *ingestBatcher) release(w *batchWork) {
	w.finished = true
	b.requests--
	b.bytes -= w.bytes
	if b.reportQueue {
		telemetry.Catalog().SetIngestBatchQueue(b.requests, b.limitRequests, b.bytes)
	} else {
		telemetry.Catalog().SetSelfIngestBatchQueue(b.requests, b.bytes)
	}
	w.run = nil
	close(w.done)
}

func (b *ingestBatcher) wait(w *batchWork) error {
	select {
	case <-w.done:
		return w.err
	case <-w.ctx.Done():
		b.mu.Lock()
		if !w.started && !w.finished {
			for i, pending := range b.pending {
				if pending == w {
					b.pending = append(b.pending[:i], b.pending[i+1:]...)
					break
				}
			}
			w.err = w.ctx.Err()
			b.release(w)
			b.signal()
		}
		b.mu.Unlock()
		// Once processing starts we own the caller's pdata until run completes.
		// Do not let cancellation return it to an exporter while still in use.
		<-w.done
		return w.err
	}
}

func (b *ingestBatcher) loop() {
	for {
		b.mu.Lock()
		if len(b.pending) == 0 {
			b.running = false
			close(b.idle)
			b.mu.Unlock()
			return
		}
		rows, size, n := 0, 0, 0
		immediate := false
		for _, w := range b.pending {
			if n > 0 && w.immediate != b.pending[0].immediate {
				break
			}
			if n > 0 && (rows+w.rows > batchRows || size+w.bytes > batchBytes) {
				break
			}
			rows += w.rows
			size += w.bytes
			immediate = immediate || w.immediate
			n++
			if rows >= batchRows || size >= batchBytes {
				break
			}
		}
		remaining := time.Until(b.pending[0].queued.Add(b.window))
		ready := b.closed || b.draining || immediate || remaining <= 0 || rows >= batchRows || size >= batchBytes || n < len(b.pending) || b.requests >= b.limitRequests
		if !ready {
			b.mu.Unlock()
			timer := time.NewTimer(remaining)
			select {
			case <-timer.C:
			case <-b.wake:
			}
			timer.Stop()
			continue
		}
		group := append([]*batchWork(nil), b.pending[:n]...)
		b.pending = append([]*batchWork(nil), b.pending[n:]...)
		b.mu.Unlock()
		b.execute(group)
	}
}

type sessionContextKey struct{}
type ingestSession struct{ id, label string }
type batchContextKey struct{}
type batchFailureContextKey struct{}
type immediateBatchKey struct{}
type trustedSelfTelemetryKey struct{}

// WithTrustedSelfTelemetry is used by receivers after verifying the internal
// self-export token. A service.name supplied by an exporter is not sufficient.
func WithTrustedSelfTelemetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, trustedSelfTelemetryKey{}, true)
}

func isTrustedSelfTelemetry(ctx context.Context) bool {
	trusted, _ := ctx.Value(trustedSelfTelemetryKey{}).(bool)
	return trusted
}

type batchEffects struct {
	after           []func()
	complete        []func(error)
	prepare         map[detectorKey]func() error
	cardinalitySeen map[metricCardinalityStream]struct{}
	live            bool
	flushCtx        context.Context
	instrument      bool
}

func effects(ctx context.Context) *batchEffects {
	v, _ := ctx.Value(batchContextKey{}).(*batchEffects)
	return v
}

// Keep the group charged to the existing request and byte limits during
// a swap. Never hold a read lease while waiting for the writer to finish.
func (b *ingestBatcher) acquire(group []*batchWork) bool {
	if b.beginWrite() {
		return true
	}
	// Physical copies are indivisible. The proactive phase budget does
	// not bound the time DuckDB needs to copy and reopen a large file.
	deadline := time.Now().Add(5 * time.Minute)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		b.mu.Lock()
		active := false
		for _, w := range group {
			if !w.finished && w.ctx.Err() == nil {
				active = true
				break
			}
		}
		stop := b.closed || b.draining || !active
		b.mu.Unlock()
		if stop {
			return false
		}
		<-tick.C
		if b.beginWrite() {
			return true
		}
	}
	return false
}

func (b *ingestBatcher) execute(group []*batchWork) {
	writeHeld := false
	if b.beginWrite != nil {
		if !b.acquire(group) {
			b.mu.Lock()
			for _, w := range group {
				if !w.finished {
					w.err = w.ctx.Err()
					if w.err == nil {
						w.err = ErrIngestMaintenance
					}
					b.release(w)
				}
			}
			b.mu.Unlock()
			return
		}
		writeHeld = true
		defer func() {
			if writeHeld {
				b.endWrite()
			}
		}()
	}
	size := 0
	for _, w := range group {
		size += w.bytes
	}
	telemetry.Catalog().RecordIngestGroup(len(group), size)
	stages := make([]*batchEffects, len(group))
	flushCtx := context.Background()
	var version uint64
	if b.failureVersion != nil {
		version = b.failureVersion()
		flushCtx = context.WithValue(flushCtx, batchFailureContextKey{}, version)
	}
	instrument := false
	var writeErr error
	for i, w := range group {
		b.mu.Lock()
		if w.finished {
			b.mu.Unlock()
			continue
		}
		w.started = true
		b.mu.Unlock()
		stage := &batchEffects{}
		stages[i] = stage
		queueWait := float64(time.Since(w.queued).Microseconds()) / 1000
		telemetry.Catalog().RecordIngestQueueWait(w.ctx, queueWait)
		if !b.reportQueue {
			telemetry.Catalog().RecordSelfIngestDuration(w.ctx, "queue", "ok", queueWait)
		}
		if err := w.ctx.Err(); err != nil {
			w.err = err
			continue
		}
		ctx := w.ctx
		if b.failureVersion != nil {
			ctx = context.WithValue(ctx, batchFailureContextKey{}, version)
		}
		writeStarted := time.Now()
		w.err = w.run(context.WithValue(ctx, batchContextKey{}, stage))
		if !b.reportQueue {
			result := "ok"
			if w.err != nil {
				result = "error"
			}
			telemetry.Catalog().RecordSelfIngestDuration(ctx, "write", result, float64(time.Since(writeStarted).Microseconds())/1000)
		}
		if writeErr == nil {
			writeErr = w.err
		}
		if stage.instrument {
			instrument = true
			flushCtx = context.WithValue(context.WithoutCancel(stage.flushCtx), batchContextKey{}, (*batchEffects)(nil))
		}
	}
	// Trace-level sampling must decide and persist buffered spans before any
	// request in the group is acknowledged. Multiple requests may contribute
	// to the same trace, so prepare after all of them have been decoded.
	prepared := make(map[detectorKey]struct{})
	for _, stage := range stages {
		if stage == nil {
			continue
		}
		for key, prepare := range stage.prepare {
			if _, ok := prepared[key]; ok {
				continue
			}
			prepared[key] = struct{}{}
			writeErr = errors.Join(writeErr, prepare())
		}
	}
	// Flush even after an append error: earlier requests and partial rows may
	// already have been appended. No export is acknowledged before this barrier.
	flushStarted := time.Now()
	flushErr := errors.Join(writeErr, b.flush(flushCtx, instrument))
	if !b.reportQueue {
		result := "ok"
		if flushErr != nil {
			result = "error"
		}
		telemetry.Catalog().RecordSelfIngestDuration(flushCtx, "flush", result, float64(time.Since(flushStarted).Microseconds())/1000)
	}
	if flushErr != nil {
		flushErr = errors.Join(ErrIngestWrite, flushErr)
	}
	if b.beginWrite != nil {
		b.endWrite()
		writeHeld = false // side effects run after the durability barrier
	}
	live := false
	for i, w := range group {
		if stages[i] == nil {
			continue
		}
		w.err = errors.Join(w.err, flushErr)
		for _, complete := range stages[i].complete {
			complete(w.err)
		}
		if w.err == nil {
			for _, after := range stages[i].after {
				after()
			}
			live = live || stages[i].live
		}
	}
	if live {
		b.notify()
	}
	b.mu.Lock()
	for _, w := range group {
		if !w.finished {
			b.release(w)
		}
	}
	b.mu.Unlock()
}

// Close rejects new exports and drains accepted work without waiting for the
// collection window. Call before closing storage. A timeout does not discard
// accepted work; callers must still keep storage open until draining finishes.
func (b *ingestBatcher) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	idle, running := b.idle, b.running
	b.signal()
	b.mu.Unlock()
	if !running {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pipeline) Close(ctx context.Context) error {
	// Stop optional reads before draining writes, including their post-flush callbacks.
	p.cardinality.stop()
	var batchErr error
	if p.selfBatches != nil {
		batchErr = p.selfBatches.Close(ctx)
	}
	batchErr = errors.Join(batchErr, p.batches.Close(ctx))
	if batchErr != nil {
		return batchErr
	}
	p.debounceMu.Lock()
	var debounced []detectorKey
	for key, timer := range p.debounce {
		timer.Stop()
		delete(p.debounce, key)
		debounced = append(debounced, key)
	}
	timerFlushErr := p.timerFlushErr
	telemetry.Catalog().SetDetectorDebounceDepth(0)
	p.debounceMu.Unlock()
	bufferErr := timerFlushErr
	buffered := make(map[detectorKey]struct{})
	p.traceBuffers.Range(func(k, _ any) bool {
		key := k.(detectorKey)
		buffered[key] = struct{}{}
		bufferErr = errors.Join(bufferErr, p.flushBuffer(key.traceID, key.sessionID))
		return true
	})
	for _, key := range debounced {
		if _, ok := buffered[key]; ok {
			continue
		}
		p.scheduleDetectorRun(key.traceID, key.sessionID)
	}
	p.lintMu.Lock()
	if !p.lintClosed {
		p.lintClosed = true
		if p.lintQueue != nil {
			close(p.lintQueue)
		}
	}
	p.lintMu.Unlock()
	done := make(chan struct{})
	go func() {
		p.detectors.close()
		p.lintWorkers.Wait()
		p.poolMetrics.close()
		p.cardinality.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return bufferErr
	case <-ctx.Done():
		return errors.Join(bufferErr, ctx.Err())
	}
}

func (p *Pipeline) submit(ctx context.Context, signal string, rows, size int, immediate bool, run func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size > p.MaxRequestBytes() {
		p.rejected.Add(1)
		return ErrIngestTooLarge
	}
	ctx = context.WithValue(ctx, sessionContextKey{}, ingestSession{p.store.ActiveSessionID(), p.store.ActiveSessionLabel()})
	if immediate {
		ctx = context.WithValue(ctx, immediateBatchKey{}, true)
	}
	batcher := p.batches
	if immediate && p.selfBatches != nil {
		batcher = p.selfBatches
	}
	w, err := batcher.enqueue(ctx, rows, size, run)
	if err != nil {
		p.rejected.Add(1)
		telemetry.Catalog().RecordIngestRejected(ctx, signal, "batch_admission")
		return err
	}
	err = batcher.wait(w)
	if errors.Is(err, ErrIngestBusy) || errors.Is(err, ErrIngestMaintenance) {
		p.rejected.Add(1)
		reason := "processing_capacity"
		if errors.Is(err, ErrIngestMaintenance) {
			reason = "storage_maintenance"
		}
		telemetry.Catalog().RecordIngestRejected(ctx, signal, reason)
	}
	return err
}

func (p *Pipeline) IngestTraces(ctx context.Context, td ptrace.Traces) error {
	size := (&ptrace.ProtoMarshaler{}).TracesSize(td)
	p.filterTraces(td)
	return p.submit(ctx, "traces", td.SpanCount(), size, isTrustedSelfTelemetry(ctx) && p.isSelfTraces(td), func(ctx context.Context) error { return p.ingestTraces(ctx, td) })
}
func (p *Pipeline) IngestLogs(ctx context.Context, ld plog.Logs) error {
	size := (&plog.ProtoMarshaler{}).LogsSize(ld)
	p.filterLogs(ld)
	return p.submit(ctx, "logs", ld.LogRecordCount(), size, isTrustedSelfTelemetry(ctx) && p.isSelfLogs(ld), func(ctx context.Context) error { return p.ingestLogs(ctx, ld) })
}
func (p *Pipeline) IngestMetrics(ctx context.Context, md pmetric.Metrics) error {
	size := (&pmetric.ProtoMarshaler{}).MetricsSize(md)
	p.filterMetrics(md)
	return p.submit(ctx, "metrics", md.DataPointCount(), size, isTrustedSelfTelemetry(ctx) && p.isSelfMetrics(md), func(ctx context.Context) error { return p.ingestMetrics(ctx, md) })
}

func (p *Pipeline) afterPersist(ctx context.Context, after func()) {
	if stage := effects(ctx); stage != nil {
		stage.after = append(stage.after, after)
	} else {
		after()
	}
}

func (p *Pipeline) endIngest(ctx context.Context, span trace.Span) {
	if stage := effects(ctx); stage != nil {
		stage.complete = append(stage.complete, func(err error) {
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
			}
			span.End()
		})
	} else {
		span.End()
	}
}
func (p *Pipeline) broadcast(ctx context.Context, event *ws.Event) {
	p.afterPersist(ctx, func() { p.hub.Broadcast(event) })
}
func (p *Pipeline) notifyPersisted(ctx context.Context) {
	if stage := effects(ctx); stage != nil {
		stage.live = true
	} else {
		p.notifyLiveState()
	}
}

func (p *Pipeline) ingestSession(ctx context.Context) ingestSession {
	if session, ok := ctx.Value(sessionContextKey{}).(ingestSession); ok {
		return session
	}
	return ingestSession{p.store.ActiveSessionID(), p.store.ActiveSessionLabel()}
}

func (p *Pipeline) flushStore(ctx context.Context) error {
	if version, ok := ctx.Value(batchFailureContextKey{}).(uint64); ok {
		return p.store.FlushBatchSince(version)
	}
	return p.store.FlushBatch()
}
