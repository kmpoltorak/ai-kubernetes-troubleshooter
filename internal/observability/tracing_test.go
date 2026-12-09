package observability

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"go.opentelemetry.io/otel"

	otlp "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestTraceProviderExportsOTLP(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "troubleshooter-test")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "none")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	if provider, err := NewTraceProvider(t.Context()); provider != nil || err != nil {
		t.Fatalf("tracing should be disabled without an endpoint: %v, %v", provider, err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector.example.com:4318")
	if provider, err := NewTraceProvider(t.Context()); provider != nil || err == nil {
		t.Fatalf("invalid OTLP URL should fail setup: %v, %v", provider, err)
	}
	requests := make(chan *otlp.ExportTraceServiceRequest, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" || r.Header.Get("X-Test-Header") != "fixture" {
			t.Errorf("unexpected OTLP HTTP request: %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req otlp.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Error(err)
			return
		}
		requests <- &req
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test-header=fixture")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider, err := NewTraceProvider(ctx)
	if err != nil || provider == nil {
		t.Fatalf("tracing provider: %v, %v", provider, err)
	}
	_, span := provider.Tracer("test").Start(ctx, "test.triage")
	span.End()
	if err := provider.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-requests:
		resources := req.GetResourceSpans()
		if len(resources) != 1 || len(resources[0].GetScopeSpans()) != 1 || len(resources[0].ScopeSpans[0].GetSpans()) != 1 || resources[0].ScopeSpans[0].Spans[0].GetName() != "test.triage" {
			t.Fatalf("unexpected OTLP payload: %v", req)
		}
		for _, attr := range resources[0].GetResource().GetAttributes() {
			if attr.GetKey() == "service.name" && attr.GetValue().GetStringValue() == "troubleshooter-test" {
				return
			}
		}
		t.Fatal("OTEL_SERVICE_NAME override missing")
	default:
		t.Fatal("no trace exported on shutdown")
	}
}

// The SDK logs an OTLP header entry it cannot parse verbatim; a mistyped secret must not reach any log.
func TestTraceProviderSilencesSDKLogs(t *testing.T) {
	var logged strings.Builder
	otel.SetLogger(funcr.New(func(prefix, args string) { logged.WriteString(prefix + args) }, funcr.Options{Verbosity: 10}))
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector.example.com:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "synthetic-otlp-secret")
	provider, err := NewTraceProvider(t.Context())
	if err != nil || provider == nil {
		t.Fatalf("tracing provider: %v, %v", provider, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_ = provider.Shutdown(ctx)
	if strings.Contains(logged.String(), "synthetic-otlp-secret") {
		t.Fatalf("OTLP header value logged: %s", logged.String())
	}
}
