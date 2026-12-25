package ingestion

import (
	"sync"

	"github.com/zfogg/spaniel/internal/goroutine"
	"github.com/zfogg/spaniel/internal/telemetry"
)

type detectorKey struct{ traceID, sessionID string }

const maxPendingDetectors = 1024
const detectorReadBatchSize = 64

// detectorQueue retains only trace/session keys while the bounded workers are busy.
// Coalescing pending IDs avoids retaining span payloads or spawning a blocked
// goroutine for every trace in an OTLP burst.
type detectorQueue struct {
	mu      sync.Mutex
	pending map[detectorKey]struct{}
	running int
	space   *sync.Cond
	closed  bool
	workers sync.WaitGroup
}

func (q *detectorQueue) enqueue(key detectorKey, run func([]detectorKey)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	if q.pending == nil {
		q.pending = make(map[detectorKey]struct{})
		q.space = sync.NewCond(&q.mu)
	}
	for {
		_, exists := q.pending[key]
		if q.closed || exists || len(q.pending) < maxPendingDetectors {
			break
		}
		q.space.Wait()
	}
	if q.closed {
		return
	}
	q.pending[key] = struct{}{}
	telemetry.Catalog().SetDetectorQueueDepth(len(q.pending))
	if q.running >= maxConcurrentDetectors {
		return
	}
	q.running++
	q.workers.Add(1)
	goroutine.Go(func() {
		defer q.workers.Done()
		for {
			q.mu.Lock()
			var ids []detectorKey
			for next := range q.pending {
				if len(ids) > 0 && next.sessionID != ids[0].sessionID {
					continue
				}
				ids = append(ids, next)
				delete(q.pending, next)
				if len(ids) == detectorReadBatchSize {
					break
				}
			}
			if len(ids) == 0 {
				q.running--
				q.mu.Unlock()
				return
			}
			telemetry.Catalog().SetDetectorQueueDepth(len(q.pending))
			q.space.Broadcast()
			q.mu.Unlock()
			run(ids)
		}
	}, "subsystem", "detectors")
}

func (q *detectorQueue) close() {
	q.mu.Lock()
	q.closed = true
	if q.space != nil {
		q.space.Broadcast()
	}
	q.mu.Unlock()
	q.workers.Wait()
}
