package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/zfogg/spaniel/internal/telemetry"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type cliTelemetryState struct {
	span     trace.Span
	shutdown func(context.Context) error
}

// startCLITelemetry configures the global OTel pipeline under spaniel-cli for
// CLI subcommands when an OTLP endpoint is configured (or self_monitor is on).
// It starts a root span named after the command path so CPU work in the CLI
// reports under spaniel-cli and outbound HTTP calls propagate W3C traceparent.
func startCLITelemetry(cmd *cobra.Command, v *viper.Viper) *cliTelemetryState {
	if cmd == nil || cmd.Parent() == nil {
		// Root command runs the server itself (spaniel-api / spaniel-mcp).
		return nil
	}
	switch cmd.Name() {
	case "version", "help", "completion", "mcp":
		return nil
	}
	endpoint, insecure := resolveCLIOTLPEndpoint(v)
	sd, err := telemetry.Setup(cmd.Context(), telemetry.Config{
		Endpoint:    endpoint,
		ServiceName: telemetry.CLIService,
		Version:     version,
		Insecure:    insecure,
	})
	if err != nil {
		// Telemetry must never break a CLI command.
		return nil
	}
	ctx, span := telemetry.Tracer("cli").Start(cmd.Context(), cmd.CommandPath(), trace.WithSpanKind(trace.SpanKindInternal))
	cmd.SetContext(ctx)
	return &cliTelemetryState{span: span, shutdown: sd}
}

func (s *cliTelemetryState) finish(err error) {
	if s == nil {
		return
	}
	if err != nil {
		s.span.RecordError(err)
		s.span.SetStatus(codes.Error, err.Error())
	}
	s.span.End()
	if s.shutdown != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.shutdown(ctx)
	}
}

func resolveCLIOTLPEndpoint(v *viper.Viper) (endpoint string, insecure bool) {
	if raw := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			return u.Host, strings.EqualFold(u.Scheme, "http")
		}
		return raw, true
	}
	if v != nil && v.GetBool("self_monitor") {
		port := v.GetInt("otlp_grpc_port")
		if port <= 0 {
			port = 4317
		}
		return fmt.Sprintf("127.0.0.1:%d", port), true
	}
	return "", false
}
