// Package tracing configures OpenTelemetry tracing from the standard OTEL_*
// environment variables.
package tracing

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/prometheus/common/version"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// enabled reports whether the environment asks for trace export. Tracing is opt-in
// the OTLP exporters would otherwise default to localhost.
func enabled() bool {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return false
	}
	if v := os.Getenv("OTEL_TRACES_EXPORTER"); v != "" {
		return v != "none"
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// newExporter creates an OTLP span exporter for the protocol named by OTEL_EXPORTER_OTLP_TRACES_PROTOCOL or OTEL_EXPORTER_OTLP_PROTOCOL.
// Endpoint, headers, TLS and timeout are read from the OTEL_EXPORTER_OTLP_* variables by the exporters themselves.
func newExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	if v := os.Getenv("OTEL_TRACES_EXPORTER"); v != "" && v != "otlp" {
		return nil, fmt.Errorf("unsupported OTEL_TRACES_EXPORTER %q (supported: otlp, none)", v)
	}
	proto := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if proto == "" {
		proto = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	switch proto {
	case "grpc":
		return otlptracegrpc.New(ctx)
	case "", "http/protobuf":
		return otlptracehttp.New(ctx)
	default:
		return nil, fmt.Errorf("unsupported OTLP protocol %q (supported: grpc, http/protobuf)", proto)
	}
}

// Setup installs a global tracer provider and W3C propagator when tracing is enabled.
// The returned function flushes and stops the provider; it is a no-op when tracing is disabled.
func Setup(ctx context.Context) (func(context.Context) error, error) {
	if !enabled() {
		return func(context.Context) error { return nil }, nil
	}

	exp, err := newExporter(ctx)
	if err != nil {
		return nil, err
	}

	// resource.WithFromEnv applies OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName("promxy"),
			semconv.ServiceVersion(version.Version),
		),
		resource.WithFromEnv(),
		resource.WithHost(),
	)
	if err != nil {
		return nil, err
	}

	// The sampler is read from OTEL_TRACES_SAMPLER / OTEL_TRACES_SAMPLER_ARG.
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	return tp.Shutdown, nil
}
