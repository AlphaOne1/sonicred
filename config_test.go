// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AlphaOne1/sonicred/instrumentation"
)

func TestCheckConfigConsistency(t *testing.T) {
	t.Parallel()

	const (
		root    = "/www"
		otelURL = "http://otel"
	)

	tests := []struct {
		name     string
		config   ServerConfig
		wantErrs []error
	}{
		{name: "valid", config: ServerConfig{RootPath: root, BasePath: "/"}},
		{name: "valid base path", config: ServerConfig{RootPath: root, BasePath: "/files/"}},
		{
			name:   "trace endpoint with telemetry",
			config: ServerConfig{RootPath: root, BasePath: "/", EnableTelemetry: true, TraceEndpoint: otelURL},
		},
		{name: "empty root", config: ServerConfig{BasePath: "/"}, wantErrs: []error{ErrEmptyRootPath}},
		{
			name:     "relative base",
			config:   ServerConfig{RootPath: root, BasePath: "files/"},
			wantErrs: []error{ErrInvalidBasePath},
		},
		{name: "empty base", config: ServerConfig{RootPath: root}, wantErrs: []error{ErrInvalidBasePath}},
		{
			name:     "trace endpoint without telemetry",
			config:   ServerConfig{RootPath: root, BasePath: "/", TraceEndpoint: otelURL},
			wantErrs: []error{ErrInconsistentTraceParameters},
		},
		{
			name:     "all errors",
			config:   ServerConfig{TraceEndpoint: otelURL},
			wantErrs: []error{ErrEmptyRootPath, ErrInvalidBasePath, ErrInconsistentTraceParameters},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := checkConfigConsistency(test.config)

			if test.wantErrs == nil {
				require.NoError(t, err)
				return
			}

			for _, wantErr := range test.wantErrs {
				require.ErrorIs(t, err, wantErr)
			}
		})
	}
}

// envUnset marks environment variables that are expected to be not set.
const envUnset = "<unset>"

// TestSetupTelemetryEnvVars is not parallel, as it modifies the environment and the default logger.
func TestSetupTelemetryEnvVars(t *testing.T) {
	const (
		compression = "OTEL_EXPORTER_OTLP_COMPRESSION"
		protocol    = "OTEL_EXPORTER_OTLP_PROTOCOL"
		endpoint    = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
		exporter    = "OTEL_TRACES_EXPORTER"

		deprecatedMsg = "trace-endpoint parameter is deprecated, " +
			"please use environment variable OTEL_EXPORTER_OTLP_TRACES_ENDPOINT instead"
		differsMsg = "deprecated trace-endpoint parameter is set, " +
			"differs from OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, and takes precedence"
	)

	const (
		otelEndpoint = "http://otel:4318"
		otlp         = "otlp"
	)

	tests := []struct {
		name           string
		env            map[string]string // variables not given are unset
		traceEndpoint  string
		want           map[string]string
		wantDeprecated bool
		wantDiffers    bool
		wantErr        bool
	}{
		{
			name: "defaults",
			want: map[string]string{
				compression: "gzip", protocol: instrumentation.OTLPProtocolHTTP, endpoint: envUnset, exporter: envUnset,
			},
		},
		{
			name: "user settings kept",
			env:  map[string]string{compression: "none", protocol: "grpc"},
			want: map[string]string{compression: "none", protocol: "grpc"},
		},
		{
			name: "blank settings replaced",
			env:  map[string]string{compression: " ", protocol: ""},
			want: map[string]string{compression: "gzip", protocol: "http"},
		},
		{
			name:           "deprecated endpoint",
			traceEndpoint:  otelEndpoint,
			want:           map[string]string{endpoint: otelEndpoint, exporter: otlp},
			wantDeprecated: true,
		},
		{
			name:           "deprecated endpoint equal to environment",
			env:            map[string]string{endpoint: otelEndpoint},
			traceEndpoint:  otelEndpoint,
			want:           map[string]string{endpoint: otelEndpoint, exporter: otlp},
			wantDeprecated: true,
		},
		{
			name:           "deprecated endpoint takes precedence",
			env:            map[string]string{endpoint: "http://other:4318"},
			traceEndpoint:  otelEndpoint,
			want:           map[string]string{endpoint: otelEndpoint, exporter: otlp},
			wantDeprecated: true,
			wantDiffers:    true,
		},
		{
			name:           "user exporter kept",
			env:            map[string]string{exporter: "console"},
			traceEndpoint:  otelEndpoint,
			want:           map[string]string{exporter: "console"},
			wantDeprecated: true,
		},
		{name: "invalid endpoint", traceEndpoint: invalidEndpoint, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, key := range []string{compression, protocol, endpoint, exporter} {
				t.Setenv(key, "") // restores the variable after the test

				if value, given := test.env[key]; given {
					t.Setenv(key, value)
				} else {
					require.NoError(t, os.Unsetenv(key))
				}
			}

			logs := captureLogs(t, 0)
			err := setupTelemetryEnvVars(test.traceEndpoint)

			if test.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			for key, want := range test.want {
				value, isSet := os.LookupEnv(key)

				if want == envUnset {
					assert.False(t, isSet, "%s should not be set, but is %q", key, value)
				} else {
					assert.Equal(t, want, value, key)
				}
			}

			assert.Equal(t, test.wantDeprecated, len(logEntries(t, logs, deprecatedMsg)) > 0, "deprecation warning")
			assert.Equal(t, test.wantDiffers, len(logEntries(t, logs, differsMsg)) > 0, "differs warning")
		})
	}
}
