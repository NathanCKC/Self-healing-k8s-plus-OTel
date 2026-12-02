package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// traceHandler wraps another slog.Handler and adds trace_id/span_id when the context has a span.
type traceHandler struct{ slog.Handler }

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

// These two keep the wrapper in place when someone calls logger.With(...) or WithGroup(...).
func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{h.Handler.WithAttrs(attrs)}
}
func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{h.Handler.WithGroup(name)}
}

func initLogger() {
	base := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	slog.SetDefault(slog.New(traceHandler{base}))
}

func initTracer(ctx context.Context) (*sdktrace.TracerProvider, error) {
	// (a) Exporter: sends spans over OTLP/HTTP
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}

	// (b) Provider: creates spans and hands finished ones to a background batcher
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
	)

	// (c) Register globally, so otelhttp (and any library) finds it
	otel.SetTracerProvider(tp)

	// (d) Propagator: HOW trace context is written to and read from headers
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, // the W3C `traceparent` header
		propagation.Baggage{},      // optional extra key/values across services
	))

	return tp, nil
}

func initMeter(ctx context.Context) (*sdkmetric.MeterProvider, error) {
	exporter, err := otlpmetrichttp.New(ctx) // same env var as traces: OTEL_EXPORTER_OTLP_ENDPOINT
	if err != nil {
		return nil, err
	}

	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter,
			sdkmetric.WithInterval(10*time.Second))), // push aggregated metrics every 10 s
	)
	otel.SetMeterProvider(mp)
	return mp, nil
}
