package mcp

import (
	"context"
	"fmt"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	toongo "github.com/toon-format/toon-go"
)

const (
	schemaURI = "spaniel://schema"
	guideURI  = "spaniel://guide"
)

// registerResourcesAndPrompts adds MCP resources (schema, guide) and prompt
// templates for common debugging workflows (issue #104).
func (h *handler) registerResourcesAndPrompts(s *mcpsdk.Server) {
	s.AddResource(&mcpsdk.Resource{
		URI:         schemaURI,
		Name:        "spaniel-db-schema",
		Title:       "Spaniel DuckDB schema",
		Description: "Live table/column listing for the telemetry database, for writing query_sql queries.",
		MIMEType:    "text/toon",
	}, h.readSchemaResource)

	s.AddResource(&mcpsdk.Resource{
		URI:         guideURI,
		Name:        "spaniel-guide",
		Title:       "Using Spaniel via MCP",
		Description: "How Spaniel's data model and tools fit together for debugging traces.",
		MIMEType:    "text/markdown",
	}, h.readGuideResource)

	h.registerDynamicResources(s)

	addTOONTool(s, &mcpsdk.Tool{
		Name:        "investigate_incident",
		Description: "Gather bounded, read-only incident evidence from ingestion health, alerts, service errors, and slow spans, with next investigation steps and uncertainty.",
		Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: true},
	}, h.investigateIncident)

	addTOONTool(s, &mcpsdk.Tool{
		Name:        "compare_session_to_baseline",
		Description: "Return the complete read-only workflow for comparing a Spaniel session to its baseline. This tool mirrors the MCP prompt so clients that do not expose prompts can still invoke the workflow natively.",
		Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: true},
	}, h.compareSessionToBaseline)

	addTOONTool(s, &mcpsdk.Tool{
		Name:        "draft_observability_pack",
		Description: "Return the workflow for drafting and validating a dashboard and alert pack from observed telemetry. This tool mirrors the MCP prompt for clients that do not expose prompts; it grants no permission to write.",
		Annotations: &mcpsdk.ToolAnnotations{ReadOnlyHint: true},
	}, h.draftObservabilityPack)

	s.AddPrompt(&mcpsdk.Prompt{
		Name:        "investigate_incident",
		Description: "Run a cross-signal incident investigation using alerts, notifications, ingestion health, traces, spans, logs, and metrics.",
		Arguments: []*mcpsdk.PromptArgument{
			{Name: "focus", Description: "optional alert id, service name, symptom, or error text", Required: false},
		},
	}, promptInvestigateIncident)

	s.AddPrompt(&mcpsdk.Prompt{
		Name:        "compare_session_to_baseline",
		Description: "Compare a session to its baseline across timings, issues, route coverage, logs, and metrics.",
		Arguments: []*mcpsdk.PromptArgument{
			{Name: "baseline", Description: "baseline session id or label", Required: false},
			{Name: "compare", Description: "comparison session id or label; defaults to active", Required: false},
		},
	}, promptCompareSessionToBaseline)

	s.AddPrompt(&mcpsdk.Prompt{
		Name:        "draft_observability_pack",
		Description: "Design a cohesive dashboard and alert set from real telemetry, validate it, and optionally apply it when explicitly requested and writes are available.",
		Arguments: []*mcpsdk.PromptArgument{
			{Name: "goal", Description: "what the dashboard and alerts should help observe", Required: true},
			{Name: "service", Description: "optional service to focus on", Required: false},
		},
	}, promptDraftObservabilityPack)
}

func (h *handler) readSchemaResource(ctx context.Context, _ *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	cols, rows, _, err := h.store.ReadOnlyQuery(ctx,
		"SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = 'main' ORDER BY table_name, ordinal_position",
		5000)
	if err != nil {
		return nil, fmt.Errorf("read schema: %w", err)
	}
	_ = cols
	type schemaColumn struct {
		TableName  string `json:"table_name"`
		ColumnName string `json:"column_name"`
		DataType   string `json:"data_type"`
	}
	items := make([]schemaColumn, 0, len(rows))
	for _, r := range rows {
		items = append(items, schemaColumn{TableName: fmt.Sprint(r[0]), ColumnName: fmt.Sprint(r[1]), DataType: fmt.Sprint(r[2])})
	}
	data, err := toongo.Marshal(struct {
		Columns []schemaColumn `json:"columns"`
	}{Columns: items})
	if err != nil {
		return nil, fmt.Errorf("encode schema as TOON: %w", err)
	}
	return &mcpsdk.ReadResourceResult{
		Contents: []*mcpsdk.ResourceContents{{URI: schemaURI, MIMEType: "text/toon", Text: string(data)}},
	}, nil
}

const agentInstructions = `Signal queries use terms, field:value (contains), field=value, !=, <, >, parentheses and AND/OR/NOT (or &&/||/!); attributes.KEY and resource.KEY address attributes. Spaniel dashboard and alert SQL supports $session_id, bound to the active telemetry session. Dashboard SQL can also bind declared dashboard variables by name (for example $service); pass overrides as values, never interpolate SQL. Read spaniel://guide for workflows, query contracts, and write semantics.`

const spanielGuide = `# Using Spaniel via MCP

Spaniel stores local OpenTelemetry data in DuckDB and exposes it through these tools.

## Data model
- **spans** — units of work in a trace (trace_id, span_id, parent_span_id, service, name, duration, status, attributes JSON).
- **logs** — log records, correlated to spans via trace_id/span_id.
- **metrics** — metric data points with exemplar links to traces.
- **sessions** — recording buckets; one is "active" (new telemetry lands there). Mark one as a baseline to diff against.
- **trace_issues** — detected problems: n_plus_one, error_chain, chatty_http, slow DB, etc.
- **lint_warnings** — OpenTelemetry semantic-convention violations.

## Typical workflow
1. list_traces (or search) to find a trace of interest.
2. get_trace to see the full waterfall plus its issues, correlated logs, and lint.
3. get_span for full attributes/events on a specific span.
4. get_service_summary / list_lint_warnings / list_slow_spans to find what to fix.
5. After a code change, diff_sessions(baseline, compare) to confirm it helped.

Dashboard and alert definitions can be inspected, validated, previewed, and
exported as YAML. With writes enabled, apply_* accepts typed MCP input while
import_* accepts the portable YAML document. Exported dashboard and alert YAML
includes a stable id: keep it to update that object, or remove it to create a
copy. Mutating tools are absent unless the server enables MCP writes.

Structured tools return both compact TOON text and typed structured content; integers outside the JavaScript safe range are decimal strings so timestamps and revisions retain precision. Execution errors carry a code, message, and nullable retryable flag in structured content; validate input errors may use the MCP protocol response instead. A transient error does not by itself make a mutation safe to retry. YAML exports return text. Dynamic resources use
spaniel://dashboards/{dashboard_id}, spaniel://alerts/{alert_id},
spaniel://spans/{session_id}/{span_id}, spaniel://traces/{session_id}/{trace_id},
and scoped log/metric templates. One-ID span and trace resources use the active
session. Explicit session IDs preserve scope across drill-downs. Clients can attach these live objects as model context.

## Dashboard and alert SQL parameters
- $session_id is a built-in SQL parameter bound to the active session. It is reserved and cannot be declared as a dashboard variable.
- Dashboard variables are declared in the dashboard definition and bound as $name; run_dashboard_panel accepts validated overrides. Values are bound parameters, not SQL fragments.
- Alert SQL supports $session_id; dashboard variables are not alert parameters. query_sql does not automatically bind these parameters.
- Read a complete definition with get_dashboard or get_alert before editing. apply_dashboard and apply_alert replace the full definition: preserve fields you want to keep and pass expected_updated_at to detect conflicts. Use dry_run and validate_* before applying. delete_* removes local definitions; file-managed definitions must be changed at their source.

## Agent summaries and attribute filters
- get_service_summary gives one service's span counts/latency/errors, top operations/findings, dependencies, and signal freshness. Coverage is explicitly session-wide.
- list_attribute_keys / list_attribute_values discover keys and values by session, service, time, signal, and scope. Log discovery currently covers record attributes. Pages return has_more.
- attributes and resource_attributes maps filter list_traces, list_slow_spans, and get_metric_series before limits. query_logs also accepts resource_attributes; only newly ingested logs contain resource data. All pairs match on the same record; trace filters may match any one span. Root filters retain their existing meaning.
- Top-level keys are literal (including dots); scalar values compare as text. Empty strings differ from missing keys. Discovery values include JSON types and counts.

## Signal query output
query_spans, query_traces, query_metrics, and query_logs return schema-known
JSON columns as structured values. TOON 4.4 uses nested table headers for
uniform objects and list form for rows with incompatible fields, including
populated events and links. Dotted telemetry keys are literal.

Reconstruct each row's OpenTelemetry attributes before using them:
1. Start with common_attributes when present. It applies to every row.
2. If the row has attributes_id, include attribute_sets[attributes_id].
3. Merge the row's inline attributes on top. These are the per-row fields.
   When any shared attributes apply, a missing inline attributes field means
   the shared values are the complete attribute object.

For example, the following rows both have deployment.environment=production
and their own outcome value:

    common_attributes:
      deployment.environment: production
    rows[2]{attributes{outcome},duration_ns}:
      completed,100
      interrupted,200

When a page has a resources object, look up a row's resource_id in that
object to reconstruct its resource. References are local to a single page.
Rows without a resource_id use the inline resource field if present. Span
queries put the records in rows, and query_logs uses logs.

    resources:
      r0:
        service.name: crosswinds-client
    rows[2]{attributes{feedback.kind},resource_id}:
      sustained,r0
      instant,r0

## Escape hatch
query_sql runs read-only SQL directly against the tables above — use it for
custom aggregations the typed tools don't cover. Read the spaniel://schema
resource for column names.
`

func (h *handler) readGuideResource(_ context.Context, _ *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
	return &mcpsdk.ReadResourceResult{
		Contents: []*mcpsdk.ResourceContents{{URI: guideURI, MIMEType: "text/markdown", Text: spanielGuide}},
	}, nil
}

// userPrompt builds a single-user-message prompt result.
func userPrompt(desc, text string) (*mcpsdk.GetPromptResult, error) {
	return &mcpsdk.GetPromptResult{
		Description: desc,
		Messages: []*mcpsdk.PromptMessage{{
			Role:    "user",
			Content: &mcpsdk.TextContent{Text: text},
		}},
	}, nil
}

type InvestigateIncidentInput struct {
	Focus     string    `json:"focus,omitempty" jsonschema:"optional symptom or investigation guidance"`
	Service   string    `json:"service,omitempty" jsonschema:"optional service filter"`
	SessionID string    `json:"session_id,omitempty" jsonschema:"session id; defaults to active session"`
	FromNs    UnixNanos `json:"from_ns,omitempty" jsonschema:"start of observation window, Unix nanoseconds; defaults to one hour before end"`
	ToNs      UnixNanos `json:"to_ns,omitempty" jsonschema:"end of observation window, Unix nanoseconds; defaults to now"`
}

type CompareSessionToBaselineInput struct {
	Baseline string `json:"baseline,omitempty" jsonschema:"baseline session id or label; omit to use the session marked as baseline"`
	Compare  string `json:"compare,omitempty" jsonschema:"comparison session id or label; omit to use the active session"`
}

type DraftObservabilityPackInput struct {
	Goal    string `json:"goal" jsonschema:"what the dashboard and alerts should help observe"`
	Service string `json:"service,omitempty" jsonschema:"optional service to focus on"`
}

type WorkflowPromptOutput struct {
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

func (h *handler) compareSessionToBaseline(_ context.Context, _ *mcpsdk.CallToolRequest, in CompareSessionToBaselineInput) (*mcpsdk.CallToolResult, WorkflowPromptOutput, error) {
	description, instructions := compareSessionToBaselineWorkflow(in.Baseline, in.Compare)
	return nil, WorkflowPromptOutput{Description: description, Instructions: instructions}, nil
}

func (h *handler) draftObservabilityPack(_ context.Context, _ *mcpsdk.CallToolRequest, in DraftObservabilityPackInput) (*mcpsdk.CallToolResult, WorkflowPromptOutput, error) {
	description, instructions := draftObservabilityPackWorkflow(in.Goal, in.Service)
	return nil, WorkflowPromptOutput{Description: description, Instructions: instructions}, nil
}

func promptInvestigateIncident(_ context.Context, req *mcpsdk.GetPromptRequest) (*mcpsdk.GetPromptResult, error) {
	focus := ""
	if req != nil && req.Params != nil {
		focus = req.Params.Arguments["focus"]
	}
	description, instructions := investigateIncidentWorkflow(focus)
	return userPrompt(description, instructions)
}

func investigateIncidentWorkflow(focus string) (string, string) {
	focusText := "the most urgent current symptom"
	if focus != "" {
		focusText = fmt.Sprintf("%q", focus)
	}
	return "Investigate an incident across Spaniel signals",
		fmt.Sprintf("Act as the incident investigator for %s. Build a timestamped evidence chain; do not infer causality from correlation alone.\n\n"+
			"1. Call get_server_info and get_ingestion_health first so missing telemetry is not mistaken for healthy behavior.\n"+
			"2. Call list_alerts(state=attention), list_notifications, and list_alert_history to identify the active symptom and its first transition.\n"+
			"3. Use list_traces/search, get_trace, get_span, query_logs, get_metrics, and get_metric_series to correlate the symptom across signals.\n"+
			"4. Separate confirmed facts, likely causes, and unknowns. Name the earliest causal-looking change, the blast radius, and the safest next diagnostic action.\n"+
			"5. Do not acknowledge or silence anything unless the user explicitly asked you to take that operator action.", focusText)
}

func promptCompareSessionToBaseline(_ context.Context, req *mcpsdk.GetPromptRequest) (*mcpsdk.GetPromptResult, error) {
	baseline, compare := "", ""
	if req != nil && req.Params != nil {
		baseline = req.Params.Arguments["baseline"]
		compare = req.Params.Arguments["compare"]
	}
	description, instructions := compareSessionToBaselineWorkflow(baseline, compare)
	return userPrompt(description, instructions)
}

func compareSessionToBaselineWorkflow(baseline, compare string) (string, string) {
	pickBaseline := "find the session marked as a baseline"
	if baseline != "" {
		pickBaseline = fmt.Sprintf("use baseline %q", baseline)
	}
	pickCompare := "use the active session as the comparison"
	if compare != "" {
		pickCompare = fmt.Sprintf("use comparison session %q", compare)
	}
	return "Compare a session to a baseline",
		fmt.Sprintf("Produce a regression report grounded in Spaniel evidence.\n\n"+
			"1. Call list_sessions; %s and %s.\n"+
			"2. Call diff_sessions, then inspect the most regressed traces/spans and relevant logs and metric series.\n"+
			"3. Call get_coverage for both session scopes when possible; distinguish newly dark routes from routes that simply received no traffic.\n"+
			"4. Report improvements as well as regressions. Rank changes by user impact and absolute time, and call out sampling or ingestion-health differences that weaken the comparison.", pickBaseline, pickCompare)
}

func promptDraftObservabilityPack(_ context.Context, req *mcpsdk.GetPromptRequest) (*mcpsdk.GetPromptResult, error) {
	goal, service := "", ""
	if req != nil && req.Params != nil {
		goal = req.Params.Arguments["goal"]
		service = req.Params.Arguments["service"]
	}
	description, instructions := draftObservabilityPackWorkflow(goal, service)
	return userPrompt(description, instructions)
}

func draftObservabilityPackWorkflow(goal, service string) (string, string) {
	scope := "across the active session"
	if service != "" {
		scope = fmt.Sprintf("for service %q", service)
	}
	return "Draft a dashboard and alert pack from observed telemetry",
		fmt.Sprintf("Design an observability pack %s for this goal: %q. Base it on fields and values actually present in Spaniel, not guessed schemas.\n\n"+
			"1. Inspect get_server_info, list_services, get_metrics, query_sql, and spaniel://schema. Review existing dashboards and alerts to avoid duplication.\n"+
			"2. Draft one coherent dashboard definition and the smallest useful alert set. Prefer queries that share explicit variables and return renderer-compatible shapes.\n"+
			"3. Call validate_dashboard and validate_alert for every definition. Repair validation failures before presenting anything.\n"+
			"4. By default, stop after showing the validated draft. Only call apply_dashboard/apply_alert if the user explicitly asked to save or apply it and get_server_info reports writes_enabled=true. A prompt is guidance, not permission.\n"+
			"5. Summarize why each panel and alert exists, expected signal volume, and likely false-positive modes.", scope, goal)
}
