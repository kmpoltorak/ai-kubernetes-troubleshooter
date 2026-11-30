package llm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"

	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/redact"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

var inferenceTracer = otel.Tracer("github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/llm")

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func traceableModel(model string) bool {
	return modelID.MatchString(model) && redact.Text(model) == model
}

func startInference(ctx context.Context, operation, provider attribute.KeyValue, model string) (context.Context, trace.Span) {
	name := operation.Value.AsString()
	attrs := []attribute.KeyValue{operation, provider, semconv.GenAIOutputTypeJSON}
	if traceableModel(model) {
		name += " " + model
		attrs = append(attrs, semconv.GenAIRequestModel(model))
	}
	return inferenceTracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

func recordInferenceResponse(span trace.Span, model string, input, output *int64) {
	if !span.IsRecording() {
		return
	}
	if traceableModel(model) {
		span.SetAttributes(semconv.GenAIResponseModel(model))
	}
	if input != nil && *input >= 0 {
		span.SetAttributes(semconv.GenAIUsageInputTokensKey.Int64(*input))
	}
	if output != nil && *output >= 0 {
		span.SetAttributes(semconv.GenAIUsageOutputTokensKey.Int64(*output))
	}
}

func optionalTokenCount(raw json.RawMessage) *int64 {
	var count *int64
	if len(raw) == 0 || json.Unmarshal(raw, &count) != nil {
		return nil
	}
	return count
}

func totalTokens(parts ...*int64) *int64 {
	var total int64
	var reported bool
	for _, part := range parts {
		if part == nil {
			continue
		}
		if *part < 0 || *part > math.MaxInt64-total {
			return nil
		}
		total += *part
		reported = true
	}
	if !reported {
		return nil
	}
	return &total
}

func endInference(span trace.Span, err error) {
	defer span.End()
	if err == nil || !span.IsRecording() {
		return
	}
	var status *statusError
	errorType := "request_failed"
	switch {
	case errors.As(err, &status):
		errorType = strconv.Itoa(status.code)
		span.SetAttributes(semconv.HTTPResponseStatusCode(status.code))
	case errors.Is(err, context.Canceled):
		errorType = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		errorType = "timeout"
	case errors.Is(err, ErrInputTooLarge):
		errorType = "input_too_large"
	case errors.Is(err, ErrInvalidOutput):
		errorType = "invalid_output"
	}
	span.SetAttributes(semconv.ErrorTypeKey.String(errorType))
	span.SetStatus(codes.Error, "")
}
