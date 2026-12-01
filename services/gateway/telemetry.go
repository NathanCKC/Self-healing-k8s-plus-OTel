package main

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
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
