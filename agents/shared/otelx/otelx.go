// Package otelx configures OpenTelemetry tracing. Span types follow the
// categories MLflow uses for agent traces.
package otelx

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// SpanType is the attribute key that classifies a span.
const SpanType = "span.type"

const (
	Agent     = "AGENT"
	ChatModel = "CHAT_MODEL"
	Tool      = "TOOL"
	HTTP      = "HTTP"
)

// Setup installs a global tracer provider exporting to an OTLP gRPC endpoint
// (e.g. "127.0.0.1:4317"). An empty endpoint keeps the no-op provider.
// W3C trace context propagation is always installed.
func Setup(ctx context.Context, service, endpoint string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	if endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpoint(endpoint), otlptracegrpc.WithInsecure())
	if err != nil {
		return nil, fmt.Errorf("otlp exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewSchemaless(semconv.ServiceName(service))),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}
