package instrumentation

import (
	"context"
	"errors"
	"log/slog"
	"os"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/processors/minsev"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	logapi "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

var Logger = slog.New(idHandler{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})})

func Setup(ctx context.Context, serviceName string) (func(context.Context) error, error) {
	sink := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	Logger = slog.New(idHandler{sink})
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	otel.SetTracerProvider(noop.NewTracerProvider())
	noShutdown := func(context.Context) error { return nil }
	res, err := resource.New(ctx,
		resource.WithAttributes(
			attribute.String("service.version", "unknown"),
			attribute.String("deployment.environment.name", "development"),
			attribute.String("service.owner.url", "https://github.com/ollygarden-demo/go-gin-realworld")),
		resource.WithFromEnv(),
		resource.WithAttributes(attribute.String("service.name", serviceName)))
	if err != nil {
		return noShutdown, err
	}

	var shutdowns []func(context.Context) error
	shutdown := func(ctx context.Context) error {
		var err error
		for _, stop := range shutdowns {
			err = errors.Join(err, stop(ctx))
		}
		return err
	}
	var tp trace.TracerProvider = noop.NewTracerProvider()
	exporter := os.Getenv("OTEL_TRACES_EXPORTER")
	if exporter == "" {
		exporter = "otlp"
	}
	switch exporter {
	case "otlp":
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return noShutdown, err
		}
		provider := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(exp))
		tp = provider
		shutdowns = append(shutdowns, provider.Shutdown)
	case "none":
		tp = noop.NewTracerProvider()
	default:
		tp = noop.NewTracerProvider()
	}

	exporter = os.Getenv("OTEL_LOGS_EXPORTER")
	if exporter == "" {
		exporter = "otlp"
	}
	switch exporter {
	case "otlp":
		logExp, err := otlploghttp.New(ctx)
		if err != nil {
			return noShutdown, errors.Join(err, shutdown(ctx))
		}
		lp := sdklog.NewLoggerProvider(sdklog.WithResource(res),
			sdklog.WithProcessor(minsev.NewLogProcessor(
				sdklog.NewBatchProcessor(logExp), logapi.SeverityInfo)))
		shutdowns = append(shutdowns, lp.Shutdown)
		Logger = slog.New(fanOut{idHandler{sink},
			otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(lp))})
	default:
		Logger = slog.New(idHandler{sink})
	}
	otel.SetTracerProvider(tp)
	return shutdown, nil
}

type fanOut []slog.Handler

func (f fanOut) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f fanOut) Handle(ctx context.Context, r slog.Record) error {
	var err error
	for _, h := range f {
		if h.Enabled(ctx, r.Level) {
			err = errors.Join(err, h.Handle(ctx, r.Clone()))
		}
	}
	return err
}

func (f fanOut) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(fanOut, len(f))
	for i, h := range f {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (f fanOut) WithGroup(name string) slog.Handler {
	out := make(fanOut, len(f))
	for i, h := range f {
		out[i] = h.WithGroup(name)
	}
	return out
}

type idHandler struct{ slog.Handler }

func (h idHandler) Handle(ctx context.Context, r slog.Record) error {
	r = r.Clone()
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h idHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return idHandler{h.Handler.WithAttrs(attrs)}
}

func (h idHandler) WithGroup(name string) slog.Handler {
	return idHandler{h.Handler.WithGroup(name)}
}

func HTTPFailures() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		defer func() {
			recovered := recover()
			failureType := ""
			if recovered != nil {
				failureType = "panic"
			} else if c.Writer.Status() >= 500 {
				failureType = "http_5xx"
			}
			if failureType != "" {
				span := trace.SpanFromContext(ctx)
				span.SetAttributes(attribute.String("app.http.outcome", "unexpected_failure"), attribute.String("error.type", failureType))
				if recovered != nil {
					span.SetStatus(codes.Error, "")
				}
				Logger.ErrorContext(ctx, "HTTP request failed", "event.name", "http.unexpected_failure", "app.http.outcome", "unexpected_failure", "error.type", failureType)
			}
			if recovered != nil {
				panic(recovered)
			}
		}()
		c.Next()
	}
}
