// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package instrumentation

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	envProtocol     = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envEndpoint     = "OTEL_EXPORTER_OTLP_ENDPOINT"
	invalidProtocol = "invalid"
)

// otelEnv contains all environment variables evaluated by this package, they are reset for each test.
//
//nolint:gochecknoglobals // only used for testing purposes
var otelEnv = []string{
	"OTEL_PROPAGATORS",
	"OTEL_RESOURCE_ATTRIBUTES",
	"OTEL_TRACES_EXPORTER",
	"OTEL_METRICS_EXPORTER",
	"OTEL_LOGS_EXPORTER",
	envProtocol,
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
	"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
	envEndpoint,
}

// setOTelEnv sets the given OpenTelemetry environment variables, all others of otelEnv are emptied.
func setOTelEnv(t *testing.T, env map[string]string) {
	t.Helper()

	for _, key := range otelEnv {
		t.Setenv(key, env[key])
	}
}

// bufferLogger returns a logger writing into the returned buffer.
func bufferLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

// otlpSink starts a server accepting all OTLP/HTTP exports, so that exporters can flush on shutdown.
func otlpSink(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

// TestNewPropagator is not parallel, as it modifies the environment.
func TestNewPropagator(t *testing.T) {
	const baggage = "baggage"

	traceContext := []string{"traceparent", "tracestate"}
	all := []string{"traceparent", "tracestate", baggage}

	tests := []struct {
		env        string
		wantFields []string
		wantWarn   bool
	}{
		{env: "", wantFields: all},
		{env: "tracecontext", wantFields: traceContext},
		{env: baggage, wantFields: []string{baggage}},
		{env: " baggage , tracecontext ", wantFields: all},
		{env: "tracecontext,b3", wantFields: traceContext, wantWarn: true},
		{env: "b3,jaeger", wantFields: all, wantWarn: true},
		{env: OTLPExporterNone, wantFields: []string{}},
		{env: "tracecontext, none", wantFields: []string{}, wantWarn: true},
	}

	for _, test := range tests {
		t.Run(test.env, func(t *testing.T) {
			setOTelEnv(t, map[string]string{"OTEL_PROPAGATORS": test.env})

			logger, logs := bufferLogger()

			assert.ElementsMatch(t, test.wantFields, newPropagator(logger).Fields())
			assert.Equal(t, test.wantWarn, strings.Contains(logs.String(), "level=WARN"), logs.String())
		})
	}
}

// shutdowner is implemented by all exporters and readers.
type shutdowner interface {
	Shutdown(ctx context.Context) error
}

func TestNewExporters(t *testing.T) {
	t.Parallel()

	// creators unify the exporter constructors of the different signals
	creators := map[string]func(ctx context.Context, name, protocol string, log *slog.Logger) (
		shutdowner, http.Handler, error){
		"traces": func(ctx context.Context, name, protocol string, log *slog.Logger) (shutdowner, http.Handler, error) {
			exp, err := newTraceExporter(ctx, name, protocol, log)
			if exp == nil {
				return nil, nil, err
			}

			return exp, nil, err
		},
		"metrics": func(ctx context.Context, name, protocol string, log *slog.Logger) (shutdowner, http.Handler, error) {
			exp, reader, handler, err := newMeterReader(ctx, name, protocol, log)

			switch {
			case exp != nil:
				return exp, handler, err
			case reader != nil:
				return reader, handler, err
			default:
				return nil, handler, err
			}
		},
		"logs": func(ctx context.Context, name, protocol string, log *slog.Logger) (shutdowner, http.Handler, error) {
			exp, err := newLoggerExporter(ctx, name, protocol, log)
			if exp == nil {
				return nil, nil, err
			}

			return exp, nil, err
		},
	}

	tests := []struct {
		name        string
		protocol    string
		onlySignal  string // the exporter is only supported for this signal, empty for all
		wantErr     error
		wantHandler bool
	}{
		{name: OTLPExporterOTLP, protocol: OTLPProtocolGRPC},
		{name: OTLPExporterOTLP, protocol: OTLPProtocolHTTP},
		{name: OTLPExporterOTLP, protocol: "", wantErr: ErrUnsupportedOTLPProtocol},
		{name: OTLPExporterOTLP, protocol: "http/protobuf", wantErr: ErrUnsupportedOTLPProtocol},
		{name: OTLPExporterConsole},
		{name: OTLPExporterPrometheus, onlySignal: "metrics", wantHandler: true},
		{name: "zipkin", onlySignal: "none"},
	}

	for signal, create := range creators {
		for _, test := range tests {
			t.Run(signal+"-"+test.name+"-"+test.protocol, func(t *testing.T) {
				t.Parallel()

				logger, logs := bufferLogger()
				exp, handler, err := create(t.Context(), test.name, test.protocol, logger)

				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
					assert.Nil(t, exp)

					return
				}

				require.NoError(t, err)

				supported := test.onlySignal == "" || test.onlySignal == signal

				assert.Equal(t, supported, exp != nil, "exporter created")
				assert.Equal(t, !supported, strings.Contains(logs.String(), "unsupported"), logs.String())
				assert.Equal(t, test.wantHandler && supported, handler != nil, "metric handler")

				if exp != nil {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()

					require.NoError(t, exp.Shutdown(ctx))
				}
			})
		}
	}
}

// TestNewProviders is not parallel, as it modifies the environment.
func TestNewProviders(t *testing.T) {
	// providers unify the provider constructors of the different signals
	providers := map[string]func(ctx context.Context, log *slog.Logger) (shutdowner, error){
		"TRACES": func(ctx context.Context, log *slog.Logger) (shutdowner, error) {
			p, err := newTracerProvider(ctx, nil, log)
			if p == nil {
				return nil, err
			}

			return p, err
		},
		"METRICS": func(ctx context.Context, log *slog.Logger) (shutdowner, error) {
			p, _, err := newMeterProvider(ctx, nil, log)
			if p == nil {
				return nil, err
			}

			return p, err
		},
		"LOGS": func(ctx context.Context, log *slog.Logger) (shutdowner, error) {
			p, err := newLoggerProvider(ctx, nil, log)
			if p == nil {
				return nil, err
			}

			return p, err
		},
	}

	tests := []struct {
		name           string
		exporters      string
		protocol       string
		signalProtocol string
		wantProvider   bool
		wantErr        error
		wantWarn       bool
	}{
		{name: "not set"},
		{name: "none", exporters: OTLPExporterNone},
		{name: "otlp", exporters: OTLPExporterOTLP, protocol: OTLPProtocolHTTP, wantProvider: true},
		{name: "otlp without protocol", exporters: OTLPExporterOTLP, wantErr: ErrUnsupportedOTLPProtocol},
		{
			name: "signal protocol overrides", exporters: OTLPExporterOTLP,
			protocol: invalidProtocol, signalProtocol: OTLPProtocolHTTP, wantProvider: true,
		},
		{
			name: "invalid signal protocol", exporters: OTLPExporterOTLP,
			protocol: OTLPProtocolHTTP, signalProtocol: invalidProtocol, wantErr: ErrUnsupportedOTLPProtocol,
		},
		{name: "unsupported exporter", exporters: "zipkin", wantProvider: true, wantWarn: true},
		{
			name: "multiple exporters", exporters: "otlp, zipkin", protocol: OTLPProtocolHTTP,
			wantProvider: true, wantWarn: true,
		},
	}

	for signal, newProvider := range providers {
		for _, test := range tests {
			t.Run(signal+"-"+test.name, func(t *testing.T) {
				setOTelEnv(t, map[string]string{
					"OTEL_" + signal + "_EXPORTER":               test.exporters,
					envProtocol:                                  test.protocol,
					"OTEL_EXPORTER_OTLP_" + signal + "_PROTOCOL": test.signalProtocol,
					envEndpoint:                                  otlpSink(t),
				})

				logger, logs := bufferLogger()
				provider, err := newProvider(t.Context(), logger)

				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
					assert.Nil(t, provider)

					return
				}

				require.NoError(t, err)
				assert.Equal(t, test.wantProvider, provider != nil, "provider created")
				assert.Equal(t, test.wantWarn, strings.Contains(logs.String(), "unsupported"), logs.String())

				if provider != nil {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()

					require.NoError(t, provider.Shutdown(ctx))
				}
			})
		}
	}
}

// TestSetupOTelSDK is not parallel, as it modifies the environment and the global OpenTelemetry providers.
func TestSetupOTelSDK(t *testing.T) {
	allSignals := map[string]string{
		"OTEL_TRACES_EXPORTER":  OTLPExporterOTLP,
		"OTEL_METRICS_EXPORTER": OTLPExporterPrometheus,
		"OTEL_LOGS_EXPORTER":    OTLPExporterOTLP,
		envProtocol:             OTLPProtocolHTTP,
	}

	// with replaces single values of allSignals, given as key-value pairs
	with := func(keyValues ...string) map[string]string {
		env := maps.Clone(allSignals)

		for i := 0; i+1 < len(keyValues); i += 2 {
			env[keyValues[i]] = keyValues[i+1]
		}

		return env
	}

	tests := []struct {
		name        string
		env         map[string]string
		deadline    time.Duration // deadline of the setup context, none if zero
		wantErr     error         // nil checks only that there is an error, if wantFail is set
		wantFail    bool
		wantHandler bool
		wantLogger  bool
	}{
		{name: "nothing enabled"},
		{name: "all signals", env: allSignals, wantHandler: true, wantLogger: true},
		{name: "invalid trace protocol", env: with("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", invalidProtocol),
			wantErr: ErrUnsupportedOTLPProtocol, wantFail: true},
		{name: "protocol irrelevant for prometheus", env: with("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", invalidProtocol),
			wantHandler: true, wantLogger: true},
		{name: "invalid metric protocol", env: with("OTEL_METRICS_EXPORTER", OTLPExporterOTLP,
			"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", invalidProtocol),
			wantErr: ErrUnsupportedOTLPProtocol, wantFail: true},
		{name: "otlp metrics without handler", env: with("OTEL_METRICS_EXPORTER", OTLPExporterOTLP),
			wantLogger: true},
		{name: "invalid log protocol", env: with("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", invalidProtocol),
			wantErr: ErrUnsupportedOTLPProtocol, wantFail: true},
		{name: "invalid log protocol with short deadline", env: with("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", invalidProtocol),
			deadline: time.Second, wantErr: ErrUnsupportedOTLPProtocol, wantFail: true},
		{name: "invalid resource attributes", env: map[string]string{"OTEL_RESOURCE_ATTRIBUTES": invalidProtocol},
			wantFail: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := map[string]string{envEndpoint: otlpSink(t)}

			maps.Copy(env, test.env)

			setOTelEnv(t, env)

			ctx := t.Context()

			if test.deadline > 0 {
				var cancel context.CancelFunc

				ctx, cancel = context.WithTimeout(ctx, test.deadline)
				defer cancel()
			}

			shutdown, handler, logger, err := SetupOTelSDK(ctx, "sonicred-test", "v0.0.0", nil)
			require.NotNil(t, shutdown, "shutdown must always be callable")

			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
				defer cancel()

				assert.NoError(t, shutdown(ctx))
			})

			if test.wantFail {
				require.Error(t, err)

				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
				}

				assert.Nil(t, handler)
				assert.Nil(t, logger)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.wantLogger, logger != nil, "logger")
			require.Equal(t, test.wantHandler, handler != nil, "metric handler")

			if handler != nil {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Contains(t, rec.Body.String(), `service_name="sonicred-test"`)
				assert.Contains(t, rec.Body.String(), "go_goroutine", "runtime metrics")
			}
		})
	}
}
