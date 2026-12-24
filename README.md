<div align="center">

# spaniel

**Local OpenTelemetry viewer. Postman for your traces.**

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26+-00ADD8?logo=go)](https://go.dev)
[![OpenTelemetry](https://img.shields.io/badge/OTel-native-f5a800?logo=opentelemetry)](https://opentelemetry.io)

</div>

---

You run `docker compose up`. You hit an endpoint. It takes 800ms. You have no idea if it's Postgres, Redis, an N+1 query, or the downstream HTTP call. So you add `print()` statements. There has to be a better way.

**spaniel** is a cute, small, compact, but complete and powerful OpenTelemetry dashboard: a single binary for traces, spans, metrics, and logs, with custom lints, alerts, dashboards, and an MCP server built in. It is made so you do not need Grafana for your personal projects—though it is capable enough to use at work too—while keeping automatic N+1 detection, semantic-convention linting, session diffing, and the rest of your telemetry close at hand.

No Docker required. No cloud account. Nothing leaves your machine.

![spaniel demo: traces, spans, logs, metrics, services, lint, sessions](spaniel-demo.gif)

---

## Install

```bash
# macOS / Linux
brew install zfogg/tap/spaniel

# Go
go install github.com/zfogg/spaniel/cmd/spaniel@latest

# Docker
docker run -p 8080:8080 -p 4317:4317 -p 4318:4318 -v spaniel-data:/data ghcr.io/zfogg/spaniel:latest
```

## Quickstart

**1. Start spaniel** (browser opens automatically)

```bash
spaniel
```

**2. Point your app at it**

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
```

**3. Hit an endpoint. Traces appear live.**

That's it. No config files, no API keys, no YAML pipelines.

### Even faster: `spaniel run`

Don't want to export env vars or start the server separately? Wrap any
OpenTelemetry-instrumented command — spaniel boots itself if it isn't already
running, injects the OTLP endpoint, runs your process in a fresh session, and
prints a trace summary when it exits:

```bash
spaniel run -- pytest tests/integration/
spaniel run -- npm test
spaniel run -- ./my-server
```

Use `spaniel record -- <cmd>` to also mark the run as a baseline and pop open
the diff view when it finishes.

---

## Why not Grafana / Jaeger / Datadog?

| | spaniel | Grafana LGTM | Jaeger | Datadog |
|---|---|---|---|---|
| Single binary | ✓ | ✗ (4+ containers) | ✗ | ✗ |
| Zero config | ✓ | ✗ | ✗ | ✗ |
| N+1 detection | ✓ | ✗ | ✗ | paid |
| Semconv linter | ✓ | ✗ | ✗ | ✗ |
| Session diff | ✓ | ✗ | ✗ | ✗ |
| Local only / private | ✓ | ✓ | ✓ | ✗ |
| Cost | free | free | free | expensive |

spaniel is specifically built for the **local development loop**, not production monitoring. Use it on your laptop. Use Grafana or Datadog in prod.

---

## Features

### 🔍 Trace waterfall & flame graph

Click any trace to see a full waterfall view with parent-child span relationships, duration bars, and service color-coding. Toggle to flame graph mode to spot hot paths instantly. Click any span to inspect its attributes as a structured tree.

### ⚡ Automatic N+1 detection

spaniel fingerprints your DB spans and flags when the same query is called an excessive number of times within a single trace. It surfaces the offending parent span, the total wasted time, and the exact statement — without you having to count anything.

```
⚠ N+1 detected in GET /api/projects
  SELECT * FROM builds WHERE project_id = ? — called 47 times (220ms wasted)
  Likely origin: ProjectController.list [span_id: a3f2...]
```

### 🧹 Semantic convention linter

As spans arrive, spaniel validates them against the [OpenTelemetry Semantic Conventions](https://opentelemetry.io/docs/specs/semconv/) spec and flags violations in real time. Missing `db.system` on a database span? Wrong attribute name on an HTTP span? spaniel catches it before you ship.

```
12 spans with warnings this session:
  [error]  3 DB spans missing required attribute: db.system
  [warn]   8 spans with service.name = "unknown_service" — configure OTEL_SERVICE_NAME
  [warn]   1 span with zero duration — likely an instrumentation bug
```

### 🔀 Session diff

Mark any point in time as a baseline. Make your code change. Run again. spaniel diffs the two sessions and shows exactly what changed: new spans, removed spans, duration deltas per operation, attribute changes.

```
Session diff: "before refactor" → "after refactor"
  ✓ GET /api/builds        −18% faster  (820ms → 672ms)
  ✓ SELECT builds          −52% fewer calls  (47 → 3)
  △ POST /api/webhooks     +4% slower  (within noise)
```

```bash
spaniel session new "before refactor"
# ... make your change ...
spaniel session new "after refactor"
# open the diff view in the browser
```

### 🗺 Auto-generated service map

No config. spaniel builds a live dependency graph from your span data — which services are calling which, with call counts, average latency, and error rates on each edge.

### 📋 Log correlation

Full log viewer with severity filtering and free-text search. If a log has a `trace_id`, click it to jump directly to that trace in the waterfall. From any span, see the logs emitted during its execution window.

### 📈 Metrics with trace exemplars

spaniel ingests OTLP metrics too — gauges, counters, and histograms — and charts them with p50/p95/p99 percentile bands. When a metric point carries an exemplar, click it to jump straight to the trace that produced the outlier.

### 🎯 Instrumentation coverage

See which of your HTTP routes have ever been traced. Point spaniel at an OpenAPI 3 JSON or YAML spec with `--routes-file` and it computes a coverage percentage and lists the **dark routes** — endpoints in your spec that no trace has ever exercised.

### ⌨️ Works in the terminal too

Not everything needs a browser. spaniel ships a full set of TUI commands for the keyboard-first:

```bash
spaniel tui              # live seven-tab dashboard on a TTY; span/issue line stream in a pipe
spaniel logs tail        # follow logs with severity/service/trace filters
spaniel trace <id>       # shared live waterfall/span inspector for one trace
```

The interactive dashboard has traces, spans, metrics, logs, lints, dashboards and
alerts. Tab/Shift-Tab switch views; Enter inspects a row and Escape returns. The
single bottom shortcut row follows the focused tab, inspector or input. `? help`
opens the complete shortcut popup; while editing text, use `F2 help` and type `?`
normally. Popup arrows/page keys scroll and Escape closes it. Connection state
stays in the heading. Trace, span and full-log metadata use aligned tables with
ellipses for long fields; timestamps include relative ages (` • 2m ago` or ` • in 2m`).
Attribute tables preserve complete scrollable values.
`tui --session ID` pins a recording; omission follows the
active recording. Dashboards and alerts are read-only. Dashboard panels include
heatmaps, signed bars, gauges, proportional pie bars, and linked telemetry lists. `trace --session ID` uses
the same live inspector. See [TUI development](docs/watch-development.md) for
filter/history bounds and integration validation.


On a pipe these stream plain lines, so they compose with `grep`, `jq`, and friends.

### 📡 OTLP proxy mode

Already sending traces to Grafana Tempo or Datadog? Run spaniel as a transparent proxy — it stores locally and forwards to your upstream simultaneously. Zero changes to your existing OTel pipeline.

```bash
spaniel --forward http://tempo:4318
```

### 🤖 MCP server for AI agents

Spaniel speaks [MCP](https://modelcontextprotocol.io) over a streamable-HTTP endpoint at `/mcp`, so a coding agent (Claude Code / Desktop) can read the traces it just generated — find the slow span, see the detected N+1, diff against a baseline — and fix the code, no screenshots required. Includes a `query_sql` escape hatch (read-only by default) for ad-hoc DuckDB queries. See [MCP server](#mcp-server).

---

## How it works

spaniel is a single self-contained binary. No external services, no sidecar processes.

- **OTLP receiver** — accepts traces/logs/metrics over gRPC (`:4317`) and HTTP (`:4318`)
- **DuckDB** — stores telemetry in `/data/spaniel.duckdb` in Docker, or `~/.spaniel/spaniel.duckdb` when run natively; Docker data persists in the mounted volume
- **Ingestion pipeline** — normalizes, lints, runs detectors, publishes live updates via WebSocket
- **Embedded React UI** — served from the binary itself; opens in your browser at `http://localhost:8080`

```
your app  ──OTLP──►  spaniel :4317/:4318
                         │
                      DuckDB  (/data/ in Docker)
                         │
                    React UI  :8080
```

The Docker example mounts the named volume `spaniel-data` at `/data`, so the database survives container replacement. Native installations use `~/.spaniel/spaniel.duckdb` by default; the path can be changed with `--db-path` or configuration.

Data retention defaults to 7 days and 400 MB; old sessions are pruned automatically. Configure with `~/.spaniel/config.yaml` (or `/data/.spaniel/config.yaml` in Docker) or flags.

A few things for the paranoid and the high-volume:

- **Local-only by default**, but you can require named API tokens (`--api-token-security`, or `SPANIEL_API_TOKEN_SECURITY`) and serve over TLS (`--tls-cert` / `--tls-key`) if you expose it on a network.
- **Back-pressure built in** — optional per-source rate limiting (`--source-rps`) and sampling (`--sample-rate`) keep a chatty service from filling your disk, while always keeping errors, N+1s, and slow traces.

---

## API token security

Open **Settings → Security** (`/settings/security`) to create named API tokens,
set their expiry, revoke them, and enable protection. Tokens default to one calendar
year; **No expiry** removes that limit. Copy each secret when it is created: list
operations never reveal it again. All tokens grant full access.

Protection covers the HTTP API, WebSockets, MCP (including SQL), OTLP/HTTP and
OTLP/gRPC, browser telemetry ingestion, and debug endpoints. Static UI assets,
minimal health information and the browser authentication exchange remain public.
The browser prompts for a token and retries rejected requests once after sign-in;
it uses an HttpOnly session cookie rather than storing the API token in a URL or
browser storage. Revoking or expiring a token invalidates its sessions and streams.

The private `security.duckdb` lives next to the telemetry database, is never attached
to user SQL, and survives telemetry deletion/reset. Token secrets use
XChaCha20-Poly1305 authenticated encryption with a random data key. Argon2id
(64 MiB, three iterations, four lanes, random 16-byte salt) derives the wrapping
key from the encryption password. Password rotation preserves existing tokens.
The generated password is stored in `~/.spaniel/config.yaml`; keep that file private
and back it up with the security database. Possession of both permits decryption.

| Configuration | Flag | Environment |
| --- | --- | --- |
| `api_token_security` | `--api-token-security` | `SPANIEL_API_TOKEN_SECURITY` |
| `encryption_password` | `--encryption-password` | `SPANIEL_ENCRYPTION_PASSWORD` |

Explicit flags override environment variables, which override configuration.
Settings shows overrides and does not silently change them. Passwords are
write-only in the UI/API and redacted from `spaniel config show`.
Legacy `bearer_token` values are migrated to a named encrypted token at startup;
use named tokens for new integrations.

Send `Authorization: Bearer <token>` on API/MCP requests. For standard OTLP
exporters, set `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20<token>`.
The API returns HTTP **401** and a `WWW-Authenticate: Bearer` challenge for missing,
invalid, expired and revoked credentials. JSON codes are `token_required`,
`token_invalid`, `token_expired` and `token_revoked`. gRPC exports return
`Unauthenticated` with the corresponding reason.

```sh
spaniel token create --name backend
spaniel token create --name collector --expires-at 2027-11-02T12:00:00Z
spaniel token create --name automation --no-expiry
spaniel token list --json
spaniel token delete TOKEN_ID
```

CLI commands target a running server via `--api URL` and read an existing token
from `SPANIEL_BEARER_TOKEN` (or `--bearer-token-env NAME`). MCP exposes
`list_tokens`; `create_token` and `delete_token` require `mcp_allow_writes`.
SQL write permission does not grant access to the private security database.

**Locked out:** restart with `--api-token-security=false`, or set
`SPANIEL_API_TOKEN_SECURITY=false`. Alternatively edit `api_token_security: false`
in the settings file and restart, removing higher-priority overrides as needed.
Create and copy a replacement token, authenticate with it, and re-enable security.
Disabling protection preserves tokens. An incorrect encryption password fails
closed: restore the correct password rather than silently resetting the store.

For an isolated Beanaries qualification run, build `spaniel:issue-133` and run
`python scripts/beanaries-security.py --beanaries ~/src/beanaries`. The helper
creates separate Docker networks/volumes, loopback ports, and private generated
Compose/credential files under `.local/beanaries-security`. Native OTLP producers
receive distinct credentials; a Docker log bridge exports infrastructure logs
with each service's own token. It reports container health separately from
authentication success and fails if the full stack was not created. Keycloak
uses `KC_TRACING_HEADER_AUTHORIZATION`; Temporal uses standard OTLP trace headers.
Inspect startup diagnostics and exercise the services before treating the stack
as qualified. Preserve unrelated running stacks and never commit generated secrets.

## MCP server

Spaniel serves a [Model Context Protocol](https://modelcontextprotocol.io) endpoint at `http://localhost:8080/mcp` (streamable HTTP, enabled by default). It lets an AI agent query everything Spaniel knows about your run.

Add it to **Claude Code**:

```bash
claude mcp add --transport http spaniel http://localhost:8080/mcp
```

Or commit a project-scoped `.mcp.json` to your repo so collaborators get it automatically:

```json
{
  "mcpServers": {
    "spaniel": {
      "type": "http",
      "url": "http://localhost:8080/mcp"
    }
  }
}
```

For **Claude Desktop** (or any client using stdio), use Spaniel's built-in bridge.
Start Spaniel normally first, then configure the client to launch:

```json
{
  "mcpServers": {
    "spaniel": {
      "command": "spaniel",
      "args": ["mcp", "--url", "http://localhost:8080/mcp"]
    }
  }
}
```

Use the full path to the Spaniel binary if it is not on your client's `PATH`.
For Codex, the equivalent `.codex/config.toml` entry is:

```toml
[mcp_servers.spaniel]
command = "spaniel"
args = ["mcp", "--url", "http://localhost:8080/mcp"]
```

The bridge forwards tools, resources, prompts, and notifications to the running
server without opening DuckDB or starting another collector. Write access follows
the server's MCP setting. Stdout contains only MCP messages; diagnostics go to
stderr. Closing stdin ends the bridge and its HTTP session. For an authenticated
server, set `SPANIEL_BEARER_TOKEN` in the client's environment, or pass
`--bearer-token-env NAME` to read a different environment variable.
In Codex, add `env_vars = ["SPANIEL_BEARER_TOKEN"]` to the server table to
forward that variable to the bridge.

> The Settings page (⚙️ → **MCP**) shows the endpoint and has copy buttons for both the command and the `.mcp.json` above.

### Tools

Agent investigations can start with `get_service_summary(service)` for span
latency/errors, logs and metrics freshness, top operations/findings, dependencies,
and session-wide route coverage. Latency percentiles and error rate describe
service spans, not request throughput. Operation, finding, and route lists are bounded.

Use `list_attribute_keys` and `list_attribute_values` to discover observed keys
and values by session, service, signal (`spans`, `logs`, `metrics`), scope
(`attributes`, `resource`), and time window. Values include JSON types and
occurrence counts; pages return `has_more`. Logs currently store attributes only.

Pass `attributes` and `resource_attributes` maps to `list_traces`,
`list_slow_spans`, or `get_metric_series`; `query_logs` accepts `attributes`.
Filters use exact top-level keys (dots are literal), AND all pairs, compare scalar
values as text, and run before pagination. Empty strings differ from missing keys.
Trace filters match all pairs on any one span in the trace; service, status,
operation, and time filters still select its root span.

For example, discover `service.version` with scope `resource`, then call
`list_traces` with `resource_attributes: {"service.version": "abc123"}`.
New time-window inputs use decimal nanosecond strings to preserve precision.

MCP self-telemetry uses gotel's reusable [`mcptrace`](https://github.com/zfogg/gotel/tree/main/go/mcptrace)
middleware and includes `spaniel.mcp.tool/<name>` spans with method/tool attributes,
error status for protocol and tool failures, and `spaniel.mcp.requests` /
`spaniel.mcp.duration` metrics labeled by method, registered tool name, and result.
Enable self-monitoring to store these. Tool arguments and response bodies are
not added to telemetry.

Self-monitoring uses three services: `spaniel-web` for browser API requests,
`spaniel-api` for the HTTP API and background jobs, and `spaniel-mcp` for MCP
requests, their storage queries, and MCP metrics. Browser client spans propagate
W3C `traceparent` to the API, so a request appears as one trace beginning in
`spaniel-web` and continuing in `spaniel-api`. Browser exports use the UI origin's
standard `/v1/traces` endpoint, including through the Vite proxy; disabling
self-monitoring stops storage of browser exports. All three service identities
are recognized as self-telemetry to prevent recursive ingestion instrumentation.
The legacy default self-telemetry name `spaniel` maps to `spaniel-api`.


Tools are **read-only** by default. `--mcp-allow-writes` enables dedicated mutation tools; `--mcp-allow-writes-sql` independently enables writes and DDL through `query_sql`. Neither flag enables the other. Dashboard and alert SQL stays read-only.

`get_server_info` includes an absolute `openapi_url` using the MCP request's
host and port. Behind a reverse proxy, set `SPANIEL_PUBLIC_URL` to the public
base URL (for example `https://telemetry.example.com` or
`https://example.com/spaniel`) to override the advertised URL.

You can also set `--public-url` or `public_url` in `config.yaml`, or edit
**Settings → Network → Public URL**. The Settings page and empty trace homepage
show HTTP/protobuf and gRPC exporter examples using this URL's hostname (or
the browser hostname when unset), each receiver's live port, and receiver TLS.
MCP links pick up changes after restart.

| Tool | What it does |
|------|--------------|
| `get_server_info` | version + how much data is stored |
| `list_traces` / `get_trace` | recent traces; full waterfall + issues + correlated logs + lint for one trace |
| `get_span` / `list_slow_spans` | one span's detail; the slowest spans in a session |
| `list_issues` / `list_lint_warnings` | detected N+1/error-chain/etc.; semconv violations |
| `query_logs` / `search` | logs by trace/span/service/severity; full-text + `lint:` search |
| `get_service_map` / `list_services` / `get_stats` | dependency graph; services; counts |
| `get_metrics` / `get_metric_series` | metric catalog and time series |
| `list_sessions` / `diff_sessions` | sessions; before/after comparison |
| `format_sql` | format SQL without executing it; preserves comments, literals, and bind placeholders |
| `query_sql` | raw SQL over DuckDB (read-only unless `--mcp-allow-writes-sql`; external access disabled) |
| `list_dashboards` / `get_dashboard` / `run_dashboard_panel` / `validate_dashboard` | inspect, execute, and validate dashboard definitions |
| `export_dashboard_yaml` / `import_dashboard_yaml` / `apply_dashboard` / `delete_dashboard` | portable dashboard YAML and structured dashboard lifecycle; imports with an ID update that dashboard, while imports without an ID create a copy |
| `list_alerts` / `get_alert` / `list_alert_history` / `preview_alert` / `validate_alert` | alert definitions, state, history, query previews, and validation |
| `export_alert_yaml` / `import_alert_yaml` / `apply_alert` / alert operator actions | portable alert YAML, structured lifecycle, acknowledge/unacknowledge, and bounded silences |
| `get_coverage` / `list_coverage_specs` / `get_coverage_spec` / coverage-spec mutations | route coverage and managed OpenAPI specifications |
| `list_notifications` / notification actions | durable operator inbox, read state, and acknowledgement |
| `get_ingestion_health` | live ingest rates, source health, drops, storage pressure, and forwarding health |
| `create_session` / `activate_session` / `set_baseline` / `prune_data` | session lifecycle and retention |

Mutating tools are only registered with `--mcp-allow-writes`. Tool results use
[TOON 4.4](https://github.com/toon-format/spec/blob/v4.4.0/SPEC.md) text and
MCP structured content. YAML export tools return YAML.

`query_spans`, `query_traces`, `query_metrics`, and `query_logs` return
schema-known telemetry JSON fields as structured values. Uniform objects use
nested TOON table headers, and arrays or uneven fields can require list form.
Metric series points also return structured attributes and exemplars.
Labels such as `service.name` are literal keys. Integers outside JavaScript's
safe range, including Unix nanoseconds, are exact decimal strings.

To reconstruct a row's OpenTelemetry attributes, begin with the page's
optional `common_attributes` object. When the row has an `attributes_id`,
include `attribute_sets[attributes_id]`. Merge inline `attributes` on top.
If shared attributes apply and the row has no inline attributes, the shared
values are the entire object. A page can keep attributes inline when that uses
fewer bytes.

A page may include a `resources` object when reusing resource objects makes the
TOON text smaller. For any row with `resource_id`, restore its resource from
`resources[resource_id]`. IDs are local to the page. Without a reference, use
the row's inline `resource` field as returned, including null or absent values.
This applies to the structured content as well as the TOON text. For example,
an abbreviated span page can contain:

```toon
resources:
  r0:
    host.arch: amd64
    os.type: windows
    service.name: crosswinds-client
rows[3]{attributes{feedback.kind,outcome},duration_ns,resource_id,sampled}:
  sustained,interrupted,313972900,r0,true
  sustained,completed,2754561500,r0,true
  instant,completed,342344200,r0,true
```

On a three-span sample with a shared resource, TOON text dropped from 745
bytes and 197 tokens with escaped JSON to 449 bytes and 141 tokens with
nested tables, resource references, and shared attributes. Resource
references alone used 476 bytes and 143 tokens. A sample with mixed attributes used
790 bytes and 236 tokens in list form, up from 749 bytes and 198 tokens with
escaped JSON. Without resource references, the native list used 929 bytes and
260 tokens. Token counts use `o200k_base`.

It also exposes static resources (`spaniel://schema`, `spaniel://guide`) and
dynamic resources for dashboards, alerts, spans, traces, logs, and metric
series. Three user-selectable prompts guide complete workflows:
`investigate_incident`, `compare_session_to_baseline`, and
`draft_observability_pack`. Prompts are guidance, not authorization: the last
prompt only applies its validated draft when the user explicitly asks and MCP
writes are enabled.

Config: `mcp_enabled` (default `true`), `mcp_allow_writes` (default `false`), or the `--mcp-enabled` / `--mcp-allow-writes` flags. SQL writes can be configured with `mcp_allow_writes_sql` or `SPANIEL_MCP_ALLOW_WRITES_SQL` and require a restart. Other write access can also be toggled from `/settings`; Spaniel persists the choice and reconnects MCP clients with the updated tool permissions.

---

## CI integration

Run spaniel in GitHub Actions to catch regressions before they merge.

```yaml
- name: Start spaniel
  run: spaniel --no-browser &

- name: Run integration tests
  run: pytest tests/integration/   # send OTLP to http://localhost:4318

- name: Check for regressions
  run: spaniel ci check --baseline ./spaniel-baseline.json --threshold 20
```

Commit `spaniel-baseline.json` to your repo. `spaniel ci check` exits non-zero (failing the build) when p95 / root-duration regresses past `--threshold` percent, or when a fingerprint repeats more than `--n1-threshold` extra times — i.e. a new or worse N+1.

Generate the baseline once from a known-good run and commit it; regenerate it after intentional changes:

```bash
spaniel ci export --output ./spaniel-baseline.json
```

> **Tip:** `spaniel run -- <your test command>` does the boot-server + fresh-session dance in one step, which is often cleaner than backgrounding the server yourself.

---

## Configuration

```yaml
# ~/.spaniel/config.yaml
port: 8080
db_path: ~/.spaniel/spaniel.duckdb
dashboards_dir: ~/.spaniel/dashboards
alerts_dir: ~/.spaniel/alerts
retention_days: 7
max_sessions: 50
max_db_size_mb: 400
auto_prune: true      # physical DB file + WAL: start at 80%, reclaim to 70%; false = preserve data and stop ingest at cap
no_browser: false
mcp_enabled: true        # serve the MCP endpoint at /mcp
mcp_allow_writes: false  # let MCP clients mutate state (sessions, prune)
mcp_allow_writes_sql: false  # independently permit MCP query_sql writes; requires restart
forward:
  - http://tempo:4318
  - http://otelcollector:4318
```

Size-based autoprune evicts the oldest telemetry, notification inbox records,
alert history, and orphaned findings together. Saved dashboards, alert rules,
and current alert state are preserved. The 70% target is optional: a safe
reclamation stop below the hard cap does not itself reject ingestion; recovery
already paused at the cap can resume below 80% if the target is unreachable.

To version-control dashboards and alerts, point `dashboards_dir` and
`alerts_dir` at directories in your project. Spaniel reconciles those YAML
files at startup and whenever a YAML file is created, edited, renamed, or deleted: existing IDs update the same objects, IDs recreate them on a
fresh database, and removing a file removes its file-managed object.

Handwritten YAML may omit `id`. On its first load, Spaniel generates a UUID and
writes it into the file. The UI shows a warning badge and browser toast until
you save or commit that change and click **Acknowledge saved ID**. Spaniel does
not rewrite files that already contain an ID. File-managed definitions are
read-only in the UI; edit the YAML to apply changes live without restarting or
refreshing the browser. Native filesystem watches support Windows, macOS, and
Linux, including atomic editor saves and directory recreation. Invalid YAML
keeps the last valid definitions and shows an error toast; fixing the file
retries automatically.

The browser shows progress and completion toasts and a blue **Updated** badge
for unread file revisions. API responses and MCP tools expose `updated` too.
Listing definitions and background evaluation do not clear it. Visiting a
definition or calling `GET /api/dashboards/{id}`, `GET /api/alerts/{id}`,
`get_dashboard`, or `get_alert` returns the unread flag and records that exact
revision as seen. This state is shared across clients and persists through
restarts; the next file edit marks it unread again. The saved-ID warning above
has its own acknowledgement and is independent of this badge.

When running Linux containers with Windows host bind mounts, Docker Desktop may
not forward host writes as inotify events. Run the event-driven Windows relay
for those deployments (it uses `System.IO.FileSystemWatcher`, with no directory
polling):

```powershell
pwsh -File scripts/watch-docker-definitions.ps1 -DashboardsDir C:/project/dashboards -AlertsDir C:/project/alerts -BaseURL http://127.0.0.1:8080
```

The relay calls `POST /api/dashboards/reload` and `POST /api/alerts/reload`, which
validate definitions and broadcast the same live progress/results. If configured,
it reads the bearer token from `SPANIEL_BEARER_TOKEN`. Native installations and
Linux filesystems inside containers use Spaniel's built-in watches directly.

Settings resolve **highest priority first**:

1. **CLI flags** (`--port`, `--forward`, …)
2. **`SPANIEL_*` environment variables** (e.g. `SPANIEL_PORT`, `SPANIEL_DB_PATH`, `SPANIEL_BEARER_TOKEN`)
3. **Project `.spaniel.yaml`** in your repo root — commit per-project defaults
4. **Global `~/.spaniel/config.yaml`**
5. Built-in defaults

`spaniel config` prints the effective, fully-resolved config; `spaniel config path` shows which file is active; `spaniel config set <key> <value>` edits the global file.

---

## CLI reference

**Server**
```
spaniel                              start the server + UI (opens browser)
spaniel --no-browser                 ... without opening a browser (CI/servers)
spaniel --forward <url>              also forward OTLP upstream (repeatable)
spaniel --mcp-allow-writes           let MCP clients mutate state (off by default)
spaniel --mcp-allow-writes-sql       independently allow MCP SQL writes (off by default)
```

**Sessions**
```
spaniel session new [label]          create and activate a new session
spaniel session list                 interactive picker (activate / baseline / delete)
spaniel session activate <id|label>  switch the active session
spaniel session baseline [id|label]  toggle a session's diff-baseline flag
spaniel session delete <id|label>    delete a session
spaniel import <name> <file>         import OTLP/Jaeger JSON as a baseline session
                                     (use '-' to read from stdin)
```

**Diff & CI**
```
spaniel diff -b <a> -c <b>           diff two sessions (TUI, or --json for piping)
spaniel ci export -o <file>          export the active session as a baseline JSON
spaniel ci check -b <file>           compare active session vs baseline; exit 1 on regression
```

**Run instrumented commands**
```
spaniel run -- <cmd> [args...]       run a command wired to spaniel, print a trace summary
spaniel record -- <cmd> [args...]    same, but save as a baseline and open the diff view
```

**Terminal viewers**
```
spaniel tui                         live seven-tab dashboard; pipe span/issue lines
spaniel logs tail                    follow logs (--service / --trace / --severity filters)
spaniel trace <id|short-id>          shared live waterfall and span inspector
```

**Maintenance**
```
spaniel config [show|path|set]       show / locate / edit configuration
spaniel doctor                       diagnose ports, DB, config, embed, upstreams
spaniel prune                        apply the retention policy now
spaniel compact                      reclaim deleted rows and rebuild affected indexes
spaniel reset --yes                  wipe all data and start fresh
```

Run `spaniel <command> --help` for the full flag list on any command.

---

## Docker Compose

Drop spaniel into your existing `docker-compose.yml`:

```yaml
services:
  spaniel:
    image: ghcr.io/zfogg/spaniel:latest
    ports:
      - "8080:8080"
      - "4317:4317"
      - "4318:4318"
    volumes:
      - spaniel-data:/data
    environment:
      - SPANIEL_DB_PATH=/data/spaniel.duckdb

  your-api:
    # ... your existing service ...
    environment:
      - OTEL_EXPORTER_OTLP_ENDPOINT=http://spaniel:4318
      - OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
      - OTEL_SERVICE_NAME=your-api

volumes:
  spaniel-data:
```

One engineer adds this. The whole team gets local observability. No individual setup required.

---

## Roadmap

- [x] OTLP receiver (gRPC + HTTP) — traces, logs, **and metrics**
- [x] DuckDB storage with automatic retention
- [x] Trace waterfall + flame graph
- [x] N+1 query detection
- [x] Semantic convention linter
- [x] Session diff
- [x] Service map
- [x] Log correlation
- [x] Metrics with trace exemplars
- [x] OTLP proxy mode
- [x] Baseline import from OTLP / Jaeger JSON (`spaniel import`)
- [x] Instrumentation coverage (`--routes-file`)
- [x] CI regression detection (`spaniel ci`)
- [x] Terminal UI (`spaniel tui` / `trace` / `logs tail`)
- [ ] Live import from a running Tempo / Jaeger backend
- [ ] More detectors (connection-pool exhaustion, retry storms)
- [ ] Cloud baseline sync (team feature)

---

## Contributing

```bash
git clone https://github.com/zfogg/spaniel
cd spaniel
make setup    # point git at the repo's pre-commit hooks (one-time)
make dev      # Go backend + Vite dev server with hot reload
make build    # production binary with the frontend embedded via go:embed
make test     # Go test suite
make test-mcp-e2e # MCP protocol integration via the reference Inspector CLI
```

The Inspector integration requires Node.js 22.19.0 or newer. It starts a
loopback-only Spaniel MCP server and uses the pinned Inspector CLI to verify
initialization, strict tool schemas, TOON tool output, prompts, and resources.

Frontend tests live in `frontend/`:

```bash
cd frontend
pnpm test     # vitest unit tests
pnpm e2e      # Playwright end-to-end tests
```

Issues and PRs welcome.

---

## License

MIT © [Zachary Fogg](https://github.com/zfogg)

SQL shown in dashboards, alerts, telemetry query attributes, API responses, MCP results, and exported YAML uses the shared gotel C formatter. Dashboard and alert SQL editors offer a **Format SQL** button; typing never triggers formatting. The generated HTTP client exposes `POST /api/sql/format` with `sql` and optional `dialect` (DuckDB by default). Formatting changes whitespace only and leaves stored and executed SQL unchanged. Malformed or unsupported display input remains visible as originally supplied.
### Settings policies

`/settings` groups controls into General, Network, Ingestion, Security,
Notifications, Storage, and About. Changes are saved to `~/.spaniel/config.yaml`
(`/data/.spaniel/config.yaml` in the standard Docker image).

- **General:** default log/metric time range and polling interval. Manual range
  selections win; zero refresh pauses polling while WebSocket updates continue.
- **Network:** `otlp_http_url` and `otlp_grpc_url` override the advertised exporter
  URLs independently, including external ports or proxy paths. Blank values use
  the public/browser hostname, receiver TLS, and live ports.
- **Ingestion:** exact excluded service names apply across signals; exact excluded
  `http.route` values remove spans. Filters apply before storage and HTTP
  forwarding. Queue limits include executing exports; bytes measure serialized
  payloads, not total heap use. The status shows queue usage, filtered records,
  and rejected requests. HTTP/decoded size limits apply live; the gRPC wire limit
  takes effect after restart.
- **Per-signal retention:** independently enable expiry for traces, logs, and
  metrics. It runs every minute, removes complete old traces and trace metadata,
  and preserves baseline sessions. Session age/count and disk caps remain upper
  bounds; disabling signal expiry does not disable those policies.
- **Security:** the upstream bearer token and optional CA/client certificate/key
  PEM apply to all HTTP forwarding destinations. Certificate and key must be
  saved together. Secrets are never included in Settings responses or the query
  cache; the API reports configured flags. Forwarding endpoint-list changes and
  inbound bearer-token changes still require restart.
- **Notifications:** enable browser alerts, grant this browser permission, set
  quiet hours and their timezone, and choose a minimum cooldown per instance and
  channel. Per-rule cooldowns also apply. Quiet hours suppress delivery while
  alert evaluation and state persistence continue; suppressed alerts are not
  queued for later delivery. Equal start/end times silence the full day.
