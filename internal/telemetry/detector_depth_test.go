package telemetry

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestDetectorDepthHighWaterSurvivesDrain(t *testing.T) {
	var m Metrics
	m.SetDetectorQueueDepth(7)
	m.SetDetectorQueueDepth(2)
	m.SetDetectorDebounceDepth(11)
	m.SetDetectorDebounceDepth(0)
	if m.detectorQueueDepth.Load() != 2 || m.detectorQueueHighWater.Load() != 7 {
		t.Fatal("queue depth or high-water mark incorrect")
	}
	if m.detectorDebounceDepth.Load() != 0 || m.detectorDebounceHighWater.Load() != 11 {
		t.Fatal("debounce depth or high-water mark incorrect")
	}
}

func TestDetectorDepthUsesCurrentMetricsCatalog(t *testing.T) {
	previousProvider := otel.GetMeterProvider()
	metricsMu.Lock()
	previousCatalog := metricsCatalog
	metricsMu.Unlock()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previousProvider)
		metricsMu.Lock()
		metricsCatalog = previousCatalog
		activeMetrics.Store(previousCatalog)
		metricsMu.Unlock()
		_ = provider.Shutdown(context.Background())
	})
	old := InitMetrics()
	old.SetDetectorQueueDepth(23)
	current := InitMetrics()
	current.SetDetectorQueueDepth(7)
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "spaniel.detector.queue.high_water" {
				continue
			}
			gauge, ok := metric.Data.(metricdata.Gauge[int64])
			if !ok || len(gauge.DataPoints) != 1 || gauge.DataPoints[0].Value != 7 {
				t.Fatalf("queue high water = %#v, want current catalog value 7", metric.Data)
			}
			return
		}
	}
	t.Fatal("queue high-water metric missing")
}

func TestLintQueueHighWaterSurvivesDrain(t *testing.T) {
	previousDepth := lintQueueDepth.Swap(0)
	previousHighWater := lintQueueHighWater.Swap(0)
	t.Cleanup(func() {
		lintQueueDepth.Store(previousDepth)
		lintQueueHighWater.Store(previousHighWater)
	})
	AdjustLintQueue(3)
	AdjustLintQueue(-3)
	if lintQueueDepth.Load() != 0 || lintQueueHighWater.Load() != 3 {
		t.Fatalf("lint depth=%d high-water=%d, want 0 and 3", lintQueueDepth.Load(), lintQueueHighWater.Load())
	}
}

func TestSelfIngestQueueHighWaterSurvivesDrain(t *testing.T) {
	var m Metrics
	m.SetSelfIngestBatchQueue(3, 4096)
	m.SetSelfIngestBatchQueue(0, 0)
	if m.selfIngestDepth.Load() != 0 || m.selfIngestBytes.Load() != 0 || m.selfIngestHighWater.Load() != 3 {
		t.Fatalf("self queue depth=%d bytes=%d high-water=%d", m.selfIngestDepth.Load(), m.selfIngestBytes.Load(), m.selfIngestHighWater.Load())
	}
}
