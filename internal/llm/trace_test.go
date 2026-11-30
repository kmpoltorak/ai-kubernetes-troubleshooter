package llm

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/config"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestProviderInferenceSpans(t *testing.T) {
	const private = "synthetic-private-text"
	openAICall := fmt.Sprintf(`"choices":[{"message":{"content":%q}}]`, validJSON)
	for _, tc := range []struct {
		name, provider, operation, providerAttr, response, responseModel, errorType string
		inputTokens, outputTokens                                                   int64 // -1 means unreported.
		httpStatus                                                                  int
	}{
		{
			name: "openai", provider: "openai", operation: "chat", providerAttr: "openai",
			response:      `{"model":"reported-model","usage":{"prompt_tokens":11,"completion_tokens":0},` + openAICall + `}`,
			responseModel: "reported-model", inputTokens: 11, outputTokens: 0,
		},
		{
			name: "anthropic", provider: "anthropic", operation: "chat", providerAttr: "anthropic",
			response:      fmt.Sprintf(`{"model":"reported-model","usage":{"input_tokens":11,"cache_read_input_tokens":5,"cache_creation_input_tokens":3,"output_tokens":7},"content":[{"text":%q}]}`, validJSON),
			responseModel: "reported-model", inputTokens: 19, outputTokens: 7,
		},
		{
			name: "gemini", provider: "gemini", operation: "generate_content", providerAttr: "gcp.gemini",
			response:      fmt.Sprintf(`{"modelVersion":"reported-model","usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":4,"thoughtsTokenCount":3},"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":%q}]}}]}`, validJSON),
			responseModel: "reported-model", inputTokens: 11, outputTokens: 7,
		},
		{
			name: "unknown usage", provider: "openai", operation: "chat", providerAttr: "openai",
			response: `{"model":"reported-model ` + private + `",` + openAICall + `}`, inputTokens: -1, outputTokens: -1,
		},
		{
			name: "malformed usage", provider: "openai", operation: "chat", providerAttr: "openai",
			response: `{"usage":"unsupported",` + openAICall + `}`, inputTokens: -1, outputTokens: -1,
		},
		{
			name: "invalid analysis", provider: "openai", operation: "chat", providerAttr: "openai",
			response:      `{"model":"reported-model","usage":{"prompt_tokens":11,"completion_tokens":5},"choices":[{"message":{"content":"` + private + `"}}]}`,
			responseModel: "reported-model", inputTokens: 11, outputTokens: 5, errorType: "invalid_output",
		},
		{
			name: "provider error", provider: "openai", operation: "chat", providerAttr: "openai",
			response: private, httpStatus: 502, inputTokens: -1, outputTokens: -1, errorType: "502",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previous := inferenceTracer
			inferenceTracer = provider.Tracer("llm-test")
			t.Cleanup(func() { inferenceTracer = previous })
			ctx, parent := provider.Tracer("worker-test").Start(t.Context(), "triage")
			defer parent.End()

			requestTime := make(chan time.Time, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				select {
				case requestTime <- time.Now():
				default:
				}
				if tc.httpStatus != 0 {
					w.WriteHeader(tc.httpStatus)
				}
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			cfg := config.Config{LLMProvider: tc.provider, LLMModel: "requested-model", LLMTimeout: time.Second, OpenAIBaseURL: srv.URL, AnthropicBaseURL: srv.URL, GeminiBaseURL: srv.URL}
			in := sampleInput()
			in.Incident.Description = private
			_, err := FromConfig(cfg).Analyze(ctx, in)
			if (err != nil) != (tc.errorType != "") {
				t.Fatalf("Analyze error = %v, want error type %q", err, tc.errorType)
			}
			spans := recorder.Ended()
			if len(spans) != 1 {
				t.Fatalf("ended spans = %d, want one LLM span", len(spans))
			}
			span := spans[0]
			if span.Name() != tc.operation+" requested-model" || span.SpanKind() != trace.SpanKindClient || span.Parent().SpanID() != parent.SpanContext().SpanID() {
				t.Fatalf("unexpected span name %q, kind %v, parent %v", span.Name(), span.SpanKind(), span.Parent())
			}
			select {
			case received := <-requestTime:
				if received.Before(span.StartTime()) || received.After(span.EndTime()) {
					t.Fatal("provider request falls outside the span")
				}
			default:
				t.Fatal("provider request did not reach the server")
			}
			attrs := attribute.NewSet(span.Attributes()...)
			for key, want := range map[attribute.Key]string{
				"gen_ai.operation.name": tc.operation, "gen_ai.provider.name": tc.providerAttr, "gen_ai.request.model": "requested-model",
				"gen_ai.response.model": tc.responseModel, "error.type": tc.errorType,
			} {
				got, found := attrs.Value(key)
				if found != (want != "") || got.AsString() != want {
					t.Errorf("%s = %v (present %t), want %q", key, got, found, want)
				}
			}
			for key, want := range map[attribute.Key]int64{"gen_ai.usage.input_tokens": tc.inputTokens, "gen_ai.usage.output_tokens": tc.outputTokens} {
				got, found := attrs.Value(key)
				if found != (want >= 0) || found && got.AsInt64() != want {
					t.Errorf("%s = %v (present %t), want %d", key, got, found, want)
				}
			}
			if (span.Status().Code == codes.Error) != (tc.errorType != "") || span.Status().Description != "" || len(span.Events()) != 0 || strings.Contains(fmt.Sprint(span.Attributes()), private) {
				t.Fatalf("inference span status or data is unsafe: %v %v %v", span.Status(), span.Events(), span.Attributes())
			}
		})
	}
}
