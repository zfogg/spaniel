package ingestion

import (
	"context"
	"testing"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

func TestInstrumentedFlushReportsFailureConsumedByAnotherFlush(t *testing.T) {
	db := openTestDB(t)
	p := testPipeline(t, db, ws.NewHub())
	if _, err := db.SQL().Exec("CREATE UNIQUE INDEX test_ingest_log_body ON logs(body)"); err != nil {
		t.Fatal(err)
	}
	version := db.BatchFailureVersion()
	for range 2 {
		if err := db.AppendLog(&storage.Log{Body: "duplicate", Attributes: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.FlushBatch(); err == nil {
		t.Fatal("expected native unique-constraint flush failure")
	}
	ctx := context.WithValue(context.Background(), batchFailureContextKey{}, version)
	if err := p.flush(ctx, true); err == nil {
		t.Fatal("instrumented acknowledgment barrier lost the earlier flush failure")
	}
}
