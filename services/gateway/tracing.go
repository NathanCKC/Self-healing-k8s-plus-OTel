package main

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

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
