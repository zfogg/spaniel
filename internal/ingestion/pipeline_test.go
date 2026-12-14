package ingestion

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/coder/websocket"

	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/ws"
)

// dialPipelineHub dials the hub's WS endpoint and returns a client conn.
func dialPipelineHub(t *testing.T, h *ws.Hub) (*websocket.Conn, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		srv.Close()
		t.Fatalf("dial ws: %v", err)
	}
	return conn, srv
}

func openTestDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// testPipeline drains background work before openTestDB closes its database.
func testPipeline(t *testing.T, db *storage.DB, hub *ws.Hub) *Pipeline {
	t.Helper()
	return closeTestPipeline(t, NewPipeline(db, hub))
}

func closeTestPipeline(t *testing.T, p *Pipeline) *Pipeline {
	t.Helper()
	t.Cleanup(func() {
		if err := p.Close(context.Background()); err != nil {
			t.Errorf("close pipeline: %v", err)
		}
	})
	return p
}

// makeTraces builds a ptrace.Traces with one ResourceSpans (carrying service.name)
// and the given child spans. If makeSpan returns kind=0, default Kind unset.
func makeTraces(serviceName string, makeSpans func(ss ptrace.ScopeSpans)) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", serviceName)
	rs.Resource().Attributes().PutStr("deployment.environment", "test")
	ss := rs.ScopeSpans().AppendEmpty()
	makeSpans(ss)
	return td
}

func putSpan(ss ptrace.ScopeSpans, traceID, spanID, parent, name string, kind ptrace.SpanKind, attrs map[string]string) {
	s := ss.Spans().AppendEmpty()
	var tid pcommon.TraceID
	var sid pcommon.SpanID
	copy(tid[:], []byte(strings.Repeat(traceID, 16))[:16])
	copy(sid[:], []byte(strings.Repeat(spanID, 8))[:8])
	s.SetTraceID(tid)
	s.SetSpanID(sid)
	if parent != "" {
		var pid pcommon.SpanID
		copy(pid[:], []byte(strings.Repeat(parent, 8))[:8])
		s.SetParentSpanID(pid)
	}
	s.SetName(name)
	s.SetKind(kind)
	s.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
	s.SetEndTimestamp(pcommon.Timestamp(1_500_000_000))
	for k, v := range attrs {
		s.Attributes().PutStr(k, v)
	}
}

func TestPipelineIngestTraces_NormalizationAndSessionTag(t *testing.T) {
	db := openTestDB(t)
	sess, err := db.CreateSession("test-session", false)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	td := makeTraces("checkout-api", func(ss ptrace.ScopeSpans) {
		putSpan(ss, "a", "1", "", "GET /cart", ptrace.SpanKindServer, map[string]string{
			"http.request.method":       "GET",
			"http.response.status_code": "200",
		})
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	traceIDStr := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	spans, err := db.GetTrace(traceIDStr)
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("want 1 span, got %d", len(spans))
	}
	got := spans[0]
	if got.ServiceName != "checkout-api" {
		t.Errorf("service.name not extracted from resource: got %q", got.ServiceName)
	}
	if got.SessionID != sess.ID || got.SessionLabel != sess.Label {
		t.Errorf("session not tagged: got id=%q label=%q", got.SessionID, got.SessionLabel)
	}
	if !strings.Contains(got.Resource, "deployment.environment") {
		t.Errorf("resource attrs not flattened: %q", got.Resource)
	}
	if got.StartNs != 1_000_000_000 || got.EndNs != 1_500_000_000 {
		t.Errorf("ns timestamps not preserved: start=%d end=%d", got.StartNs, got.EndNs)
	}
}

func TestTailSampledTracePersistedBeforeIngestReturns(t *testing.T) {
	db := openTestDB(t)
	sess, err := db.CreateSession("tail-sampling", false)
	if err != nil {
		t.Fatal(err)
	}
	db.SetActiveSession(sess.ID, sess.Label)
	p := NewPipelineWithSampler(db, ws.NewHub(), NewSampler(10, KeepNPlusOne))
	td := makeTraces("sqlite", func(ss ptrace.ScopeSpans) {
		putSpan(ss, "t", "s", "", "sqlite.read.open", ptrace.SpanKindClient, nil)
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatal(err)
	}
	traceID := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	spans, err := db.GetTrace(traceID, sess.ID)
	if err != nil || len(spans) != 1 {
		t.Fatalf("acknowledged trace not persisted: spans=%d err=%v", len(spans), err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineCloseFlushesTailBufferBeforeTimer(t *testing.T) {
	db := openTestDB(t)
	sess, err := db.CreateSession("tail-close", false)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipelineWithSampler(db, ws.NewHub(), NewSampler(10, KeepNPlusOne))
	s := &storage.Span{TraceID: "tail-close-trace", SpanID: "tail-close-span", SessionID: sess.ID, ServiceName: "sqlite", Name: "read", Attributes: "{}", Resource: "{}"}
	if err := p.bufferSpan(s.TraceID, s, nil, nil); err != nil {
		t.Fatal(err)
	}
	p.scheduleDetectors(s.TraceID, s.SessionID)
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans, err := db.GetTrace(s.TraceID, sess.ID)
	if err != nil || len(spans) != 1 {
		t.Fatalf("close lost buffered trace: spans=%d err=%v", len(spans), err)
	}
}

func TestPipelineIngestTraces_LintWarningsCreated(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("lint-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		// HTTP client span missing both method and status_code → should fire two warnings.
		putSpan(ss, "b", "2", "", "outgoing", ptrace.SpanKindClient, map[string]string{"url.full": "https://example.test/checkout"})
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	// Rules are persisted independently by a goroutine, so other warnings can
	// appear before both of the specific rules this test expects.
	ruleIDs := map[string]bool{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		warnings, err := db.ListLintWarnings(sess.ID)
		if err != nil {
			t.Fatalf("ListLintWarnings: %v", err)
		}
		clear(ruleIDs)
		for _, w := range warnings {
			ruleIDs[w.RuleID] = true
		}
		if ruleIDs["http.missing_method"] && ruleIDs["http.missing_status_code"] {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ruleIDs["http.missing_method"] || !ruleIDs["http.missing_status_code"] {
		t.Errorf("expected http.missing_method and http.missing_status_code, got %v", ruleIDs)
	}
}

func TestPipelineIngestTraces_LintsNegativeTemporalSchedulingDuration(t *testing.T) {
	db := openTestDB(t)
	sess, err := db.CreateSession("negative-temporal-duration", false)
	if err != nil {
		t.Fatal(err)
	}
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	td := makeTraces("ratio-worker", func(ss ptrace.ScopeSpans) {
		// Mirrors the negative-duration Temporal scheduling span observed in
		// Ratio: a server-sourced start timestamp preceded a worker-local end
		// timestamp by 1.0992ms. The execute span remains valid and must not
		// be implicated by the lint.
		putSpan(ss, "t", "s", "", "ratio.temporal.activity.schedule.Lifecycle", ptrace.SpanKindClient, map[string]string{"temporalActivityType": "Lifecycle"})
		schedule := ss.Spans().At(0)
		schedule.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
		schedule.SetEndTimestamp(pcommon.Timestamp(998_900_800))
		putSpan(ss, "t", "e", "s", "ratio.temporal.activity.execute.Lifecycle", ptrace.SpanKindServer, map[string]string{"temporalActivityType": "Lifecycle"})
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		warnings, queryErr := db.ListLintWarnings(sess.ID)
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		for _, warning := range warnings {
			if warning.RuleID == "negative_duration" {
				if warning.SpanID != td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).SpanID().String() {
					t.Fatalf("negative-duration lint attached to %s, want scheduling span", warning.SpanID)
				}
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected the negative Temporal scheduling duration to be linted")
}

func TestPipelineIngestTraces_DetectorDebouncedN1(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("n1-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		// Parent span "p" then 12 repeated DB statements under it → N+1 candidate.
		putSpan(ss, "c", "p", "", "GET /users", ptrace.SpanKindServer, map[string]string{})
		for i := range 12 {
			putSpan(ss, "c", string(rune('a'+i)), "p", "db.query", ptrace.SpanKindClient, map[string]string{
				"db.system":    "postgresql",
				"db.statement": "SELECT * FROM users WHERE id = " + string(rune('0'+i%10)),
			})
		}
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	traceIDStr := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()

	// Detector fires 500ms after the last span; poll until it lands.
	var issues []*storage.TraceIssue
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		issues, _ = db.GetTraceIssues(traceIDStr)
		if len(issues) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(issues) == 0 {
		t.Fatalf("expected debounced N+1 detector to upsert a trace issue")
	}
	if issues[0].Kind != "n_plus_one" {
		t.Errorf("expected kind=n_plus_one, got %q", issues[0].Kind)
	}
	if issues[0].Count < 10 {
		t.Errorf("expected count >= 10, got %d", issues[0].Count)
	}
}

func TestPipelineScheduleDetectors_DebouncesRapidArrivals(t *testing.T) {
	db := openTestDB(t)
	p := testPipeline(t, db, ws.NewHub())

	// Fire scheduleDetectors many times rapidly for the same trace; expect
	// a single pending timer (subsequent calls reset the timer rather than queue).
	for range 50 {
		p.scheduleDetectors("trace-x", "session-a")
	}
	p.debounceMu.Lock()
	count := len(p.debounce)
	p.debounceMu.Unlock()
	if count != 1 {
		t.Errorf("expected 1 debounced timer for trace, got %d", count)
	}
	p.scheduleDetectors("trace-x", "session-b")
	p.debounceMu.Lock()
	defer p.debounceMu.Unlock()
	if len(p.debounce) != 2 {
		t.Fatalf("session keys were coalesced: %d", len(p.debounce))
	}
	for _, timer := range p.debounce {
		timer.Stop()
	}
}

func TestPipelineIngestTraces_SpanEventsPersisted(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("events-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		s := ss.Spans().AppendEmpty()
		var tid pcommon.TraceID
		var sid pcommon.SpanID
		copy(tid[:], []byte(strings.Repeat("e", 16))[:16])
		copy(sid[:], []byte(strings.Repeat("E", 8))[:8])
		s.SetTraceID(tid)
		s.SetSpanID(sid)
		s.SetName("GET /things")
		s.SetKind(ptrace.SpanKindServer)
		s.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
		s.SetEndTimestamp(pcommon.Timestamp(1_500_000_000))

		// Three events on this span — one plain, one with an attribute,
		// and one canonical OTel "exception" event.
		e1 := s.Events().AppendEmpty()
		e1.SetTimestamp(pcommon.Timestamp(1_000_400_000))
		e1.SetName("pg.connection.acquired")

		e2 := s.Events().AppendEmpty()
		e2.SetTimestamp(pcommon.Timestamp(1_006_100_000))
		e2.SetName("pg.row.fetched")
		e2.Attributes().PutInt("rows", 1)

		e3 := s.Events().AppendEmpty()
		e3.SetTimestamp(pcommon.Timestamp(1_007_800_000))
		e3.SetName("exception")
		e3.Attributes().PutStr("exception.type", "DBError")
		e3.Attributes().PutStr("exception.message", "deadlock detected")
		e3.Attributes().PutStr("exception.stacktrace", "at L1\nat L2")
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	spanIDStr := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).SpanID().String()
	events, err := db.ListEventsBySpan(spanIDStr)
	if err != nil {
		t.Fatalf("ListEventsBySpan: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("want 3 events, got %d", len(events))
	}
	if events[0].Name != "pg.connection.acquired" || events[0].TimeNs != 1_000_400_000 {
		t.Errorf("event[0] wrong: %+v", events[0])
	}
	if events[1].Name != "pg.row.fetched" || !strings.Contains(events[1].Attributes, `"rows":1`) {
		t.Errorf("event[1] wrong: %+v", events[1])
	}
	if events[2].Name != "exception" || !strings.Contains(events[2].Attributes, "exception.stacktrace") {
		t.Errorf("event[2] (exception) wrong: %+v", events[2])
	}
}

func TestPipelineIngestTraces_SpanLinksPersisted(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("links-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	p := testPipeline(t, db, ws.NewHub())
	// Two link targets: (linkedTrace1, linkedSpan1) + (linkedTrace2, linkedSpan2).
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		s := ss.Spans().AppendEmpty()
		var tid pcommon.TraceID
		var sid pcommon.SpanID
		copy(tid[:], []byte(strings.Repeat("l", 16))[:16])
		copy(sid[:], []byte(strings.Repeat("L", 8))[:8])
		s.SetTraceID(tid)
		s.SetSpanID(sid)
		s.SetName("kafka.consume")
		s.SetKind(ptrace.SpanKindConsumer)
		s.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
		s.SetEndTimestamp(pcommon.Timestamp(1_500_000_000))

		// Link #1 — references a producer span in another trace.
		l1 := s.Links().AppendEmpty()
		var lt1 pcommon.TraceID
		var ls1 pcommon.SpanID
		copy(lt1[:], []byte(strings.Repeat("p", 16))[:16])
		copy(ls1[:], []byte(strings.Repeat("P", 8))[:8])
		l1.SetTraceID(lt1)
		l1.SetSpanID(ls1)
		l1.TraceState().FromRaw("rojo=00f067aa0ba902b7")
		l1.Attributes().PutStr("messaging.operation", "process")

		// Link #2 — references a different producer.
		l2 := s.Links().AppendEmpty()
		var lt2 pcommon.TraceID
		var ls2 pcommon.SpanID
		copy(lt2[:], []byte(strings.Repeat("q", 16))[:16])
		copy(ls2[:], []byte(strings.Repeat("Q", 8))[:8])
		l2.SetTraceID(lt2)
		l2.SetSpanID(ls2)
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	spanIDStr := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).SpanID().String()
	links, err := db.ListLinksBySpan(spanIDStr)
	if err != nil {
		t.Fatalf("ListLinksBySpan: %v", err)
	}
	if len(links) != 2 {
		t.Fatalf("want 2 links, got %d", len(links))
	}
	// Order in DB is insertion order; both targets should be present.
	gotTargets := map[string]string{}
	for _, l := range links {
		gotTargets[l.LinkedTraceID] = l.LinkedSpanID
	}
	if len(gotTargets) != 2 {
		t.Errorf("expected 2 distinct linked trace IDs, got %+v", gotTargets)
	}
	// Trace state + attribute round-trip on link #1.
	var first *storage.SpanLink
	for _, l := range links {
		if strings.Contains(l.TraceState, "rojo") {
			first = l
		}
	}
	if first == nil {
		t.Fatal("expected at least one link to carry the trace_state")
	}
	if !strings.Contains(first.Attributes, `"messaging.operation":"process"`) {
		t.Errorf("link attributes lost: %q", first.Attributes)
	}

	// Reverse lookup: ListIncomingLinks for one of the linked traces returns
	// this span as the caller.
	rev, err := db.ListIncomingLinks(first.LinkedTraceID)
	if err != nil {
		t.Fatalf("ListIncomingLinks: %v", err)
	}
	if len(rev) != 1 || rev[0].SpanID != spanIDStr {
		t.Errorf("incoming-link reverse lookup wrong: %+v", rev)
	}
}

func makeLogs(serviceName string, makeFn func(rl plog.ResourceLogs)) plog.Logs {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", serviceName)
	makeFn(rl)
	return ld
}

func makeMetrics(serviceName string, makeFn func(rm pmetric.ResourceMetrics)) pmetric.Metrics {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("service.name", serviceName)
	makeFn(rm)
	return md
}

func TestPipeline_BroadcastsLog(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("log-ws-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	hub := ws.NewHub()
	conn, srv := dialPipelineHub(t, hub)
	defer srv.Close()
	defer conn.CloseNow() //nolint:errcheck

	p := testPipeline(t, db, hub)

	ld := makeLogs("log-svc", func(rl plog.ResourceLogs) {
		rl.Resource().Attributes().PutStr("deployment.region", "west")
		sl := rl.ScopeLogs().AppendEmpty()
		lr := sl.LogRecords().AppendEmpty()
		lr.SetSeverityNumber(plog.SeverityNumberInfo)
		lr.Body().SetStr("hello log")
	})

	if err := p.IngestLogs(context.Background(), ld); err != nil {
		t.Fatalf("IngestLogs: %v", err)
	}
	stored, err := db.ListLogs(storage.LogFilter{SessionID: sess.ID})
	if err != nil || len(stored) != 1 || !strings.Contains(stored[0].Resource, `"deployment.region":"west"`) {
		t.Fatalf("resource attributes not persisted: %#v %v", stored, err)
	}

	// Read frames until we find a "log" event (span broadcasts may arrive first)
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	for {
		_, msg, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Body string `json:"body"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if ev.Type != "log" {
			continue
		}
		if ev.Payload.Body != "hello log" {
			t.Errorf("expected body=%q, got %q", "hello log", ev.Payload.Body)
		}
		return
	}
}

func TestPipeline_BroadcastsSelfTraceSnapshot(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("self-ws-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	hub := ws.NewHub()
	conn, srv := dialPipelineHub(t, hub)
	defer srv.Close()
	defer conn.CloseNow() //nolint:errcheck

	p := testPipeline(t, db, hub)
	p.SetSelfService("spaniel")
	td := makeTraces("spaniel", func(ss ptrace.ScopeSpans) {
		s := ss.Spans().AppendEmpty()
		var tid pcommon.TraceID
		var sid pcommon.SpanID
		copy(tid[:], []byte("self-trace-12345"))
		copy(sid[:], []byte("selfspan"))
		s.SetTraceID(tid)
		s.SetSpanID(sid)
		s.SetName("storage.AppendSpan")
		s.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
		s.SetEndTimestamp(pcommon.Timestamp(1_001_000_000))
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, msg, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read self trace event: %v", err)
	}
	var ev struct {
		Type    string `json:"type"`
		Payload struct {
			TraceID      string `json:"trace_id"`
			ServiceName  string `json:"service_name"`
			SpanCount    int    `json:"span_count"`
			SessionID    string `json:"session_id"`
			SessionLabel string `json:"session_label"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(msg, &ev); err != nil {
		t.Fatalf("unmarshal self trace event: %v", err)
	}
	if ev.Type != "self_trace" {
		t.Fatalf("event type = %q, want self_trace", ev.Type)
	}
	if ev.Payload.ServiceName != "spaniel" || ev.Payload.SpanCount != 1 {
		t.Errorf("unexpected payload: %+v", ev.Payload)
	}
	if ev.Payload.SessionID != sess.ID || ev.Payload.SessionLabel != sess.Label {
		t.Errorf("event session = %q/%q, want %q/%q", ev.Payload.SessionID, ev.Payload.SessionLabel, sess.ID, sess.Label)
	}
	_, msg, err = conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read self span event: %v", err)
	}
	if err := json.Unmarshal(msg, &ev); err != nil {
		t.Fatalf("unmarshal self span event: %v", err)
	}
	if ev.Type != "self_span" {
		t.Fatalf("event type = %q, want self_span", ev.Type)
	}
}

func TestPipeline_BroadcastsSelfLogSnapshot(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("self-log-ws-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	hub := ws.NewHub()
	conn, srv := dialPipelineHub(t, hub)
	defer srv.Close()
	defer conn.CloseNow() //nolint:errcheck

	p := testPipeline(t, db, hub)
	p.SetSelfService("spaniel")
	ld := makeLogs("spaniel", func(rl plog.ResourceLogs) {
		sl := rl.ScopeLogs().AppendEmpty()
		lr := sl.LogRecords().AppendEmpty()
		lr.SetSeverityNumber(plog.SeverityNumberInfo)
		lr.Body().SetStr("self log")
		lr.SetTimestamp(pcommon.Timestamp(1_000_000_000))
	})
	if err := p.IngestLogs(context.Background(), ld); err != nil {
		t.Fatalf("IngestLogs: %v", err)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, msg, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read self log event: %v", err)
	}
	var ev struct {
		Type    string `json:"type"`
		Payload struct {
			Body        string `json:"body"`
			ServiceName string `json:"service_name"`
			SessionID   string `json:"session_id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(msg, &ev); err != nil {
		t.Fatalf("unmarshal self log event: %v", err)
	}
	if ev.Type != "self_log" || ev.Payload.Body != "self log" || ev.Payload.ServiceName != "spaniel" {
		t.Errorf("unexpected self log event: %+v", ev)
	}
	if ev.Payload.SessionID != sess.ID {
		t.Errorf("event session = %q, want %q", ev.Payload.SessionID, sess.ID)
	}
}

func TestPipeline_BroadcastsMetric(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("metric-ws-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	hub := ws.NewHub()
	conn, srv := dialPipelineHub(t, hub)
	defer srv.Close()
	defer conn.CloseNow() //nolint:errcheck

	p := testPipeline(t, db, hub)

	md := makeMetrics("metric-svc", func(rm pmetric.ResourceMetrics) {
		sm := rm.ScopeMetrics().AppendEmpty()
		m := sm.Metrics().AppendEmpty()
		m.SetName("http.requests")
		g := m.SetEmptyGauge()
		dp := g.DataPoints().AppendEmpty()
		dp.SetDoubleValue(42.0)
		dp.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
	})

	if err := p.IngestMetrics(context.Background(), md); err != nil {
		t.Fatalf("IngestMetrics: %v", err)
	}

	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	for {
		_, msg, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read message: %v", err)
		}
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Name string `json:"name"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if ev.Type != "metric" {
			continue
		}
		if ev.Payload.Name != "http.requests" {
			t.Errorf("expected name=%q, got %q", "http.requests", ev.Payload.Name)
		}
		return
	}
}

func TestIngestTraces_DropsWhenOverBudget(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("drop-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	// budget=5, no always-keep — healthy spans over budget should be dropped
	sampler := NewSampler(5, 0)
	p := closeTestPipeline(t, NewPipelineWithSampler(db, ws.NewHub(), sampler))

	// Send 20 healthy spans (status_code=0)
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		for i := range 20 {
			putSpan(ss, "d", string(rune('a'+i%26)), "", "GET /ok", ptrace.SpanKindServer, nil)
		}
	})
	if err := p.IngestTraces(context.Background(), td); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}

	traceID := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	spans, err := db.GetTrace(traceID)
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}
	if len(spans) != 5 {
		t.Fatalf("expected 5 stored spans (budget=5), got %d", len(spans))
	}
	if sampler.Counters.DroppedSpansTotal() != 15 {
		t.Fatalf("expected 15 dropped spans, got %d", sampler.Counters.DroppedSpansTotal())
	}
}

func TestIngestTraces_ErrorsBypassBudget(t *testing.T) {
	db := openTestDB(t)
	sess, _ := db.CreateSession("error-bypass-session", false)
	db.SetActiveSession(sess.ID, sess.Label)

	// budget=1 so the bucket empties after the first span
	sampler := NewSampler(1, KeepErrors)
	p := closeTestPipeline(t, NewPipelineWithSampler(db, ws.NewHub(), sampler))

	// Send 5 healthy spans then 1 error span; only the first healthy + the error should land
	td := makeTraces("svc", func(ss ptrace.ScopeSpans) {
		for i := range 5 {
			putSpan(ss, "e", string(rune('a'+i)), "", "GET /ok", ptrace.SpanKindServer, nil)
		}
		// error span after budget is exhausted
		err := ss.Spans().AppendEmpty()
		var tid pcommon.TraceID
		var sid pcommon.SpanID
		copy(tid[:], []byte(strings.Repeat("e", 16))[:16])
		copy(sid[:], []byte(strings.Repeat("Z", 8))[:8])
		err.SetTraceID(tid)
		err.SetSpanID(sid)
		err.SetName("POST /fail")
		err.SetKind(ptrace.SpanKindServer)
		err.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
		err.SetEndTimestamp(pcommon.Timestamp(1_500_000_000))
		err.Status().SetCode(ptrace.StatusCodeError)
	})
	if ingestErr := p.IngestTraces(context.Background(), td); ingestErr != nil {
		t.Fatalf("IngestTraces: %v", ingestErr)
	}

	traceID := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).TraceID().String()
	spans, err := db.GetTrace(traceID)
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}

	// 1 healthy accepted + 1 error = 2 stored
	if len(spans) != 2 {
		t.Fatalf("expected 2 stored spans (1 healthy + 1 error), got %d", len(spans))
	}
	// error span must be present
	hasError := false
	for _, s := range spans {
		if s.StatusCode == 2 {
			hasError = true
		}
	}
	if !hasError {
		t.Fatal("error span was not stored despite KeepErrors policy")
	}
}
