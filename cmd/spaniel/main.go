package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/zfogg/spaniel/frontend"
	"github.com/zfogg/spaniel/internal/api"
	"github.com/zfogg/spaniel/internal/coverage"
	"github.com/zfogg/spaniel/internal/forwarder"
	"github.com/zfogg/spaniel/internal/goroutine"
	"github.com/zfogg/spaniel/internal/ingestion"
	"github.com/zfogg/spaniel/internal/live"
	"github.com/zfogg/spaniel/internal/liveevent"
	"github.com/zfogg/spaniel/internal/mcp"
	"github.com/zfogg/spaniel/internal/receiver"
	"github.com/zfogg/spaniel/internal/security"
	"github.com/zfogg/spaniel/internal/storage"
	"github.com/zfogg/spaniel/internal/telemetry"
	"github.com/zfogg/spaniel/internal/ws"
	"go.opentelemetry.io/otel/codes"
)

// Build metadata is supplied by the build system.
var version = "unknown"
var gitSHA = "unknown"

// spaHandler serves a React SPA with client-side routing.
// Falls back to index.html for any request that doesn't match a static asset.
type spaHandler struct {
	distFS fs.FS
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")

	// If root, serve index.html
	if path == "" {
		path = "index.html"
	}

	// For assets with extensions (js, css, svg, png, jpg, woff, etc.), check if they exist
	if strings.Contains(path, ".") {
		if _, err := fs.Stat(h.distFS, path); err == nil {
			// File exists, serve it with FileServer
			fileServer := http.FileServer(http.FS(h.distFS))
			fileServer.ServeHTTP(w, r)
			return
		}
		// Asset not found, still fall back to index.html for SPA
	}

	// For routes (no extension) or missing assets, serve index.html for SPA routing
	indexFile, err := h.distFS.Open("index.html")
	if err != nil {
		http.Error(w, "index.html not found", http.StatusNotFound)
		return
	}
	defer indexFile.Close()

	// Read and serve index.html
	indexData, err := io.ReadAll(indexFile)
	if err != nil {
		http.Error(w, "error reading index.html", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(indexData)
}

func main() {
	v := viper.New()

	var (
		// flag variables — overrides over config file values when explicitly set
		port              int
		dev               bool
		dbPath            string
		dashboardsDir     string
		alertsDir         string
		noBrowser         bool
		apiBase           string
		retentionDays     int
		maxSessions       int
		maxDBSizeMB       int
		forwardURLs       []string
		routesFile        string
		tlsCert           string
		tlsKey            string
		bearerToken       string
		sampleRate        int
		sampleAlwaysKeep  string
		sourceRPS         float64
		sourceBurst       int
		forwardSpoolDir   string
		forwardMaxSpoolMB int
		forwardRetryMax   time.Duration
		debugMode         bool
		mcpEnabled        bool
		mcpAllowWrites    bool
		mcpAllowWritesSQL bool
	)

	var cliTel *cliTelemetryState
	root := &cobra.Command{
		Use:          "spaniel",
		Args:         cobra.NoArgs,
		Version:      version,
		Short:        "Local OpenTelemetry collector and viewer",
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			initViper(v)
			bindRootFlags(v, cmd)
			cliTel = startCLITelemetry(cmd, v)
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := resolveConfig(v, cmd, port, dev, dbPath, noBrowser, retentionDays, maxSessions, maxDBSizeMB, forwardURLs, tlsCert, tlsKey, bearerToken)
			if f := cmd.Flags().Lookup("dashboards-dir"); f != nil && f.Changed {
				cfg.DashboardsDir = expandHome(dashboardsDir)
			}
			if f := cmd.Flags().Lookup("alerts-dir"); f != nil && f.Changed {
				cfg.AlertsDir = expandHome(alertsDir)
			}
			cfg.RoutesFile = routesFile
			if f := cmd.Flags().Lookup("sample-rate"); f != nil && f.Changed {
				cfg.SampleRate = sampleRate
			}
			if f := cmd.Flags().Lookup("sample-always-keep"); f != nil && f.Changed {
				cfg.SampleAlwaysKeep = sampleAlwaysKeep
			}
			if f := cmd.Flags().Lookup("source-rps"); f != nil && f.Changed {
				cfg.SourceRPS = sourceRPS
			}
			if f := cmd.Flags().Lookup("source-burst"); f != nil && f.Changed {
				cfg.SourceBurst = sourceBurst
			}
			if f := cmd.Flags().Lookup("debug"); f != nil && f.Changed {
				cfg.Debug = debugMode
			}
			if f := cmd.Flags().Lookup("mcp-enabled"); f != nil && f.Changed {
				cfg.MCPEnabled = mcpEnabled
			}
			if f := cmd.Flags().Lookup("mcp-allow-writes-sql"); f != nil && f.Changed {
				cfg.MCPAllowWritesSQL = mcpAllowWritesSQL
			}
			if f := cmd.Flags().Lookup("mcp-allow-writes"); f != nil && f.Changed {
				cfg.MCPAllowWrites = mcpAllowWrites
			}
			return run(cfg)
		},
	}

	root.AddCommand(&cobra.Command{Use: "version", Short: "Print build version", Run: func(cmd *cobra.Command, _ []string) {
		fmt.Fprintf(cmd.OutOrStdout(), "version: %s\ngit_sha: %s\n", version, gitSHA)
	}})

	root.PersistentFlags().StringVar(&dbPath, "db-path", "", "Path to DuckDB file")
	root.Flags().StringVar(&dashboardsDir, "dashboards-dir", "", "Directory of dashboard YAML files (default ~/.spaniel/dashboards)")
	root.Flags().StringVar(&alertsDir, "alerts-dir", "", "Directory of alert YAML files (default ~/.spaniel/alerts)")
	root.PersistentFlags().IntVar(&retentionDays, "retention", 0, "Delete sessions older than N days (0 = use config)")
	root.PersistentFlags().IntVar(&maxSessions, "max-sessions", 0, "Keep at most N sessions (0 = use config)")
	root.PersistentFlags().IntVar(&maxDBSizeMB, "max-db-size", 0, "Shrink DB to at most N MB (0 = use config)")
	root.Flags().IntVar(&port, "port", 0, "HTTP server port (default 8080)")
	root.Flags().BoolVar(&dev, "dev", false, "Proxy UI to Vite dev server on :5173")
	root.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not open browser on startup")
	root.Flags().StringArrayVar(&forwardURLs, "forward", nil, "Forward OTLP to this URL (repeatable, e.g. http://tempo:4318)")
	root.Flags().StringVar(&forwardSpoolDir, "forward-spool-dir", "", "Spool directory for forwarding retry buffer (default ~/.spaniel/forward)")
	root.Flags().IntVar(&forwardMaxSpoolMB, "forward-max-spool-mb", 0, "Max spool size per upstream in MB, 0 = 100 MB default")
	root.Flags().DurationVar(&forwardRetryMax, "forward-retry-max", 0, "Max retry backoff for forwarding, 0 = 30s default")
	root.Flags().StringVar(&routesFile, "routes-file", "", "OpenAPI 3 JSON or YAML file used as the coverage denominator")
	root.Flags().StringVar(&tlsCert, "tls-cert", "", "TLS certificate file (PEM)")
	root.Flags().StringVar(&tlsKey, "tls-key", "", "TLS key file (PEM)")
	root.Flags().String("public-url", "", "Public UI URL; its hostname is advertised for OTLP (env: SPANIEL_PUBLIC_URL)")
	bindSecurityFlags(root, v)
	root.Flags().StringVar(&bearerToken, "bearer-token", "", "Require this bearer token on all requests (env: SPANIEL_BEARER_TOKEN)")
	root.Flags().IntVar(&sampleRate, "sample-rate", 0, "Max uninteresting spans/sec to store (0 = unlimited)")
	root.Flags().StringVar(&sampleAlwaysKeep, "sample-always-keep", "error,n_plus_one,slow", "Signals that bypass the rate limit: error,n_plus_one,slow,none")
	root.Flags().Float64Var(&sourceRPS, "source-rps", 0, "Max spans/sec per service.name source (0 = unlimited)")
	root.Flags().IntVar(&sourceBurst, "source-burst", 0, "Per-source burst capacity (0 = source-rps * 5)")
	root.Flags().BoolVar(&debugMode, "debug", false, "Mount /debug/pprof profiling endpoints")
	root.Flags().BoolVar(&mcpEnabled, "mcp-enabled", true, "Serve the MCP endpoint at /mcp for Claude Code/Desktop")
	root.Flags().BoolVar(&mcpAllowWritesSQL, "mcp-allow-writes-sql", false, "Allow MCP query_sql writes independently of other MCP write tools")
	root.Flags().BoolVar(&mcpAllowWrites, "mcp-allow-writes", false, "Allow MCP clients to mutate state (create/activate sessions, set baseline, prune)")

	// session subcommand
	sessionCmd := &cobra.Command{
		Use:   "session",
		Short: "Manage spaniel sessions",
		// CLI session ops don't benefit from usage dumps on every server-side
		// refusal (e.g. "cannot delete the active session" 400). The error
		// itself is the human-facing signal.
		SilenceUsage: true,
	}
	sessionCmd.PersistentFlags().StringVar(&apiBase, "api", "http://localhost:8080", "Spaniel API base URL")

	sessionNewCmd := &cobra.Command{
		Use:   "new [label]",
		Short: "Create a new session and activate it",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := time.Now().Format("session_2006-01-02_15:04")
			if len(args) > 0 && args[0] != "" {
				label = args[0]
			}
			return sessionNew(apiBase, label)
		},
	}
	sessionCmd.AddCommand(sessionNewCmd)

	sessionListCmd := &cobra.Command{
		Use:   "list",
		Short: "List all sessions in an interactive picker (Enter activates, b baselines, d deletes)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isTerminal(os.Stdout) {
				return fmt.Errorf("spaniel session list requires a terminal — run it interactively")
			}
			return sessionListTUI(apiBase)
		},
	}
	sessionCmd.AddCommand(sessionListCmd)

	sessionActivateCmd := &cobra.Command{
		Use:   "activate <id|label>",
		Short: "Activate a session by id or label",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return sessionActivate(apiBase, args[0], cmd.OutOrStdout())
		},
	}
	sessionCmd.AddCommand(sessionActivateCmd)

	sessionBaselineCmd := &cobra.Command{
		Use:   "baseline [id|label]",
		Short: "Toggle the is_baseline flag on a session (defaults to active)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := ""
			if len(args) > 0 {
				ref = args[0]
			}
			return sessionBaseline(apiBase, ref, cmd.OutOrStdout())
		},
	}
	sessionCmd.AddCommand(sessionBaselineCmd)

	sessionDeleteCmd := &cobra.Command{
		Use:   "delete <id|label>",
		Short: "Delete a session (cannot delete the active session)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return sessionDelete(apiBase, args[0], cmd.OutOrStdout())
		},
	}
	sessionCmd.AddCommand(sessionDeleteCmd)

	// cobra's SilenceUsage on the parent doesn't cascade to subcommand RunE
	// errors, so flip it on each leaf explicitly. Server-side refusals are
	// self-explanatory; we don't need a usage dump every time.
	for _, c := range []*cobra.Command{
		sessionListCmd, sessionActivateCmd, sessionBaselineCmd, sessionDeleteCmd, sessionNewCmd,
	} {
		c.SilenceUsage = true
	}

	root.AddCommand(sessionCmd)

	// import subcommand
	var importFormat string
	importCmd := &cobra.Command{
		Use:   "import <session_name> <file>",
		Short: "Import a trace file as a baseline session",
		Long: `Import a trace from an OTLP JSON or Jaeger JSON export file.
Use '-' as the file argument to read from stdin.

Examples:
  spaniel import prod-baseline trace.json
  spaniel import prod-baseline - < trace.json
  spaniel import prod-baseline trace.json --format jaeger`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return sessionImport(apiBase, args[0], args[1], importFormat)
		},
	}
	importCmd.Flags().StringVar(&importFormat, "format", "auto", "Trace format: auto, otlp, jaeger")
	importCmd.Flags().StringVar(&apiBase, "api", "http://localhost:8080", "Spaniel API base URL")
	root.AddCommand(importCmd)

	// prune subcommand
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Apply the retention policy now and exit",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := resolveConfig(v, cmd, port, dev, dbPath, noBrowser, retentionDays, maxSessions, maxDBSizeMB, forwardURLs, "", "", "")
			return prune(cfg.DBPath, retentionConfig(cfg.RetentionDays, cfg.MaxSessions, cfg.MaxDBSizeMB))
		},
	}
	root.AddCommand(pruneCmd)

	// reset subcommand
	var resetYes bool
	resetCmd := &cobra.Command{
		Use:   "reset",
		Short: "Wipe all spaniel data and start fresh",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !resetYes {
				return fmt.Errorf("refusing to wipe data without --yes")
			}
			cfg := resolveConfig(v, cmd, port, dev, dbPath, noBrowser, retentionDays, maxSessions, maxDBSizeMB, forwardURLs, "", "", "")
			return reset(cfg.DBPath)
		},
	}
	resetCmd.Flags().BoolVar(&resetYes, "yes", false, "Confirm: yes, delete everything")
	root.AddCommand(resetCmd)

	// config subcommand
	root.AddCommand(configSubcommand(v))
	root.AddCommand(ciSubcommand())
	root.AddCommand(diffSubcommand())
	root.AddCommand(doctorSubcommand(v))
	root.AddCommand(traceSubcommand())
	root.AddCommand(logsSubcommand())
	registerTUICommand(root)
	root.AddCommand(compactSubcommand())
	root.AddCommand(seedSubcommand(v))
	root.AddCommand(runSubcommand())
	root.AddCommand(recordSubcommand())
	root.AddCommand(mcpSubcommand())
	root.AddCommand(tokenSubcommand())

	_, err := root.ExecuteC()
	cliTel.finish(err)
	if err != nil {
		os.Exit(1)
	}
}

// runConfig holds all resolved runtime parameters.
type runConfig struct {
	ConfigPath            string
	Port                  int
	Dev                   bool
	DBPath                string
	DashboardsDir         string
	AlertsDir             string
	NoBrowser             bool
	RetentionDays         int
	MaxSessions           int
	MaxDBSizeMB           int
	AutoPrune             bool
	AdvanceSessionOnStart bool
	ActiveSessionID       string
	ForwardURLs           []string
	ForwardSample         float64
	RoutesFile            string
	OTLPGRPCPort          int
	OTLPHTTPPort          int
	BindAddressV4         string
	BindAddressV6         string
	TLSCert               string
	TLSKey                string
	BearerToken           string
	SampleRate            int     // 0 = unlimited
	SampleAlwaysKeep      string  // comma list: error,n_plus_one,slow
	SourceRPS             float64 // per-source rate limit; 0 = unlimited
	SourceBurst           int     // per-source burst; 0 = RPS*5
	ForwardSpoolDir       string
	ForwardMaxSpoolMB     int
	ForwardRetryMax       time.Duration
	SelfTelemetryEndpoint string
	SelfTelemetryService  string
	SelfTelemetryInsecure bool
	SelfMonitor           bool
	Debug                 bool
	MCPEnabled            bool
	MCPAllowWrites        bool
	MCPAllowWritesSQL     bool
	PublicURL             string
	AlertsBrowserEnabled  bool
	AlertsPushoverEnabled bool
	Viper                 *viper.Viper
}

// resolveConfig merges viper config with any explicitly-set CLI flags.
// CLI flags win if they were actually changed from their zero-value sentinel.
func resolveConfig(v *viper.Viper, cmd *cobra.Command, port int, dev bool, dbPath string, noBrowser bool, retentionDays, maxSessions, maxDBSizeMB int, forwardURLs []string, tlsCert, tlsKey, bearerToken string) runConfig {
	for _, key := range []string{"api_token_security", "encryption_password"} {
		source := "config"
		if value, ok := os.LookupEnv("SPANIEL_" + strings.ToUpper(key)); ok && value != "" {
			source = "environment"
		}
		if f := cmd.Flags().Lookup(strings.ReplaceAll(key, "_", "-")); f != nil && f.Changed {
			source = "flag"
		}
		v.Set(key+"_source", source)
	}

	cfg := runConfig{
		ConfigPath:            globalConfigPath(),
		Port:                  v.GetInt("port"),
		Dev:                   dev,
		DBPath:                expandHome(v.GetString("db_path")),
		DashboardsDir:         expandHome(v.GetString("dashboards_dir")),
		AlertsDir:             expandHome(v.GetString("alerts_dir")),
		NoBrowser:             v.GetBool("no_browser"),
		RetentionDays:         v.GetInt("retention_days"),
		MaxSessions:           v.GetInt("max_sessions"),
		MaxDBSizeMB:           v.GetInt("max_db_size_mb"),
		AutoPrune:             v.GetBool("auto_prune"),
		AdvanceSessionOnStart: v.GetBool("advance_session_on_start"),
		ActiveSessionID:       v.GetString("active_session_id"),
		ForwardURLs:           v.GetStringSlice("forward"),
		ForwardSample:         v.GetFloat64("forward_sample"),
		ForwardSpoolDir:       v.GetString("forward_spool_dir"),
		ForwardMaxSpoolMB:     v.GetInt("forward_max_spool_mb"),
		ForwardRetryMax:       v.GetDuration("forward_retry_max"),
		OTLPGRPCPort:          v.GetInt("otlp_grpc_port"),
		OTLPHTTPPort:          v.GetInt("otlp_http_port"),
		BindAddressV4:         v.GetString("bind_address_v4"),
		BindAddressV6:         v.GetString("bind_address_v6"),
		TLSCert:               v.GetString("tls_cert"),
		TLSKey:                v.GetString("tls_key"),
		BearerToken:           v.GetString("bearer_token"),
		SampleRate:            v.GetInt("sample_rate"),
		SampleAlwaysKeep:      v.GetString("sample_always_keep"),
		SourceRPS:             v.GetFloat64("source_rps"),
		SourceBurst:           v.GetInt("source_burst"),
		SelfTelemetryEndpoint: v.GetString("self_telemetry_endpoint"),
		SelfTelemetryService:  v.GetString("self_telemetry_service"),
		SelfTelemetryInsecure: v.GetBool("self_telemetry_insecure"),
		SelfMonitor:           v.GetBool("self_monitor"),
		MCPEnabled:            v.GetBool("mcp_enabled"),
		MCPAllowWrites:        v.GetBool("mcp_allow_writes"),
		MCPAllowWritesSQL:     v.GetBool("mcp_allow_writes_sql"),
		PublicURL:             v.GetString("public_url"),
		AlertsBrowserEnabled:  v.GetBool("alerts.browser_enabled"),
		AlertsPushoverEnabled: v.GetBool("alerts.pushover_enabled"),
	}
	// CLI flags override if explicitly set (non-zero sentinel)
	if f := cmd.Flags().Lookup("port"); f != nil && f.Changed {
		cfg.Port = port
	}
	if f := cmd.Flags().Lookup("no-browser"); f != nil && f.Changed {
		cfg.NoBrowser = noBrowser
	}
	if f := cmd.PersistentFlags().Lookup("db-path"); f != nil && f.Changed {
		cfg.DBPath = expandHome(dbPath)
	}
	if f := cmd.PersistentFlags().Lookup("retention"); f != nil && f.Changed {
		cfg.RetentionDays = retentionDays
	}
	if f := cmd.PersistentFlags().Lookup("max-sessions"); f != nil && f.Changed {
		cfg.MaxSessions = maxSessions
	}
	if f := cmd.PersistentFlags().Lookup("max-db-size"); f != nil && f.Changed {
		cfg.MaxDBSizeMB = maxDBSizeMB
	}
	if f := cmd.Flags().Lookup("forward"); f != nil && f.Changed {
		cfg.ForwardURLs = forwardURLs
	}
	if f := cmd.Flags().Lookup("forward-spool-dir"); f != nil && f.Changed {
		cfg.ForwardSpoolDir = f.Value.String()
	}
	if f := cmd.Flags().Lookup("forward-max-spool-mb"); f != nil && f.Changed {
		if n, err := strconv.Atoi(f.Value.String()); err == nil {
			cfg.ForwardMaxSpoolMB = n
		}
	}
	if f := cmd.Flags().Lookup("forward-retry-max"); f != nil && f.Changed {
		if d, err := time.ParseDuration(f.Value.String()); err == nil {
			cfg.ForwardRetryMax = d
		}
	}
	if f := cmd.Flags().Lookup("tls-cert"); f != nil && f.Changed {
		cfg.TLSCert = tlsCert
	}
	if f := cmd.Flags().Lookup("tls-key"); f != nil && f.Changed {
		cfg.TLSKey = tlsKey
	}
	if f := cmd.Flags().Lookup("bearer-token"); f != nil && f.Changed {
		cfg.BearerToken = bearerToken
	}
	if cfg.Port == 0 {
		cfg.Port = 8080
	}
	if cfg.DBPath == "" {
		cfg.DBPath = defaultDBPath()
	}
	// OTLP ports: 0 means "disabled" (not "use default"). The viper defaults
	// (4317/4318) already supply the on-by-default behavior, so an explicit 0 in
	// config/env/flags genuinely turns a receiver off.
	if cfg.BindAddressV4 == "" && cfg.BindAddressV6 == "" {
		cfg.BindAddressV4 = "127.0.0.1"
		cfg.BindAddressV6 = "::1"
	}
	if cfg.ForwardSample <= 0 || cfg.ForwardSample > 1 {
		cfg.ForwardSample = 1.0
	}
	// self_monitor auto-wires self-telemetry to Spaniel's own OTLP gRPC port.
	// An explicit self_telemetry_endpoint takes precedence.
	if cfg.SelfMonitor && cfg.SelfTelemetryEndpoint == "" && cfg.OTLPGRPCPort > 0 {
		cfg.SelfTelemetryEndpoint = fmt.Sprintf("localhost:%d", cfg.OTLPGRPCPort)
	}
	cfg.Viper = v
	return cfg
}

func expandHome(p string) string {
	if len(p) >= 2 && p[:2] == "~/" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}

// activateStartupSession selects the session used for a newly-started server.
// When session advancement is disabled, a valid persisted active session is
// resumed; otherwise a fresh session is created. The boolean reports whether
// a new session was created so its ID can be persisted for the next restart.
func activateStartupSession(store *storage.DB, advance bool, activeSessionID string) (*storage.Session, bool, error) {
	if !advance && activeSessionID != "" {
		sess, err := store.GetSession(activeSessionID)
		if err != nil {
			return nil, false, fmt.Errorf("load active session: %w", err)
		}
		if sess != nil {
			store.SetActiveSession(sess.ID, sess.Label)
			return sess, false, nil
		}
	}

	sess, err := store.CreateSession(time.Now().Format("session_2006-01-02_15:04"), false)
	if err != nil {
		return nil, false, fmt.Errorf("create session: %w", err)
	}
	store.SetActiveSession(sess.ID, sess.Label)
	return sess, true, nil
}

// receiverConfigError reports why telemetry could never be ingested with the
// given OTLP receiver ports (both disabled), or nil if at least one is enabled.
// A live OTLP receiver is the only ingest path, so run() refuses to start
// without one rather than masquerade as a viewer that can never receive data.
func receiverConfigError(grpcPort, httpPort int) error {
	if grpcPort == 0 && httpPort == 0 {
		return fmt.Errorf("no OTLP receiver enabled (otlp_grpc_port and otlp_http_port are both 0) — spaniel needs at least one live ingest path; enable one in %s or via SPANIEL_OTLP_GRPC_PORT / SPANIEL_OTLP_HTTP_PORT", globalConfigPath())
	}
	return nil
}

var notifyShutdown = signal.NotifyContext

func run(cfg runConfig) (runErr error) {
	// Fail fast before any side effects (DB open, goroutines) if there's no way
	// to ingest telemetry.
	if err := receiverConfigError(cfg.OTLPGRPCPort, cfg.OTLPHTTPPort); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	securitySvc, err := openSecurity(cfg)
	if err != nil {
		return fmt.Errorf("security setup: %w", err)
	}
	defer securitySvc.Close()
	selfToken := security.RandomSecret()
	securitySvc.SetInternalToken(selfToken)
	// otelState holds the currently-active OTel shutdown function under a mutex
	// so it can be hot-swapped when self_monitor is toggled at runtime.
	var otelMu sync.Mutex
	var otelActive func(context.Context) error
	// Keep the process logger Spaniel started with. Self-monitoring replaces it
	// with the OTel bridge so its slog records are ingested too; disabling the
	// setting must restore the original handler rather than keep exporting logs.
	baseSlog := slog.Default()

	setupOTel := func(endpoint string) error {
		if endpoint == "" {
			slog.SetDefault(baseSlog)
		}
		sd, err := telemetry.Setup(context.Background(), telemetry.Config{
			Endpoint:    endpoint,
			ServiceName: cfg.SelfTelemetryService,
			Version:     version,
			DBPath:      cfg.DBPath,
			Insecure:    cfg.SelfTelemetryInsecure,
			BearerToken: selfToken,
		})
		if err != nil {
			return err
		}
		otelMu.Lock()
		if otelActive != nil {
			_ = otelActive(context.Background())
		}
		otelActive = sd
		otelMu.Unlock()
		if endpoint != "" {
			slog.Info("self-monitoring enabled", "otel.endpoint", endpoint)
		}
		return nil
	}
	// Initialize with empty endpoint; will set up real telemetry after OTLP receivers are running
	if err := setupOTel(""); err != nil {
		return fmt.Errorf("self-telemetry setup: %w", err)
	}
	shutdownOTel := func() error {
		otelMu.Lock()
		fn := otelActive
		otelActive = nil
		otelMu.Unlock()
		// Flush self telemetry while ingestion and storage are still available.
		// Exporting to a closed batch coordinator returns UNAVAILABLE, which
		// otherwise makes the final metrics export retry throughout shutdown.
		slog.SetDefault(baseSlog)
		if fn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := fn(ctx); err != nil {
				return fmt.Errorf("flush self telemetry: %w", err)
			}
		}
		return nil
	}
	defer func() { runErr = errors.Join(runErr, shutdownOTel()) }()

	startCtx, startSpan := telemetry.Tracer("startup").Start(context.Background(), "startup")

	store, err := storage.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, store.Close()) }()
	if err := loadDashboardDefinitions(store, cfg.DashboardsDir); err != nil {
		return err
	}
	if err := loadAlertDefinitions(store, cfg.AlertsDir); err != nil {
		return err
	}
	_ = store.SetSpanielVersion(version)

	sess, createdSession, err := activateStartupSession(store, cfg.AdvanceSessionOnStart, cfg.ActiveSessionID)
	if err != nil {
		return err
	}

	hub := ws.NewHub()
	store.SetChangeNotifier(func(resources []string, reason string) {
		rs := make([]liveevent.Resource, len(resources))
		for i, r := range resources {
			rs[i] = liveevent.Resource(r)
		}
		hub.Broadcast(liveevent.NewResourcesChangedEvent(rs, reason, ""))
	})

	storagePolicy := newStorageGuardPolicy(int64(cfg.MaxDBSizeMB)*1024*1024, cfg.AutoPrune)
	telemetry.Catalog().SetStorageDBSizeLimit(int64(cfg.MaxDBSizeMB) * 1024 * 1024)
	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	var backgroundWorkers sync.WaitGroup
	var stopBackgroundOnce sync.Once
	stopBackground := func() {
		stopBackgroundOnce.Do(func() {
			cancelBackground()
			backgroundWorkers.Wait()
		})
	}
	defer stopBackground()

	// Panic-safe: a bare `go` here means a single panic silently kills
	// auto-pruning for the rest of the process lifetime and the disk fills up.
	backgroundWorkers.Add(1)
	goroutine.Go(func() {
		defer backgroundWorkers.Done()
		runRetention(backgroundCtx, store, retentionConfig(cfg.RetentionDays, cfg.MaxSessions, 0), storagePolicy)
	}, "subsystem", "retention")

	// Enforce the size cap between retention passes. Auto-prune mode deletes old
	// sessions proactively; preserve mode pauses ingestion at the hard cap.
	backgroundWorkers.Add(1)
	goroutine.Go(func() {
		defer backgroundWorkers.Done()
		runStorageGuard(backgroundCtx, store, storagePolicy)
	}, "subsystem", "storage-guard")

	sampler := ingestion.NewSampler(cfg.SampleRate, ingestion.ParseAlwaysKeep(cfg.SampleAlwaysKeep))
	limiter := ingestion.NewSourceLimiter(cfg.SourceRPS, cfg.SourceBurst)
	pipeline := ingestion.NewPipelineFull(store, hub, sampler, limiter)
	pipeline.SetSelfTelemetryToken(selfToken)
	defer func() {
		stopBackground()
		runErr = errors.Join(runErr, shutdownOTel())
		runErr = errors.Join(runErr, pipeline.Close(context.Background()))
	}() // self-export and accepted work drain before storage closes
	pipeline.SetLiveNotifier(live.NewPublisher(store, hub, pipeline, pipeline.DropCounters()).Notify)
	// Store Spaniel's own self-telemetry quietly (no instrumentation/lint/
	// detectors) so self-monitoring doesn't feed back on itself.
	pipeline.SetSelfService(cfg.SelfTelemetryService)

	// Seed drop counters from last run.
	if dSpans, dLogs, dMetrics, err := store.LoadDropCounters(); err == nil {
		pipeline.DropCounters().Seed(dSpans, dLogs, dMetrics)
	}
	// Persist drop counters every 30 s.
	backgroundWorkers.Add(1)
	goroutine.Go(func() {
		defer backgroundWorkers.Done()
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-backgroundCtx.Done():
				return
			case <-t.C:
				dc := pipeline.DropCounters()
				ctx, span := telemetry.Tracer("maintenance").Start(backgroundCtx, "maintenance.persist_drop_counters")
				if err := store.WithContext(ctx).SaveDropCounters(dc.DroppedSpansTotal(), dc.DroppedLogsTotal(), dc.DroppedMetricPointsTotal()); err != nil {
					span.RecordError(err)
					span.SetStatus(codes.Error, "persist drop counters")
				}
				span.End()
			}
		}
	}, "subsystem", "drop-counters")

	var fwd *forwarder.Forwarder
	if len(cfg.ForwardURLs) > 0 {
		sc := forwarder.SpoolConfig{
			Dir:      cfg.ForwardSpoolDir,
			MaxBytes: int64(cfg.ForwardMaxSpoolMB) << 20,
			RetryMax: cfg.ForwardRetryMax,
		}
		fwd = forwarder.NewWithSpool(cfg.ForwardURLs, cfg.ForwardSample, sc)
		defer fwd.Close()
	}

	// A half-configured TLS pair is almost always a mistake that would
	// silently leave the server plaintext — refuse to start instead.
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		set, missing := "--tls-cert", "--tls-key"
		if cfg.TLSKey != "" {
			set, missing = "--tls-key", "--tls-cert"
		}
		return fmt.Errorf("TLS misconfigured: %s is set but %s is missing — both are required to enable TLS", set, missing)
	}
	// Load TLS if both cert and key are configured.
	var tlsCfg *tls.Config
	if cfg.TLSCert != "" && cfg.TLSKey != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("load TLS cert/key: %w", err)
		}
		tlsCfg = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}

	hosts := bindHosts(cfg)

	// Build gRPC server options (TLS and/or bearer auth).
	var grpcOpts []grpc.ServerOption
	maxRequest := cfg.Viper.GetInt("ingestion_max_request_mb")
	if maxRequest <= 0 {
		maxRequest = 64
	}
	grpcOpts = append(grpcOpts, grpc.MaxRecvMsgSize(maxRequest<<20))
	if tlsCfg != nil {
		grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}
	grpcOpts = append(grpcOpts, grpc.UnaryInterceptor(securitySvc.UnaryInterceptor()))

	grpcRcv := receiver.NewGRPCReceiver(pipeline, grpcOpts...)
	// otlpLs tracks the currently-bound OTLP listeners so the settings
	// endpoint can hot-swap ports without a process restart.
	type otlpLs struct {
		mu   sync.Mutex
		lns  []net.Listener
		port int
	}
	closeOTLP := func(ls *otlpLs) {
		ls.mu.Lock()
		defer ls.mu.Unlock()
		for _, ln := range ls.lns {
			ln.Close()
		}
		ls.lns = nil
		ls.port = 0
	}

	grpcLS := &otlpLs{}
	httpLS := &otlpLs{}
	var otlpServersMu sync.Mutex
	var otlpServers []*http.Server
	var receiversOnce sync.Once
	var receiversErr error
	shutdownReceivers := func() error {
		receiversOnce.Do(func() {
			closeOTLP(httpLS)
			closeOTLP(grpcLS)
			grpcRcv.Stop()
			otlpServersMu.Lock()
			servers := append([]*http.Server(nil), otlpServers...)
			otlpServersMu.Unlock()
			for _, server := range servers {
				if err := server.Shutdown(context.Background()); err != nil {
					receiversErr = errors.Join(receiversErr, fmt.Errorf("drain OTLP HTTP: %w", err))
				}
			}
		})
		return receiversErr
	}
	defer func() {
		pipeline.StopExternalIntake()
		stopBackground()
		runErr = errors.Join(runErr, shutdownOTel())
		runErr = errors.Join(runErr, shutdownReceivers())
	}()
	startGRPC := func(port int) error {
		closeOTLP(grpcLS)
		if port == 0 {
			return nil
		}
		lns, err := listenAll(hosts, port)
		if err != nil {
			return err
		}
		grpcLS.mu.Lock()
		grpcLS.lns = lns
		grpcLS.port = port
		grpcLS.mu.Unlock()
		for _, ln := range lns {
			ln := ln
			go func() {
				if err := grpcRcv.Serve(ln); err != nil {
					slog.Error("grpc receiver stopped", "err", err)
				}
			}()
		}
		return nil
	}
	// Track per-receiver bind success so we can fail fast if none of the
	// configured receivers come up — otherwise the process keeps running, looks
	// healthy, and silently ingests nothing. (The both-disabled case is already
	// rejected at the top of run() via receiverConfigError.)
	rcvUp := 0
	if err := startGRPC(cfg.OTLPGRPCPort); err != nil {
		slog.Error("grpc receiver listen failed", "err", err)
	} else if cfg.OTLPGRPCPort != 0 {
		rcvUp++
	}

	// Now that gRPC receiver is running, set up real telemetry if needed. An
	// explicitly configured endpoint that fails to set up is a hard error — a
	// silent warning here means self-telemetry is misconfigured but invisible.
	if cfg.SelfTelemetryEndpoint != "" {
		if err := setupOTel(cfg.SelfTelemetryEndpoint); err != nil {
			return fmt.Errorf("self-telemetry setup (endpoint %q): %w", cfg.SelfTelemetryEndpoint, err)
		}
		slog.Info("Spaniel self-monitoring active", "otel.endpoint", cfg.SelfTelemetryEndpoint)
	}

	httpRcv := receiver.NewHTTPReceiver(pipeline)
	httpRcv.SetForwarder(fwd)
	otlpMux := http.NewServeMux()
	otlpMux.HandleFunc("/v1/traces", httpRcv.HandleTraces)
	otlpMux.HandleFunc("/v1/logs", httpRcv.HandleLogs)
	otlpMux.HandleFunc("/v1/metrics", httpRcv.HandleMetrics)
	// Instrument inbound OTLP/HTTP so an ingest shows as one trace:
	// "POST /v1/traces" → IngestTraces → db.flush.
	var otlpHandler http.Handler = otelhttp.NewHandler(telemetry.HTTP.RouteMiddleware(nil)(otlpMux), "spaniel.otlp",
		otelhttp.WithSpanNameFormatter(telemetry.HTTP.ServerSpanName),
	)
	otlpHandler = securitySvc.HTTP(otlpHandler, false)

	startOTLPHTTP := func(port int) error {
		closeOTLP(httpLS)
		if port == 0 {
			return nil
		}
		lns, err := listenAll(hosts, port)
		if err != nil {
			return err
		}
		lns = wrapTLS(lns, tlsCfg)
		httpLS.mu.Lock()
		httpLS.lns = lns
		httpLS.port = port
		httpLS.mu.Unlock()
		otlpServer := &http.Server{Handler: otlpHandler, ReadHeaderTimeout: 10 * time.Second}
		otlpServersMu.Lock()
		otlpServers = append(otlpServers, otlpServer)
		otlpServersMu.Unlock()
		go func() {
			if err := serveAll(lns, otlpServer); err != nil {
				slog.Error("otlp http receiver stopped", "err", err)
			}
		}()
		return nil
	}
	if err := startOTLPHTTP(cfg.OTLPHTTPPort); err != nil {
		slog.Error("otlp http receiver listen failed", "err", err)
	} else if cfg.OTLPHTTPPort != 0 {
		rcvUp++
	}

	// If every configured OTLP receiver failed to bind, there is no way to
	// ingest telemetry — refuse to start rather than masquerade as healthy.
	if rcvUp == 0 {
		return fmt.Errorf("all OTLP receivers failed to bind (gRPC :%d, HTTP :%d) — no telemetry can be ingested; check the ports are free (lsof -i :%d)",
			cfg.OTLPGRPCPort, cfg.OTLPHTTPPort, cfg.OTLPGRPCPort)
	}

	var manifests *coverage.Manifests
	if cfg.RoutesFile != "" {
		m, err := coverage.LoadManifest(cfg.RoutesFile)
		if err != nil {
			slog.Error("routes-file load failed", "err", err)
		} else {
			manifests = m
			total := 0
			for _, rs := range m.Routes {
				total += len(rs)
			}
			fmt.Printf("  Routes    →  %s (%d declared)\n", cfg.RoutesFile, total)
		}
	}
	var mcpHandler *mcp.Handler
	if cfg.MCPEnabled {
		mcpHandler = mcp.NewHandler(store, mcp.Options{
			Security:       securitySvc,
			Version:        version,
			GitSHA:         gitSHA,
			AllowWrites:    cfg.MCPAllowWrites,
			AllowSQLWrites: cfg.MCPAllowWritesSQL,
			PublicURL:      cfg.PublicURL,
			Hub:            hub,
			Manifests:      manifests,
			Forwarder:      fwd,
			Throughput:     pipeline,
			Drops:          pipeline.DropCounters(),
			Sources:        pipeline,
			MaxDBSizeBytes: storagePolicy.maxBytes.Load,
			AutoPrune:      storagePolicy.autoPrune.Load,
		})
	}
	// Include the effective CLI token in settings persistence as well.
	cfg.Viper.Set("bearer_token", cfg.BearerToken)
	cfg.Viper.Set("source_rps", cfg.SourceRPS)
	cfg.Viper.Set("source_burst", cfg.SourceBurst)
	extended, err := newExtendedRuntime(cfg.Viper, pipeline, fwd, store)
	if err != nil {
		return err
	}
	defer extended.Close()
	settingsSvc := &api.SettingsService{
		Security:               securitySvc,
		SecurityEnabledSource:  securitySource(cfg.Viper, "api_token_security"),
		SecurityPasswordSource: securitySource(cfg.Viper, "encryption_password"),
		ApplyExtended:          func() error { return extended.apply(cfg.Viper, pipeline, fwd) },
		IngestionStatus:        pipeline.IngestionStatus,
		Viper:                  cfg.Viper,
		ConfigPath:             cfg.ConfigPath,
		Version:                version,
		StartedAt:              time.Now(),
		OTLPGRPCPort:           cfg.OTLPGRPCPort,
		OTLPHTTPPort:           cfg.OTLPHTTPPort,
		TLSEnabled:             tlsCfg != nil,
		BearerTokenSet:         securitySvc.Enabled(),
		MCPEnabled:             cfg.MCPEnabled,
		MCPAllowWrites:         cfg.MCPAllowWrites,
		LiveGRPCPort: func() int {
			grpcLS.mu.Lock()
			defer grpcLS.mu.Unlock()
			return grpcLS.port
		},
		LiveHTTPPort: func() int {
			httpLS.mu.Lock()
			defer httpLS.mu.Unlock()
			return httpLS.port
		},
		SetLiveGRPCPort: startGRPC,
		SetLiveHTTPPort: startOTLPHTTP,
		MaxDBSizeBytes:  storagePolicy.maxBytes.Load,
		SetStoragePolicy: func(maxDBSizeMB int, autoPrune bool) {
			storagePolicy.Update(int64(maxDBSizeMB)*1024*1024, autoPrune)
			telemetry.Catalog().SetStorageDBSizeLimit(int64(maxDBSizeMB) * 1024 * 1024)
		},
		SetMCPAllowWrites: func(enabled bool) {
			if mcpHandler != nil {
				mcpHandler.SetAllowWrites(enabled)
			}
		},
		ReloadDashboards: func() error {
			return loadDashboardDefinitions(store, expandHome(cfg.Viper.GetString("dashboards_dir")))
		},
		ReloadAlerts: func() error {
			return loadAlertDefinitions(store, expandHome(cfg.Viper.GetString("alerts_dir")))
		},
		SetSelfMonitor: func(enabled bool) error {
			var endpoint string
			if enabled {
				grpcLS.mu.Lock()
				port := grpcLS.port
				grpcLS.mu.Unlock()
				if port <= 0 {
					port = cfg.OTLPGRPCPort
				}
				endpoint = fmt.Sprintf("localhost:%d", port)
			}
			return setupOTel(endpoint)
		},
	}
	settingsSvc.PersistActiveSession = settingsSvc.SaveActiveSession
	if createdSession && !cfg.AdvanceSessionOnStart && cfg.Viper != nil {
		if err := settingsSvc.SaveActiveSession(sess.ID); err != nil {
			return fmt.Errorf("persist active session: %w", err)
		}
	}
	apiRouter := api.NewRouterFull(store, hub, fwd, manifests, settingsSvc, pipeline, pipeline.DropCounters(), pipeline)

	var uiHandler http.Handler
	if cfg.Dev {
		viteURL, _ := url.Parse("http://localhost:5173")
		proxy := httputil.NewSingleHostReverseProxy(viteURL)
		// Friendly error when vite isn't up — the default reverse-proxy
		// behaviour returns 502 with no body, which is confusing in
		// `--dev` mode where a missing vite is the most common mistake.
		proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, "spaniel --dev: could not reach vite at http://localhost:5173\n\n"+
				"start it in another terminal:\n  cd frontend && pnpm dev --host 127.0.0.1\n\n"+
				"or run the bundled `make dev` which launches both.\n\nupstream error: %v\n", err)
		}
		uiHandler = proxy
	} else {
		distFS, err := fs.Sub(frontend.DistFS, "dist")
		if err != nil {
			return fmt.Errorf("frontend FS: %w", err)
		}
		// SPA fallback: serve index.html for client-side routes
		uiHandler = &spaHandler{distFS: distFS}
	}

	mainMux := http.NewServeMux()
	mainMux.Handle("/api/", apiRouter)
	mainMux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, r *http.Request) {
		if !cfg.Viper.GetBool("self_monitor") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.Header.Set(telemetry.SelfTelemetryHeader, "true")
		httpRcv.HandleTraces(w, r)
	})
	mainMux.Handle("/ws", apiRouter)
	if mcpHandler != nil {
		mainMux.Handle("/mcp", mcpHandler)
		mainMux.Handle("/mcp/", mcpHandler)
	}
	if cfg.Debug {
		mainMux.HandleFunc("/debug/pprof/", pprof.Index)
		mainMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mainMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mainMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mainMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	mainMux.Handle("/", uiHandler)

	var mainHandler http.Handler = mainMux
	mainHandler = securitySvc.HTTP(mainHandler, true)

	startSpan.End()
	_ = startCtx
	printBanner(cfg)

	scheme := "http"
	if tlsCfg != nil {
		scheme = "https"
	}
	if !cfg.NoBrowser {
		go func() {
			time.Sleep(300 * time.Millisecond)
			openBrowser(fmt.Sprintf("%s://localhost:%d", scheme, cfg.Port))
		}()
	}

	ctx, stop := notifyShutdown(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopDefinitionWatcher, err := watchDefinitionDirectories(ctx, store, hub, cfg.DashboardsDir, cfg.AlertsDir)
	if err != nil {
		return fmt.Errorf("watch YAML directories: %w", err)
	}
	defer stopDefinitionWatcher()
	go broadcastUILoop(ctx, hub, pipeline, fwd)
	api.ConfigureAlertDelivery(api.AlertDelivery{BrowserEnabled: func() bool { return cfg.Viper.GetBool("alerts.browser_enabled") }, PushoverEnabled: func() bool { return cfg.Viper.GetBool("alerts.pushover_enabled") }, BrowserTemplate: func() string { return cfg.Viper.GetString("alerts.browser_template") }, PushoverTemplate: func() string { return cfg.Viper.GetString("alerts.pushover_template") }, PushoverUserKey: os.Getenv("SPANIEL_ALERTS_PUSHOVER_USER_KEY"), PushoverAPIToken: os.Getenv("SPANIEL_ALERTS_PUSHOVER_API_TOKEN"), RecordEvent: func(e *storage.AlertEvent) { _ = store.RecordAlertEvent(e) }, RecordNotification: func(n *storage.NotificationRecord) { _ = store.RecordNotification(n) }})
	api.StartAlertEvaluator(ctx, store, hub, 15*time.Second)

	lns, err := listenAll(hosts, cfg.Port)
	if err != nil {
		return fmt.Errorf("ui/api listen: %w", err)
	}
	slog.Info("Spaniel server ready", "http.port", cfg.Port, "otlp.grpc.port", cfg.OTLPGRPCPort, "otlp.http.port", cfg.OTLPHTTPPort)

	srv := &http.Server{
		Handler: mainHandler,
		// ReadHeaderTimeout bounds how long a client may take to send request
		// headers — the standard slowloris mitigation. IdleTimeout reaps idle
		// keep-alive connections.
		//
		// ReadTimeout/WriteTimeout are deliberately left unset: this server also
		// carries the long-lived WebSocket (/ws) and long-running pprof profiles
		// (/debug/pprof/profile), which a whole-request deadline would sever. OTLP
		// ingest runs on a separate listener (see startOTLPHTTP), so these
		// timeouts never touch ingest payloads.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// On signal: trigger graceful HTTP drain, then run shutdown tasks.
	uiShutdownDone := make(chan error, 1)
	go func() {
		<-ctx.Done()
		pipeline.StopExternalIntake()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		uiShutdownDone <- srv.Shutdown(shutCtx)
	}()

	serveErr := serveAll(wrapTLS(lns, tlsCfg), srv)
	if ctx.Err() != nil {
		if err := <-uiShutdownDone; err != nil {
			_ = srv.Close()
			return fmt.Errorf("drain UI HTTP: %w", err)
		}
	}

	pipeline.StopExternalIntake()
	// Finish any physical swap before the last self-export, so maintenance
	// cannot reject that export while shutdown is draining.
	stopBackground()
	// Finish self-export while its receiver is still available.
	selfErr := shutdownOTel()
	// Stop new connections and let already accepted requests finish before the
	// pipeline rejects new work and storage is closed.
	if err := shutdownReceivers(); err != nil {
		return errors.Join(selfErr, err)
	}
	// Stop accepting exports and drain the shared write batch before retention.
	if err := pipeline.Close(context.Background()); err != nil {
		return errors.Join(selfErr, fmt.Errorf("drain ingestion: %w", err))
	}
	// Shutdown tasks: run a final retention pass, flush drop counters, close DB.
	retCfg := retentionConfig(cfg.RetentionDays, cfg.MaxSessions, 0)
	retCfg.MaxDBSizeBytes = storagePolicy.RetentionSizeLimit()
	shutdownErr := selfErr
	if _, err := store.Prune(retCfg, store.ActiveSessionID()); err != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("shutdown retention: %w", err))
	}
	dc := pipeline.DropCounters()
	if err := store.SaveDropCounters(dc.DroppedSpansTotal(), dc.DroppedLogsTotal(), dc.DroppedMetricPointsTotal()); err != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("save drop counters: %w", err))
	}

	// A listener-closed error from a clean shutdown is not a real failure.
	if ctx.Err() != nil {
		return shutdownErr
	}
	return errors.Join(shutdownErr, serveErr)
}

// bindHosts returns the configured bind addresses (IPv4 and/or IPv6). Blank
// entries are skipped, so a family left empty is simply not served.
func bindHosts(cfg runConfig) []string {
	var hosts []string
	if cfg.BindAddressV4 != "" {
		hosts = append(hosts, cfg.BindAddressV4)
	}
	if cfg.BindAddressV6 != "" {
		hosts = append(hosts, cfg.BindAddressV6)
	}
	return hosts
}

// listenAll binds a TCP listener for each host at the given port. It tolerates
// per-host failures (e.g. an IPv6 wildcard that already covers IPv4) as long as
// at least one listener comes up.
func listenAll(hosts []string, port int) ([]net.Listener, error) {
	var lns []net.Listener
	var firstErr error
	for _, h := range hosts {
		ln, err := net.Listen("tcp", net.JoinHostPort(h, strconv.Itoa(port)))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		lns = append(lns, ln)
	}
	if len(lns) == 0 {
		if firstErr == nil {
			firstErr = fmt.Errorf("no bind addresses configured")
		}
		// A port already in use is the overwhelmingly common failure here and
		// the bare OS string ("bind: address already in use") gives no next
		// step — point at the likely cause and how to find the culprit.
		if errors.Is(firstErr, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("port %d already in use — another spaniel may be running (lsof -i :%d): %w", port, port, firstErr)
		}
		return nil, firstErr
	}
	return lns, nil
}

func wrapTLS(lns []net.Listener, tlsCfg *tls.Config) []net.Listener {
	if tlsCfg == nil {
		return lns
	}
	wrapped := make([]net.Listener, len(lns))
	for i, ln := range lns {
		wrapped[i] = tls.NewListener(ln, tlsCfg)
	}
	return wrapped
}

// serveHTTP serves h on every listener, returning the first error once all
// listeners have stopped (they are closed together on shutdown / port swap).
func serveHTTP(lns []net.Listener, h http.Handler) error {
	var g errgroup.Group
	for _, ln := range lns {
		g.Go(func() error { return http.Serve(ln, h) })
	}
	return g.Wait()
}

// serveAll serves srv on every listener, returning the first error once all
// listeners have stopped. This is the graceful-shutdown variant: callers drive
// shutdown via srv.Shutdown(ctx) rather than closing listeners directly, so
// the expected http.ErrServerClosed is treated as a clean stop.
func serveAll(lns []net.Listener, srv *http.Server) error {
	var g errgroup.Group
	for _, ln := range lns {
		g.Go(func() error {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				return err
			}
			return nil
		})
	}
	return g.Wait()
}

func printBanner(cfg runConfig) {
	scheme := "http"
	if cfg.TLSCert != "" && cfg.TLSKey != "" {
		scheme = "https"
	}
	fmt.Printf("\nspaniel 🐕\n")
	if cfg.Dev {
		fmt.Printf("  UI        →  %s://localhost:%d  (DEV — proxying to vite at :5173)\n", scheme, cfg.Port)
	} else {
		fmt.Printf("  UI        →  %s://localhost:%d\n", scheme, cfg.Port)
	}
	if cfg.OTLPGRPCPort > 0 {
		fmt.Printf("  OTLP/gRPC →  localhost:%d\n", cfg.OTLPGRPCPort)
	} else {
		fmt.Printf("  OTLP/gRPC →  disabled\n")
	}
	if cfg.OTLPHTTPPort > 0 {
		fmt.Printf("  OTLP/HTTP →  localhost:%d\n", cfg.OTLPHTTPPort)
	} else {
		fmt.Printf("  OTLP/HTTP →  disabled\n")
	}
	if cfg.TLSCert != "" {
		fmt.Printf("  TLS       →  enabled (%s)\n", cfg.TLSCert)
	}
	if cfg.Viper.GetBool("api_token_security") {
		fmt.Printf("  Auth      →  bearer token required\n")
	}
	if cfg.MCPEnabled {
		writes := "read-only"
		if cfg.MCPAllowWrites {
			writes = "read+write tools"
		}
		if cfg.MCPAllowWritesSQL {
			if !cfg.MCPAllowWrites {
				writes = "read tools"
			}
			writes += ", SQL writes enabled"
		}
		fmt.Printf("  MCP       →  %s://%s:%d/mcp  (%s)\n", scheme, displayHost(cfg), cfg.Port, writes)
	}
	fmt.Printf("  DB        →  %s\n", cfg.DBPath)
	for _, u := range cfg.ForwardURLs {
		fmt.Printf("  Forward   →  %s\n", u)
	}
	fmt.Println()
}

// displayHost returns the host to print in URLs. Loopback and wildcard binds
// resolve to "localhost" (the address a local client uses); an explicit
// non-loopback bind (e.g. a LAN IP) is shown as-is, since "localhost" would be
// wrong for reaching it.
func displayHost(cfg runConfig) string {
	h := cfg.BindAddressV4
	if h == "" {
		h = cfg.BindAddressV6
	}
	switch h {
	case "", "0.0.0.0", "::", "127.0.0.1", "::1":
		return "localhost"
	default:
		return h
	}
}

func defaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".spaniel", "spaniel.duckdb")
}

func sessionImport(apiBase, label, filePath, format string) error {
	var data []byte
	var err error
	if filePath == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(filePath)
	}
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}

	q := url.Values{}
	q.Set("label", label)
	q.Set("format", format)
	endpoint := apiBase + "/api/sessions/import?" + q.Encode()

	resp, err := http.Post(endpoint, "application/json", bytes.NewReader(data)) //nolint:gosec
	if err != nil {
		return fmt.Errorf("connect to spaniel at %s: %w", apiBase, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("import failed (%d): %s", resp.StatusCode, string(body))
	}

	var result struct {
		Data struct {
			Session struct {
				ID    string `json:"id"`
				Label string `json:"label"`
			} `json:"session"`
			SpanCount  int `json:"span_count"`
			TraceCount int `json:"trace_count"`
		} `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&result) //nolint:errcheck

	d := result.Data
	fmt.Printf("imported: %s (%s) — %d traces, %d spans\n",
		d.Session.Label, d.Session.ID[:8], d.TraceCount, d.SpanCount)
	return nil
}

func sessionNew(apiBase, label string) error {
	body, _ := json.Marshal(map[string]string{"label": label})
	resp, err := http.Post(apiBase+"/api/sessions", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("connect to spaniel at %s: %w", apiBase, err)
	}
	defer resp.Body.Close()
	var result struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&result) //nolint:errcheck

	sessID := result.Data.ID
	if sessID == "" {
		return fmt.Errorf("no session ID in response")
	}

	actResp, err := http.Post(apiBase+"/api/sessions/"+sessID+"/activate", "application/json", nil)
	if err != nil {
		return fmt.Errorf("activate session: %w", err)
	}
	actResp.Body.Close()

	fmt.Printf("session created and activated: %s (%s)\n", label, sessID[:8])
	return nil
}

func openBrowser(u string) {
	var cmd string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
		args = []string{u}
	case "windows":
		cmd = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", u}
	default:
		cmd = "xdg-open"
		args = []string{u}
	}
	exec.Command(cmd, args...).Start() //nolint:errcheck
}
