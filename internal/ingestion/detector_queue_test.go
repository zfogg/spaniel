package ingestion

import (
	"fmt"
	"testing"
	"time"
)

func TestDetectorQueueRetainsAndCoalescesWhileBusy(t *testing.T) {
	var q detectorQueue
	started := make(chan detectorKey, 10)
	release := make(chan struct{})
	defer close(release)
	run := func(ids []detectorKey) {
		for _, id := range ids {
			started <- id
		}
		<-release
	}
	wait := func() detectorKey {
		t.Helper()
		select {
		case id := <-started:
			return id
		case <-time.After(5 * time.Second):
			t.Fatal("pending detection was lost")
			return detectorKey{}
		}
	}
	q.enqueue(detectorKey{"first", "s"}, run)
	wait()
	q.enqueue(detectorKey{"second", "s"}, run)
	wait()
	for range 20 {
		q.enqueue(detectorKey{"pending", "s"}, run)
	}
	q.mu.Lock()
	pending, workers := len(q.pending), q.running
	q.mu.Unlock()
	if pending != 1 || workers != maxConcurrentDetectors {
		t.Fatalf("pending=%d workers=%d", pending, workers)
	}
	release <- struct{}{}
	if id := wait(); id.traceID != "pending" {
		t.Fatalf("got %s", id)
	}
}

func TestDetectorQueueBoundsDistinctPendingTraces(t *testing.T) {
	var q detectorQueue
	started := make(chan struct{}, maxConcurrentDetectors)
	release := make(chan struct{})
	defer close(release)
	run := func([]detectorKey) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}
	for i := 0; i < maxConcurrentDetectors; i++ {
		q.enqueue(detectorKey{fmt.Sprint(i), "s"}, run)
		<-started
	}
	for i := 0; i < maxPendingDetectors; i++ {
		q.enqueue(detectorKey{fmt.Sprint(i + maxConcurrentDetectors), "s"}, run)
	}
	done := make(chan struct{})
	go func() {
		q.enqueue(detectorKey{"overflow", "s"}, run)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("enqueue did not apply backpressure at capacity")
	case <-time.After(50 * time.Millisecond):
	}
	q.mu.Lock()
	pending := len(q.pending)
	q.mu.Unlock()
	if pending > 1024 {
		t.Fatalf("detector backlog retains %d distinct traces; want at most 1024", pending)
	}
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue did not resume when capacity became available")
	}
}

func TestDetectorQueueBatchesOnlyWithinSession(t *testing.T) {
	var q detectorQueue
	started := make(chan struct{}, maxConcurrentDetectors)
	gate := make(chan struct{})
	batches := make(chan []detectorKey, 64)
	run := func(keys []detectorKey) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		batches <- keys
	}
	for i := 0; i < maxConcurrentDetectors; i++ {
		q.enqueue(detectorKey{fmt.Sprint("running", i), "a"}, run)
		<-started
	}
	for i := 0; i < 20; i++ {
		q.enqueue(detectorKey{fmt.Sprint("pending", i), "a"}, run)
	}
	q.enqueue(detectorKey{"other", "b"}, run)
	close(gate)
	q.close()
	close(batches)
	multi, count := false, 0
	for keys := range batches {
		count += len(keys)
		multi = multi || len(keys) > 1
		for _, key := range keys {
			if key.sessionID != keys[0].sessionID {
				t.Fatalf("batch mixes sessions: %v", keys)
			}
		}
	}
	if !multi {
		t.Fatal("pending traces were not grouped")
	}
	if count != 23 {
		t.Fatalf("processed %d traces, want 23", count)
	}
}
