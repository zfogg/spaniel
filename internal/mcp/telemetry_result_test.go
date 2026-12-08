package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	toongo "github.com/toon-format/toon-go"
	"github.com/zfogg/spaniel/internal/storage"
)

var spanTelemetry = telemetryResult{
	rowKey: "rows", columns: []string{"attributes"}, children: []string{"events", "links"}, resource: true,
}

func TestTelemetryTOONRoundTrip(t *testing.T) {
	tests := []struct {
		name, input, header string
	}{
		{"primitive", `[{"status":"{\"x\":1}","count":1},{"status":"null","count":2}]`, "rows[2]{count,status}:"},
		{"nested", `[{"attributes":"{\"a.b\":{\"c\":{\"value\":\"雪,\\\"x\\\"\\n\"}},\"on\":true}"},{"attributes":"{\"on\":null,\"a.b\":{\"c\":{\"value\":false}}}"}]`, "rows[2]{attributes{a.b{c{value}},on}}:"},
		{"uneven", `[{"attributes":"{\"a.b\":null}"},{"attributes":"{\"other\":false}"},{"attributes":"null"},{}]`, "rows[4]:"},
		{"empties", `[{"attributes":"{}","events":[],"links":null},{"attributes":"[]","events":null,"links":[]}]`, "rows[2]:"},
		{"arrays", `[{"attributes":"{\"items\":[[],{},null,[true,false]]}","events":[{"attributes":"{\"a\":2.25}","time_ns":1794074157898417901}],"links":[{"attributes":"{\"id\":18446744073709551615,\"time\":1.794074157898417901e18}"}]}]`, "rows[1]:"},
		{"null-object", `[{"attributes":"null"},{"attributes":"{\"a\":1}"}]`, "rows[2]:"},
		{"quoted-keys", `[{"attributes":"{\"x,y\":{\"a{b}\":\"#literal\"}}"}]`, `rows[1]{attributes{"x,y"{"a{b}"}}}:`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := map[string]any{"rows": json.RawMessage(tt.input)}
			wire, typed, err := spanTelemetry.encode(input)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(wire), tt.header+"\n") {
				t.Fatalf("header %q absent from:\n%s", tt.header, wire)
			}
			requireTOONRoundTrip(t, wire, typed)
			if tt.name == "arrays" {
				for _, exact := range []string{`"1794074157898417901"`, `"18446744073709551615"`} {
					if !bytes.Contains(wire, []byte(exact)) {
						t.Fatalf("exact integer %s absent from:\n%s", exact, wire)
					}
				}
			}
		})
	}
}

func TestTelemetryMalformedJSON(t *testing.T) {
	for _, row := range []map[string]any{
		{"attributes": `{"bad"`},
		{"resource": `{} null`},
		{"events": []any{map[string]any{"attributes": "not JSON"}}},
		{"links": []any{map[string]any{"attributes": " "}}},
	} {
		_, _, err := spanTelemetry.encode(map[string]any{"rows": []any{row}})
		if err == nil || !strings.Contains(err.Error(), "invalid JSON") {
			t.Errorf("malformed row %v: %v", row, err)
		}
	}
}

func TestTelemetryResourceDictionary(t *testing.T) {
	long := strings.Repeat("multi-region-service-", 10)
	resources := []string{
		fmt.Sprintf(`{"service.name":%q,"meta":{"count":1e2,"enabled":true}}`, long),
		fmt.Sprintf(`{"meta":{"enabled":true,"count":100.00},"service.name":%q}`, long),
		fmt.Sprintf(`{"service.name":%q,"meta":{"count":"100","enabled":true}}`, long),
		"null",
		"",
	}
	rows := make([]map[string]any, len(resources))
	for i, resource := range resources {
		rows[i] = map[string]any{"name": "sample"}
		if resource != "" {
			rows[i]["resource"] = resource
		}
	}
	input := map[string]any{"rows": rows}
	wire, typed, err := spanTelemetry.encode(input)
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := spanTelemetry.encode(input)
	if err != nil || !bytes.Equal(wire, again) {
		t.Fatalf("non-deterministic encoding: %v", err)
	}
	requireTOONRoundTrip(t, wire, typed)
	page := typed.(map[string]any)
	dictionary := page["resources"].(map[string]any)
	if len(dictionary) != 2 {
		t.Fatalf("resource count: %v", dictionary)
	}
	for i, item := range page["rows"].([]any) {
		row := item.(map[string]any)
		switch i {
		case 0, 1, 2:
			wantID := []string{"r0", "r0", "r1"}[i]
			want := map[string]any{"resource": resources[i]}
			if err := decodeTelemetryColumns(want, []string{"resource"}); err != nil {
				t.Fatal(err)
			}
			if row["resource_id"] != wantID {
				t.Fatalf("row %d: %v", i, row)
			}
			requireSameJSON(t, dictionary[wantID], want["resource"])
		case 3, 4:
			if value, exists := row["resource"]; value != nil || exists != (i == 3) || row["resource_id"] != nil {
				t.Fatalf("row %d: %v", i, row)
			}
		}
	}

	for _, rows := range [][]map[string]any{rows[:1], {
		{"resource": `{"a":1}`},
		{"resource": `{"a":1}`},
	}} {
		_, typed, err := spanTelemetry.encode(map[string]any{"rows": rows})
		if err != nil || typed.(map[string]any)["resources"] != nil {
			t.Fatalf("expected inline resources: %v (%v)", typed, err)
		}
	}
}

func TestTelemetrySharedAttributes(t *testing.T) {
	long := strings.Repeat("shared-service/", 12)
	rows := []map[string]any{
		{"attributes": fmt.Sprintf(`{"deployment.name":%q,"nested":{"count":10.00},"outcome":"completed"}`, long)},
		{"attributes": fmt.Sprintf(`{"nested":{"count":1e1},"deployment.name":%q,"outcome":"interrupted"}`, long)},
		{"attributes": fmt.Sprintf(`{"deployment.name":%q,"nested":{"count":10},"outcome":"timeout"}`, long)},
	}
	wantShared := map[string]any{"deployment.name": long, "nested": map[string]any{"count": 10}}
	for _, allRows := range []bool{true, false} {
		t.Run(fmt.Sprintf("all_rows=%t", allRows), func(t *testing.T) {
			input := rows
			if !allRows {
				input = append(append([]map[string]any(nil), rows...), map[string]any{}, map[string]any{"attributes": "{}"}, map[string]any{"attributes": "null"})
			}
			wire, typed, err := spanTelemetry.encode(map[string]any{"rows": input})
			if err != nil {
				t.Fatal(err)
			}
			requireTOONRoundTrip(t, wire, typed)
			out := typed.(map[string]any)
			if allRows {
				requireSameJSON(t, out["common_attributes"], wantShared)
				if _, exists := out["attribute_sets"]; exists || strings.Contains(string(wire), "attributes_id") {
					t.Fatalf("unexpected row references in:\n%s", wire)
				}
			} else {
				requireSameJSON(t, out["attribute_sets"], map[string]any{"a0": wantShared})
				if _, exists := out["common_attributes"]; exists {
					t.Fatalf("unexpected page attributes in:\n%s", wire)
				}
			}
			for i, item := range out["rows"].([]any) {
				row := item.(map[string]any)
				if i < len(rows) {
					if !allRows && row["attributes_id"] != "a0" {
						t.Fatalf("unresolved attributes: %v", row)
					}
					original := maps.Clone(rows[i])
					if err := decodeTelemetryColumns(original, []string{"attributes"}); err != nil {
						t.Fatal(err)
					}
					reconstructed := maps.Clone(wantShared)
					maps.Copy(reconstructed, row["attributes"].(map[string]any))
					requireSameJSON(t, reconstructed, original["attributes"])
				} else {
					attributes, present := row["attributes"]
					if row["attributes_id"] != nil || present != (i != 3) || (i == 5 && attributes != nil) {
						t.Fatalf("changed missing/empty/null attributes: %v", row)
					}
					if i == 4 {
						requireSameJSON(t, attributes, map[string]any{})
					}
				}
			}
		})
	}
}

func TestTelemetrySmallSharedAttributesStayInline(t *testing.T) {
	input := map[string]any{"rows": []map[string]any{
		{"attributes": `{"k":1}`},
		{"attributes": `{"k":1}`},
	}}
	wire, typed, err := spanTelemetry.encode(input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), "rows[2]{attributes{k}}:") {
		t.Fatalf("expected compact inline attributes:\n%s", wire)
	}
	requireTOONRoundTrip(t, wire, typed)
}

func TestTelemetryQueryNativeOutput(t *testing.T) {
	cs, db := connect(t, Options{})
	session := db.ActiveSessionID()
	resource := `{"host.arch":"amd64","os.type":"windows","service.name":"crosswinds-client"}`
	const now int64 = 1794074157898417901
	for i, name := range []string{"interrupted", "completed", "instant"} {
		if err := db.InsertSpan(&storage.Span{
			SessionID: session, TraceID: name, SpanID: name, Name: name,
			StartNs: now - int64(i), Sampled: true, DurationNs: 313972900,
			Attributes: fmt.Sprintf(`{"feedback.kind":%q,"outcome":%q}`, []string{"sustained", "sustained", "instant"}[i], name), Resource: resource,
		}); err != nil {
			t.Fatal(err)
		}
	}
	call := func(tool string, args map[string]any) (string, map[string]any) {
		t.Helper()
		result, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || result.IsError {
			t.Fatalf("%s: %#v (%v)", tool, result, err)
		}
		wire := result.Content[0].(*mcpsdk.TextContent).Text
		requireTOONRoundTrip(t, []byte(wire), result.StructuredContent)
		return wire, result.StructuredContent.(map[string]any)
	}
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var advertised bool
	for _, tool := range tools.Tools {
		if tool.Name == "query_spans" {
			schema, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			advertised = strings.Contains(tool.Description, "Apply common_attributes to every row") &&
				strings.Contains(tool.Description, "attribute_sets[attributes_id]") &&
				bytes.Contains(schema, []byte(`"common_attributes"`)) &&
				bytes.Contains(schema, []byte(`"attribute_sets"`))
		}
	}
	if !advertised {
		t.Fatal("query_spans must advertise the shared attribute contract")
	}
	for _, tool := range []string{"query_spans", "query_traces"} {
		wire, page := call(tool, nil)
		if !strings.Contains(wire, "rows[3]{attributes{feedback.kind,outcome},") || strings.Count(wire, "crosswinds-client") != 1 {
			t.Fatalf("%s:\n%s", tool, wire)
		}
		row := page["rows"].([]any)[0].(map[string]any)
		if row["start_ns"] != "1794074157898417901" || row["resource_id"] != "r0" || row["events"] != nil || row["links"] != nil {
			t.Fatalf("%s row: %v", tool, row)
		}
	}
	for i := range 3 {
		id := fmt.Sprintf("shared-%d", i)
		if err := db.InsertSpan(&storage.Span{
			SessionID: session, TraceID: id, SpanID: id, Name: "shared-attributes",
			StartNs:    now - int64(i) - 100,
			Attributes: fmt.Sprintf(`{"deployment.name":%q,"outcome":%d}`, strings.Repeat("long-test-service-", 10), i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	sharedWire, sharedPage := call("query_spans", map[string]any{"query": "name=shared-attributes"})
	if !strings.Contains(sharedWire, "common_attributes:") || strings.Contains(sharedWire, "attributes_id") ||
		len(sharedPage["rows"].([]any)) != 3 {
		t.Fatalf("shared attributes:\n%s", sharedWire)
	}
	wire, page := call("query_spans", map[string]any{"limit": 1, "page": 2, "query": "name!=shared-attributes"})
	if page["has_more"] != true || page["resources"] != nil || !strings.Contains(wire, "resource{host.arch,os.type,service.name}") {
		t.Fatalf("second page:\n%s", wire)
	}

	if err := db.InsertSpanEvents([]*storage.SpanEvent{
		{SessionID: session, TraceID: "interrupted", SpanID: "interrupted", Name: "event", TimeNs: now + 1, Attributes: `{"span.inner":{"value":"雪,\n"}}`},
		{SessionID: session, TraceID: "other", SpanID: "interrupted", Name: "other-event", TimeNs: now + 2, Attributes: `{}`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertSpanLinks([]*storage.SpanLink{
		{SessionID: session, TraceID: "interrupted", SpanID: "interrupted", LinkedTraceID: "linked", LinkedSpanID: "target", Attributes: `{"extra":[true,null,{}]}`},
	}); err != nil {
		t.Fatal(err)
	}
	wire, page = call("query_spans", map[string]any{"query": "name!=shared-attributes"})
	row := page["rows"].([]any)[0].(map[string]any)
	if !strings.Contains(wire, "rows[3]:\n") || strings.Contains(wire, "other-event") || len(row["events"].([]any)) != 1 ||
		row["events"].([]any)[0].(map[string]any)["time_ns"] != "1794074157898417902" || len(row["links"].([]any)) != 1 {
		t.Fatalf("span details:\n%s", wire)
	}

	if err := db.InsertLog(&storage.Log{SessionID: session, Body: `{"looks":"structured"}`, TimestampNs: now, Attributes: `{"counter":9223372036854775807}`, Resource: "{}"}); err != nil {
		t.Fatal(err)
	}
	wire, page = call("query_logs", nil)
	row = page["logs"].([]any)[0].(map[string]any)
	if row["body"] != `{"looks":"structured"}` || row["attributes"].(map[string]any)["counter"] != "9223372036854775807" ||
		len(row["resource"].(map[string]any)) != 0 {
		t.Fatalf("log fields:\n%s", wire)
	}
	for i := range 3 {
		if err := db.InsertLog(&storage.Log{SessionID: session, Body: "repeat", TimestampNs: now + int64(i+1), Resource: resource}); err != nil {
			t.Fatal(err)
		}
	}
	wire, page = call("query_logs", map[string]any{"query": "body=repeat"})
	row = page["logs"].([]any)[0].(map[string]any)
	if row["resource_id"] != "r0" || strings.Count(wire, "crosswinds-client") != 1 {
		t.Fatalf("log resource dictionary:\n%s", wire)
	}
	if err := db.InsertMetric(&storage.Metric{
		SessionID: session, Name: "histogram", TimestampNs: now,
		Attributes: `{"literal.key":false}`, Resource: resource, BucketCounts: `[2,18446744073709551615]`,
		ScopeAttributes: `{"scope":{}}`, Exemplars: `[{"time_ns":1794074157898417901,"trace_id":"trace"}]`,
	}); err != nil {
		t.Fatal(err)
	}
	wire, page = call("query_metrics", nil)
	row = page["rows"].([]any)[0].(map[string]any)
	if row["bucket_counts"].([]any)[1] != "18446744073709551615" || row["scope_attributes"].(map[string]any)["scope"] == nil {
		t.Fatalf("metric fields:\n%s", wire)
	}
	wire, page = call("get_metric_series", map[string]any{"name": "histogram"})
	point := page["points"].([]any)[0].(map[string]any)
	if exemplar := point["exemplars"].([]any)[0].(map[string]any); exemplar["time_ns"] != "1794074157898417901" {
		t.Fatalf("metric exemplar:\n%s", wire)
	}
	if err := db.InsertSpan(&storage.Span{SessionID: session, TraceID: "bad", SpanID: "bad", StartNs: now + 1, Attributes: "invalid"}); err != nil {
		t.Fatal(err)
	}
	result, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "query_spans"})
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcpsdk.TextContent).Text, "invalid JSON in attributes") {
		t.Fatalf("malformed query result: %#v (%v)", result, err)
	}
}

func requireTOONRoundTrip(t *testing.T, wire []byte, want any) {
	t.Helper()
	decoded, err := toongo.DecodeString(string(wire))
	if err != nil {
		t.Fatalf("decode: %v\n%s", err, wire)
	}
	requireSameJSON(t, decoded, want)
}

func requireSameJSON(t *testing.T, got, want any) {
	t.Helper()
	canonical := func(value any) []byte {
		model, err := jsonModel(value)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(normalizeTelemetryNumbers(model))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	a, b := canonical(got), canonical(want)
	if !bytes.Equal(a, b) {
		t.Fatalf("round trip got %s, want %s", a, b)
	}
}

func TestTelemetryOutputSize(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		var oldRows, inlineRows []map[string]any
		for i := range 3 {
			row := map[string]any{
				"attributes":  `{"feedback.kind":"sustained","outcome":"completed"}`,
				"resource":    `{"host.arch":"amd64","os.type":"windows","service.name":"crosswinds-client"}`,
				"duration_ns": 313972900 + i, "sampled": true, "start_ns": int64(1794074157898417901 + i),
				"events": nil, "links": nil,
			}
			if mixed && i == 1 {
				row["attributes"] = `{"feedback.kind":"instant","tags":["urgent","local"]}`
			}
			oldRows = append(oldRows, row)
			inline := make(map[string]any, len(row))
			for k, v := range row {
				inline[k] = v
			}
			if err := decodeTelemetryColumns(inline, []string{"attributes", "resource"}); err != nil {
				t.Fatal(err)
			}
			inlineRows = append(inlineRows, inline)
		}
		envelope := func(rows []map[string]any) map[string]any {
			return map[string]any{"session_id": "development", "page": 1, "limit": 100, "total": len(rows), "has_more": false, "rows": rows}
		}
		old, err := toongo.Marshal(envelope(oldRows))
		if err != nil {
			t.Fatal(err)
		}
		inline, err := toongo.Marshal(envelope(inlineRows))
		if err != nil {
			t.Fatal(err)
		}
		selected, _, err := spanTelemetry.encode(envelope(oldRows))
		if err != nil {
			t.Fatal(err)
		}
		for _, sample := range []struct {
			name string
			text []byte
		}{{"escaped", old}, {"inline", inline}, {"selected", selected}} {
			t.Logf("size mixed=%t %s %d bytes base64=%s", mixed, sample.name, len(sample.text), base64.StdEncoding.EncodeToString(sample.text))
		}
	}
}
