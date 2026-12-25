// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"go.opentelemetry.io/otel/trace"
)

var errLogConfig = errors.New("invalid log configuration")

// setupLogging sets the log format and level. It can try to guess in which environment
// SonicRed runs (logStyle "auto"). If its parent seems to not be an init process, then
// text logging is used, otherwise JSON.
func setupLogging(logLevel string, logStyle string) error {
	var parsedLogLevel slog.Level

	if levelErr := (&parsedLogLevel).UnmarshalText([]byte(logLevel)); levelErr != nil {
		return fmt.Errorf("invalid loglevel: %w", levelErr)
	}

	options := slog.HandlerOptions{
		AddSource: func() bool { return parsedLogLevel <= slog.LevelDebug }(),
		Level:     parsedLogLevel,
		ReplaceAttr: func(_ /*groups*/ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				a.Value = slog.StringValue(a.Value.Time().Format("2006-01-02T15:04:05.000000Z07:00"))
			}

			return a
		},
	}

	ppid := os.Getppid()

	switch {
	case (logStyle == "auto" && ppid > 1) || logStyle == "text":
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &options)))
	case logStyle == "auto" || logStyle == "json":
		options.ReplaceAttr = nil
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &options)))
	default:
		return fmt.Errorf("unsupported log style %s: %w", logStyle, errLogConfig)
	}

	return nil
}

// traceAttrs returns the trace ID of the span in ctx as log attribute, so that the log lines of a
// request can be related to each other and to its trace, also if they are not exported via OpenTelemetry.
// Without a valid span, e.g. with telemetry disabled, no attribute is returned.
func traceAttrs(ctx context.Context) []slog.Attr {
	spanContext := trace.SpanContextFromContext(ctx)

	if !spanContext.HasTraceID() {
		return nil
	}

	return []slog.Attr{slog.String("trace_id", spanContext.TraceID().String())}
}

// traceIDField is an access log field containing the trace ID of the request as trace_id.
// Without a valid span, e.g. with telemetry disabled, the field is omitted.
type traceIDField struct{}

// Key returns the key the field is logged with.
func (traceIDField) Key() string {
	return "trace_id"
}

// Group returns the top level as group of the field.
func (traceIDField) Group() []string {
	return nil
}

// Value returns the trace ID of the span in the request context.
func (traceIDField) Value(r *http.Request) (slog.Value, bool) {
	spanContext := trace.SpanContextFromContext(r.Context())

	if !spanContext.HasTraceID() {
		return slog.Value{}, false
	}

	return slog.StringValue(spanContext.TraceID().String()), true
}

// Validate reports the field as valid, as it has no configuration.
func (traceIDField) Validate() bool {
	return true
}
