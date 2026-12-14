package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/zfogg/spaniel/internal/storage"
)

// Final self exports must reach the coordinator before it closes. Closing it
// first returns retryable UNAVAILABLE to our own metrics exporter and can
// leave the process retrying until Docker force-kills it.
func TestRunSelfMonitoringShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	oldNotify := notifyShutdown
	notifyShutdown = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return ctx, func() {} }
	t.Cleanup(func() { notifyShutdown = oldNotify; cancel() })
	freePort := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		return port
	}
	port, grpcPort, httpPort := freePort(), freePort(), freePort()
	path := filepath.Join(t.TempDir(), "self-shutdown.duckdb")
	cfg := runConfig{
		Viper: viper.New(),
		Port:  port, DBPath: path, NoBrowser: true, BindAddressV4: "127.0.0.1",
		OTLPGRPCPort: grpcPort, OTLPHTTPPort: httpPort,
		SelfTelemetryEndpoint: fmt.Sprintf("127.0.0.1:%d", grpcPort),
		SelfTelemetryService:  "shutdown-self-test", SelfTelemetryInsecure: true,
		SampleAlwaysKeep: "error",
	}
	done := make(chan error, 1)
	go func() { done <- run(cfg) }()
	client := &http.Client{Timeout: time.Second}
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
		if err == nil {
			_ = response.Body.Close()
			ready = response.StatusCode == http.StatusOK
			if ready {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		t.Fatal("self-monitoring collector never became healthy")
	}
	// A successful external export produces self-monitoring logs and spans;
	// shutdown must flush those while the receiver is still accepting them.
	body := `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"shutdown-fixture"}}]},"scopeLogs":[{"logRecords":[{"timeUnixNano":"1797190000000000000","body":{"stringValue":"before-shutdown"}}]}]}]}`
	exportClient := &http.Client{Timeout: 10 * time.Second}
	response, err := exportClient.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/logs", httpPort), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("fixture export status: %d", response.StatusCode)
	}
	inflight := make(chan int, 1)
	go func() {
		response, err := exportClient.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/logs", httpPort), "application/json", strings.NewReader(strings.ReplaceAll(body, "before-shutdown", "in-flight-shutdown")))
		if err != nil {
			inflight <- 0
			return
		}
		_ = response.Body.Close()
		inflight <- response.StatusCode
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("self export shutdown retried against a closed ingestion queue")
	}
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if status := <-inflight; status == http.StatusOK {
		var logs int
		if err := db.SQL().QueryRow("SELECT count(*) FROM logs WHERE body = ?", "in-flight-shutdown").Scan(&logs); err != nil {
			t.Fatal(err)
		}
		if logs != 1 {
			t.Fatalf("acknowledged in-flight log count = %d, want 1", logs)
		}
	}
	var metrics int
	if err := db.SQL().QueryRow("SELECT count(*) FROM metrics WHERE service_name = ?", cfg.SelfTelemetryService).Scan(&metrics); err != nil {
		t.Fatal(err)
	}
	if metrics == 0 {
		t.Fatal("final self metrics were not persisted before shutdown")
	}
}

func TestRunStartupFailureClosesOTLPListener(t *testing.T) {
	ui, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ui.Close()
	otlp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	otlpPort := otlp.Addr().(*net.TCPAddr).Port
	_ = otlp.Close()
	cfg := runConfig{
		Viper: viper.New(), Port: ui.Addr().(*net.TCPAddr).Port,
		DBPath:    filepath.Join(t.TempDir(), "startup-failure.duckdb"),
		NoBrowser: true, BindAddressV4: "127.0.0.1", OTLPHTTPPort: otlpPort,
	}
	if err := run(cfg); err == nil {
		t.Fatal("expected UI bind failure")
	}
	rebound, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", otlpPort))
	if err != nil {
		t.Fatalf("OTLP listener leaked after startup failure: %v", err)
	}
	_ = rebound.Close()
}
