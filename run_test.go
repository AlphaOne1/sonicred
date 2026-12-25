// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"flag"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AlphaOne1/sonicred/instrumentation"
)

// runTimeout limits the waiting for run to start or to return.
const runTimeout = 10 * time.Second

// strings used in multiple tests.
const (
	envMetricsExporter = "OTEL_METRICS_EXPORTER"
	envLogsExporter    = "OTEL_LOGS_EXPORTER"
	envOTLPProtocol    = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envOTLPEndpoint    = "OTEL_EXPORTER_OTLP_ENDPOINT"
	invalidEndpoint    = "http://otel\x00"
	exampleDomain      = "example.com"
	localAddress       = "127.0.0.1"
	logStyleJSON       = "json"
	noTelemetry        = "-telemetry=false"
	argRoot            = "-root"
	argPort            = "-port"
	noExist            = "/noexist"
	testRoot           = "testroot"
)

// otelTestEnv contains the environment variables evaluated or set by the telemetry setup. They are reset for the
// tests, also to restore the variables set by setupTelemetryEnvVars afterward.
//
//nolint:gochecknoglobals // only used for testing purposes
var otelTestEnv = []string{
	"OTEL_TRACES_EXPORTER",
	envMetricsExporter,
	envLogsExporter,
	envOTLPProtocol,
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_COMPRESSION",
	envOTLPEndpoint,
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	"OTEL_PROPAGATORS",
	"OTEL_RESOURCE_ATTRIBUTES",
}

// setTelemetryEnv sets the given telemetry environment variables, all others of otelTestEnv are emptied.
func setTelemetryEnv(t *testing.T, env map[string]string) {
	t.Helper()

	for _, key := range otelTestEnv {
		t.Setenv(key, env[key])
	}
}

// keepDefaultLogger restores the default logger after the test. Also the output of the log package is restored, as
// slog.SetDefault redirects it, but does not restore it when setting the initial default logger again.
func keepDefaultLogger(t *testing.T) {
	t.Helper()

	previous, previousOutput := slog.Default(), log.Writer()

	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(previousOutput)
	})
}

// freePort returns a local port that was free a moment ago.
func freePort(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", localAddress+":0")
	require.NoError(t, err)

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	return port
}

// otlpTestSink starts a server accepting all OTLP/HTTP exports.
func otlpTestSink(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

// startRun starts run with the given command line arguments and returns the channel receiving its exit code.
func startRun(ctx context.Context, t *testing.T, args ...string) <-chan int {
	t.Helper()
	keepDefaultLogger(t)

	previousArgs, previousFlags := os.Args, flag.CommandLine

	t.Cleanup(func() { os.Args, flag.CommandLine = previousArgs, previousFlags })

	os.Args = append([]string{"sonicred"}, args...)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

	result := make(chan int, 1)

	go func() { result <- run(ctx) }()

	return result
}

// waitRun waits for the exit code of run.
func waitRun(t *testing.T, result <-chan int) int {
	t.Helper()

	select {
	case code := <-result:
		return code
	case <-time.After(runTimeout):
		require.FailNow(t, "run did not return")
	}

	return -1
}

// TestRunFailures is not parallel, as it modifies the command line, the environment and the default logger.
func TestRunFailures(t *testing.T) {
	cert, key := generateCertAndKey()

	t.Cleanup(func() {
		_ = os.Remove(cert)
		_ = os.Remove(key)
	})

	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", localAddress+":0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = occupied.Close() })

	_, occupiedPort, err := net.SplitHostPort(occupied.Addr().String())
	require.NoError(t, err)

	invalidProtocol := map[string]string{
		"OTEL_TRACES_EXPORTER":               instrumentation.OTLPExporterOTLP,
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "invalid",
	}

	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
	}{
		{name: "version", args: []string{"-version"}, wantCode: 0},
		{name: "empty root", args: []string{argRoot, ""}, wantCode: 1},
		{name: "invalid trusted proxy", args: []string{"-trustedproxy", "proxy"}, wantCode: 1},
		{name: "invalid log level", args: []string{"-log", "verbose"}, wantCode: 1},
		{name: "invalid trace endpoint", args: []string{"-trace-endpoint", invalidEndpoint}, wantCode: 1},
		{name: "invalid telemetry configuration", env: invalidProtocol, wantCode: 1},
		{name: "certificate cache in root", args: []string{"-acmedomain", exampleDomain, "-certcache", "testroot/cache"},
			wantCode: 1},
		{name: "certificate without key", args: []string{"-tlscert", cert}, wantCode: 1},
		{name: "port in use", args: []string{argPort, occupiedPort}, wantCode: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setTelemetryEnv(t, test.env)

			// the defaults are replaced by the arguments of the test, as the later flags take precedence
			args := append([]string{
				argRoot, testRoot, "-address", localAddress, argPort, freePort(t),
				"-iaddress", localAddress, "-iport", freePort(t),
			}, test.args...)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			result := startRun(ctx, t, args...)

			assert.Equal(t, test.wantCode, waitRun(t, result))
		})
	}

	assert.NoDirExists(t, "testroot/cache", "certificate cache must not be created inside of the root")
}

// TestRunServes is not parallel, as it modifies the command line, the environment and the default logger.
func TestRunServes(t *testing.T) {
	allSignals := map[string]string{
		envMetricsExporter: instrumentation.OTLPExporterPrometheus,
		envLogsExporter:    instrumentation.OTLPExporterOTLP,
		envOTLPProtocol:    instrumentation.OTLPProtocolHTTP,
	}

	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantStatus map[string]int // request path to expected status, paths starting with :i on the instrumentation
	}{
		{
			name: "telemetry disabled",
			args: []string{noTelemetry},
			wantStatus: map[string]int{
				index:          http.StatusOK,
				":i/metrics":   0, // instrumentation server not started
				"/missing.txt": http.StatusNotFound,
			},
		},
		{
			name: "telemetry with metrics, logs and pprof",
			args: []string{"-pprof", "-header", "X-Test: value"},
			env:  allSignals,
			wantStatus: map[string]int{
				index:             http.StatusOK,
				":i/metrics":      http.StatusOK,
				":i/debug/pprof/": http.StatusOK,
			},
		},
		{
			name: "base path",
			args: []string{"-base", "/files/", noTelemetry},
			wantStatus: map[string]int{
				"/files/index.html": http.StatusOK,
				index:               http.StatusNotFound,
			},
		},
		{
			name: "base path of a single file",
			args: []string{"-base", "/spa.html", noTelemetry},
			wantStatus: map[string]int{
				"/spa.html": http.StatusOK,
				index:       http.StatusNotFound,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := map[string]string{envOTLPEndpoint: otlpTestSink(t)}

			maps.Copy(env, test.env)

			setTelemetryEnv(t, env)

			port, iport := freePort(t), freePort(t)
			base := "http://127.0.0.1:" + port
			ibase := "http://127.0.0.1:" + iport

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			result := startRun(ctx, t, append([]string{
				argRoot, testRoot, "-address", localAddress, argPort, port,
				"-iaddress", localAddress, "-iport", iport, "-logstyle", logStyleJSON,
			}, test.args...)...)

			// get returns the status code of the response, 0 if the server could not be reached
			get := func(url string) int {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
				require.NoError(t, err)

				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return 0
				}

				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()

				return resp.StatusCode
			}

			require.Eventually(t, func() bool { return get(base+"/") != 0 }, runTimeout, 10*time.Millisecond,
				"server did not start")

			for path, wantStatus := range test.wantStatus {
				url := base + path

				if instrumentationPath, found := strings.CutPrefix(path, ":i"); found {
					url = ibase + instrumentationPath
				}

				assert.Equal(t, wantStatus, get(url), path)
			}

			cancel()
			assert.Equal(t, 0, waitRun(t, result), "graceful shutdown")
		})
	}
}

func TestGenerateFileHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		telemetry bool
		root      string
		wantErr   bool
	}{
		{name: "plain", root: testRoot},
		{name: "telemetry", telemetry: true, root: testRoot},
		{name: "missing root", root: "/noentry", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			handler, cleanup, err := generateFileHandler(
				test.telemetry, "/", test.root, true, nil, nil, nil, nil)
			require.NotNil(t, cleanup, "cleanup must always be callable")

			t.Cleanup(cleanup)

			if test.wantErr {
				require.Error(t, err)
				assert.Nil(t, handler)

				return
			}

			require.NoError(t, err)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/spa.html", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.True(t, strings.HasPrefix(rec.Header().Get("Server"), ServerName), "server header")
		})
	}
}

// TestSetupInstrumentation is not parallel, as it modifies the environment and the default logger.
func TestSetupInstrumentation(t *testing.T) {
	tests := []struct {
		name          string
		traceEndpoint string
		env           map[string]string
		wantErr       bool
		wantHandler   bool
		wantOTelLog   bool // logs are additionally sent to OpenTelemetry
	}{
		{name: "nothing enabled"},
		{
			name: "metrics", env: map[string]string{envMetricsExporter: instrumentation.OTLPExporterPrometheus},
			wantHandler: true,
		},
		{
			name: "logs",
			env: map[string]string{
				envLogsExporter: instrumentation.OTLPExporterOTLP, envOTLPProtocol: instrumentation.OTLPProtocolHTTP,
			},
			wantOTelLog: true,
		},
		{name: "deprecated trace endpoint", traceEndpoint: "http://127.0.0.1:1"},
		{name: "invalid trace endpoint", traceEndpoint: invalidEndpoint, wantErr: true},
		{name: "invalid protocol", env: map[string]string{envLogsExporter: instrumentation.OTLPExporterOTLP}, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := map[string]string{envOTLPEndpoint: otlpTestSink(t)}

			maps.Copy(env, test.env)

			setTelemetryEnv(t, env)
			keepDefaultLogger(t)

			// as in run, setupLogging is done before, the initial default logger cannot be combined with others, as it
			// writes using the log package, that is redirected to the combined logger then
			slog.SetDefault(slog.New(slog.DiscardHandler))

			previous := slog.Default()

			// an empty protocol stays empty, as setupTelemetryEnvVars replaces it with the default otherwise
			if _, given := test.env[envOTLPProtocol]; !given && test.wantErr {
				t.Setenv(envOTLPProtocol, "invalid")
			}

			handler, cleanup, err := setupInstrumentation(t.Context(), ServerConfig{TraceEndpoint: test.traceEndpoint})

			if test.wantErr {
				require.Error(t, err)
				assert.Nil(t, cleanup)
				assert.Same(t, previous, slog.Default(), "logger must not be changed on error")

				return
			}

			require.NoError(t, err)
			require.NotNil(t, cleanup)

			t.Cleanup(func() { cleanup(context.WithoutCancel(t.Context())) })

			assert.Equal(t, test.wantHandler, handler != nil, "metric handler")

			if test.wantOTelLog {
				assert.IsType(t, &slog.MultiHandler{}, slog.Default().Handler())
			} else {
				assert.Same(t, previous, slog.Default())
			}
		})
	}
}
