package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetentionGateDrainsActiveIngestionAndReopens(t *testing.T) {
	db := openTestDB(t)
	if !db.TryBeginIngestion() {
		t.Fatal("initial ingestion rejected")
	}
	done := make(chan error, 1)
	go func() { done <- db.pauseIngestion(context.Background()) }()
	deadline := time.Now().Add(5 * time.Second)
	for db.ingestionPause.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if db.TryBeginIngestion() {
		db.EndIngestion()
		t.Fatal("ingestion entered while retention was waiting")
	}
	select {
	case err := <-done:
		t.Fatalf("retention passed an active group: %v", err)
	default:
	}
	db.EndIngestion()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retention did not acquire the drained gate")
	}
	if db.TryBeginIngestion() {
		db.EndIngestion()
		t.Fatal("ingestion entered an active retention operation")
	}
	db.resumeIngestion()
	if !db.TryBeginIngestion() {
		t.Fatal("ingestion did not resume")
	}
	db.EndIngestion()
}

func TestRetentionGateCancellationRestoresAdmission(t *testing.T) {
	db := openTestDB(t)
	if !db.TryBeginIngestion() {
		t.Fatal("initial ingestion rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := db.pauseIngestion(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pause error=%v", err)
	}
	db.EndIngestion()
	if !db.TryBeginIngestion() {
		t.Fatal("canceled retention left admission closed")
	}
	db.EndIngestion()
}
