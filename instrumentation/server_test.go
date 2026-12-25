// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package instrumentation_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AlphaOne1/sonicred/instrumentation"
)

func TestServer(t *testing.T) {
	t.Parallel()

	const (
		pprofWarning = "pprof requested but listen address is not loopback"
		pprofIndex   = "/debug/pprof/"
		metricsPath  = "/metrics"
	)

	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("metrics"))
	})

	tests := []struct {
		name       string
		address    string
		metrics    http.Handler
		pprof      bool
		noLogger   bool
		wantNil    bool
		wantAddr   string
		wantWarn   bool
		wantStatus map[string]int // request path to expected status
	}{
		{name: "nothing enabled", address: "127.0.0.1", wantNil: true},
		{
			name: "metrics only", address: "0.0.0.0", metrics: metrics, wantAddr: "0.0.0.0:9090",
			wantStatus: map[string]int{metricsPath: http.StatusOK, pprofIndex: http.StatusNotFound},
		},
		{
			name: "pprof only", address: "localhost", pprof: true, wantAddr: "localhost:9090",
			wantStatus: map[string]int{
				metricsPath:                   http.StatusNotFound,
				pprofIndex:                    http.StatusOK,
				"/debug/pprof/cmdline":        http.StatusOK,
				"/debug/pprof/goroutine":      http.StatusOK,
				"/debug/pprof/symbol":         http.StatusOK,
				"/debug/pprof/heap?debug=1":   http.StatusOK,
				"/debug/pprof/does-not-exist": http.StatusNotFound,
			},
		},
		{name: "pprof on ipv6 loopback", address: "::1", pprof: true, wantAddr: "[::1]:9090"},
		{name: "pprof on all interfaces", address: "", pprof: true, wantAddr: ":9090", wantWarn: true},
		{name: "pprof on public address", address: "192.0.2.1", pprof: true, wantAddr: "192.0.2.1:9090", wantWarn: true},
		{
			name: "both without logger", address: "127.0.0.1", metrics: metrics, pprof: true, noLogger: true,
			wantAddr:   "127.0.0.1:9090",
			wantStatus: map[string]int{metricsPath: http.StatusOK, pprofIndex: http.StatusOK},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			logs := &bytes.Buffer{}
			var logger *slog.Logger

			if !test.noLogger {
				logger = slog.New(slog.NewTextHandler(logs, nil))
			}

			server, err := instrumentation.Server(test.address, "9090", test.metrics, test.pprof, logger)
			require.NoError(t, err)

			if test.wantNil {
				assert.Nil(t, server)
				return
			}

			require.NotNil(t, server)
			assert.Equal(t, test.wantAddr, server.Addr)
			assert.Positive(t, server.ReadHeaderTimeout, "slowloris protection")
			assert.Equal(t, test.wantWarn, strings.Contains(logs.String(), pprofWarning), logs.String())

			for path, wantStatus := range test.wantStatus {
				rec := httptest.NewRecorder()
				server.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
				assert.Equal(t, wantStatus, rec.Code, path)

				// only reading endpoints are offered
				rec = httptest.NewRecorder()
				server.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
				assert.NotEqual(t, http.StatusOK, rec.Code, "POST %s", path)
			}
		})
	}
}
