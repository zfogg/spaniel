package storage

import (
	"fmt"
	"net/url"

	"github.com/zfogg/spaniel/internal/model"
	"gorm.io/gorm/clause"
)

type LintWarning = model.LintWarning

type TraceIssue = model.TraceIssue

func (d *DB) flushPendingLints() error {
	if d.batcher == nil {
		return nil
	}
	return d.batcher.FlushTableIfPending("lint_warnings")
}

// RecordPoolMetricFinding stores a metric-backed finding without inventing a
// trace or span identity. The message is its immutable window identity.
func (d *DB) RecordPoolMetricFinding(session, service, pool, metric string, window int64) error {
	evidence := "cumulative timeout counter increased"
	if metric == "db.client.connection.pending_requests" {
		evidence = "pending requests remained positive"
	}
	message := fmt.Sprintf("service=%s pool=%s metric=%s window_start_ns=%d: %s", service, pool, metric, window, evidence)
	d.traceLintMu.Lock()
	defer d.traceLintMu.Unlock()
	if err := d.flushPendingLints(); err != nil {
		return err
	}
	q := d.namedQuery("PoolMetricFinding")
	count, err := q.LintWarning.Where(q.LintWarning.SessionID.Eq(session), q.LintWarning.RuleID.Eq("pool_saturation_metric"), q.LintWarning.Message.Eq(message)).Count()
	if err != nil {
		return err
	}
	if count == 0 {
		w := &LintWarning{SessionID: session, RuleID: "pool_saturation_metric", Message: message, Severity: "warning", CreatedAt: window}
		if err := q.LintWarning.Create(w); err != nil {
			return err
		}
		d.changed("lint", "lint")
	}
	link := "/metrics?metric=" + url.QueryEscape(metric) + "&service=" + url.QueryEscape(service) + "&session=" + url.QueryEscape(session)
	return d.RecordNotification(&NotificationRecord{Source: "issue", SourceID: message, Severity: "warning", Title: "Connection pool saturation", Body: message, Link: link, DedupeKey: "pool-metric:" + session + ":" + message})
}

func (d *DB) InsertLintWarning(w *LintWarning) error {
	return d.InsertLintWarnings([]*LintWarning{w})
}

// InsertLintWarnings keeps each warning while coalescing database and inbox
// writes for a group of spans. Notifications retain their existing dedupe key.
func (d *DB) InsertLintWarnings(warnings []*LintWarning) error {
	if len(warnings) == 0 {
		return nil
	}
	if d.batcher != nil {
		if err := d.batcher.AppendLintWarnings(warnings); err != nil {
			return err
		}
	} else if err := d.namedQuery("InsertLintWarnings").LintWarning.Create(warnings...); err != nil {
		return err
	}
	d.changed("lint", "lint", "trace")
	return d.recordLintNotifications(warnings)
}

// InsertMissingTraceLints makes repeated analysis and late-arriving spans
// idempotent. One notification summarizes the rule; every offending span still
// gets its own lint record.
func (d *DB) InsertMissingTraceLints(traceID, ruleID string, warnings []*LintWarning) (int, error) {
	if len(warnings) == 0 {
		return 0, nil
	}
	d.traceLintMu.Lock()
	defer d.traceLintMu.Unlock()
	q := d.namedQuery("TraceLintExisting")
	existing, err := q.LintWarning.Where(q.LintWarning.TraceID.Eq(traceID), q.LintWarning.RuleID.Eq(ruleID)).Find()
	if err != nil {
		return 0, err
	}
	seen := make(map[string]bool, len(existing))
	for _, w := range existing {
		seen[w.SpanID] = true
	}
	missing := make([]*LintWarning, 0, len(warnings))
	for _, w := range warnings {
		if seen[w.SpanID] || (d.batcher != nil && d.batcher.HasPendingLint(traceID, ruleID, w.SpanID)) {
			continue
		}
		missing = append(missing, w)
		seen[w.SpanID] = true
	}
	if len(missing) == 0 {
		return 0, nil
	}
	if d.batcher != nil {
		if err = d.batcher.AppendLintWarnings(missing); err != nil {
			return 0, err
		}
	} else if err = d.namedQuery("TraceLintInsertMissing").LintWarning.Create(missing...); err != nil {
		return 0, err
	}
	d.changed("lint", "lint", "trace")
	w := missing[0]
	err = d.RecordNotification(&NotificationRecord{
		Source: "lint", SourceID: traceID + ":" + ruleID, Severity: w.Severity,
		Title: "Lint: " + ruleID, Body: w.Message, Link: "/traces/" + traceID,
		DedupeKey: "trace-lint:" + traceID + ":" + ruleID,
	})
	return len(missing), err
}

func (d *DB) ListLintWarnings(sessionID string) ([]*LintWarning, error) {
	if err := d.flushPendingLints(); err != nil {
		return nil, err
	}
	rows, err := d.query.LintWarning.ListWithTraceIssues(sessionID)
	if err != nil {
		return nil, err
	}
	result := make([]*LintWarning, len(rows))
	for i := range rows {
		result[i] = &rows[i]
	}
	return result, nil
}

func (d *DB) UpsertTraceIssue(issue *TraceIssue) error {
	// DuckDB rejects ON CONFLICT assignments to indexed columns even when
	// their values do not change. A finding's identity is immutable; its
	// fingerprint and other evidence can change when late spans arrive.
	if err := d.namedQuery("UpsertTraceIssue").TraceIssue.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"fingerprint", "count", "wasted_ns", "parent_span_id", "example_span_id", "created_at"}),
	}).Create(issue); err != nil {
		return err
	}
	return d.RecordNotification(&NotificationRecord{
		Source: "issue", SourceID: issue.ID, Severity: "warning",
		Title: "Performance issues", Body: fmt.Sprintf("%s (%d)", issue.Kind, issue.Count),
		Link: "/traces/" + issue.TraceID, DedupeKey: "issue:" + issue.ID,
	})
}

func (d *DB) GetTraceIssues(traceID string, scope ...string) ([]*TraceIssue, error) {
	q := d.query.TraceIssue.Where(d.query.TraceIssue.TraceID.Eq(traceID))
	if session := optionalScope(scope, 0); session != "" {
		q = q.Where(d.query.TraceIssue.SessionID.Eq(session))
	}
	result, err := q.Order(d.query.TraceIssue.WastedNs.Desc()).Find()
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = []*TraceIssue{}
	}
	return result, nil
}

// ListTraceIssuesBySession returns every detector finding for a session.
func (d *DB) ListTraceIssuesBySession(sessionID string) ([]*TraceIssue, error) {
	return d.query.TraceIssue.Where(d.query.TraceIssue.SessionID.Eq(sessionID)).
		Order(d.query.TraceIssue.WastedNs.Desc()).Find()
}

// DeleteObsoleteTraceIssues removes superseded findings after a complete analysis.
func (d *DB) DeleteObsoleteTraceIssues(traceID, sessionID, kind string, keep []string) error {
	return d.DeleteObsoleteTraceIssuesBatch([]string{traceID}, sessionID, kind, keep)
}

// DeleteObsoleteTraceIssuesBatch reconciles one kind for traces in one session.
// Finding IDs are globally unique, so the union of retained IDs is sufficient.
func (d *DB) DeleteObsoleteTraceIssuesBatch(traceIDs []string, sessionID, kind string, keep []string) error {
	if len(traceIDs) == 0 {
		return nil
	}
	q := d.namedQuery("DeleteObsoleteTraceIssues")
	rows := q.TraceIssue.Where(q.TraceIssue.TraceID.In(traceIDs...), q.TraceIssue.SessionID.Eq(sessionID), q.TraceIssue.Kind.Eq(kind))
	if len(keep) > 0 {
		rows = rows.Where(q.TraceIssue.ID.NotIn(keep...))
	}
	_, err := rows.Delete()
	return err
}
