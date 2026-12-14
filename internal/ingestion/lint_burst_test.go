package ingestion

import (
	"context"
	"fmt"
	"testing"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

func TestPipelineLintBurstDrainsEveryAcceptedSpan(t *testing.T) {
	db := openTestDB(t)
	session, err := db.CreateSession("lint-burst", false)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(db, ws.NewHub())
	const spans = 64
	for i := range spans {
		p.scheduleLint(&storage.Span{
			SessionID: session.ID, TraceID: fmt.Sprintf("trace-%d", i),
			SpanID: fmt.Sprintf("span-%d", i), ServiceName: "checkout-api", Name: "unprefixed",
		})
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	warnings, err := db.ListLintWarnings(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, warning := range warnings {
		if warning.RuleID == "span.missing_application_prefix" {
			seen[warning.SpanID] = true
		}
	}
	if len(seen) != spans {
		t.Fatalf("linted %d of %d accepted spans", len(seen), spans)
	}
}
