package telemetry

import (
	"net/http"
	"time"

	gotelhttp "github.com/zfogg/gotel/go/tracers/http"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

var HTTP = gotelhttp.Namer{Prefix: "spaniel"}

type defaultTransportRoundTripper struct{}

func (defaultTransportRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return otelhttp.NewTransport(http.DefaultTransport, otelhttp.WithSpanNameFormatter(HTTP.ClientSpanName)).RoundTrip(r)
}

// HTTPTransport wraps base with OpenTelemetry HTTP client tracing and W3C
// traceparent propagation. Passing nil resolves http.DefaultTransport at
// request time.
func HTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		return defaultTransportRoundTripper{}
	}
	return otelhttp.NewTransport(base, otelhttp.WithSpanNameFormatter(HTTP.ClientSpanName))
}

// HTTPClient returns an *http.Client that emits client spans and propagates
// W3C traceparent headers to downstream services.
func HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: HTTPTransport(nil),
	}
}
