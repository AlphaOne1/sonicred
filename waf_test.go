// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otel/trace"
)

const testWAFRules = `
SecRuleEngine On
SecRule ARGS:attack "@streq 1" "id:1001,phase:1,deny,status:403,log,msg:'attack detected'"
SecRule ARGS:quiet "@streq 1" "id:1002,phase:1,deny,status:406,nolog"
SecRule ARGS:suspicious "@streq 1" "id:1003,phase:1,pass,log,msg:'suspicious'"
SecRule ARGS:multi "@streq 1" "id:1004,phase:1,pass,log,msg:'first'"
SecRule ARGS:multi "@streq 1" "id:1005,phase:1,deny,status:403,log,msg:'second'"
SecRule RESPONSE_HEADERS:X-Leak "@streq secret" "id:1006,phase:3,deny,status:403,log,msg:'leak'"
`

// captureLogs replaces the default logger with a JSON logger writing into the returned buffer.
// Tests using it must not run in parallel.
func captureLogs(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()

	buf := &bytes.Buffer{}
	previous := slog.Default()

	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return buf
}

// logEntries parses the JSON log lines with the given message.
func logEntries(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()

	var result []map[string]any

	for line := range strings.Lines(buf.String()) {
		entry := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(line), &entry))

		if entry["msg"] == msg {
			result = append(result, entry)
		}
	}

	return result
}

// testTraceID is the trace ID of the span context returned by traceContext.
const testTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

// traceContext returns a context containing a span context with the trace ID testTraceID.
func traceContext(t *testing.T) context.Context {
	t.Helper()

	traceID, err := trace.TraceIDFromHex(testTraceID)
	require.NoError(t, err)

	return trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
	}))
}

// rule returns a rule entry of the rejection log as it is parsed from JSON.
func rule(id float64, message string) map[string]any {
	return map[string]any{"id": id, "message": message}
}

func testWAFHandler(t *testing.T, trustedProxies []netip.Prefix) http.Handler {
	t.Helper()

	rulesFile := filepath.Join(t.TempDir(), "rules.conf")
	require.NoError(t, os.WriteFile(rulesFile, []byte(testWAFRules), 0o600))

	mw, err := wafMiddleware([]string{rulesFile}, trustedProxies)
	require.NoError(t, err)

	return mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("leak") == "1" {
			w.Header().Set("X-Leak", "secret")
		}

		if r.URL.Query().Get("missing") == "1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		_, _ = w.Write([]byte("ok"))
	}))
}

func TestWAFRejectionLogging(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		status   int
		rejected bool
		rules    []any
	}{
		{name: "clean", query: "", status: http.StatusOK},
		{name: "not found is no rejection", query: "missing=1", status: http.StatusNotFound},
		{name: "match without rejection", query: "suspicious=1", status: http.StatusOK},
		{
			name: "request phase", query: "attack=1", status: http.StatusForbidden, rejected: true,
			rules: []any{rule(1001, "attack detected")},
		},
		{name: "nolog rule", query: "quiet=1", status: http.StatusNotAcceptable, rejected: true},
		{
			name: "multiple rules", query: "multi=1", status: http.StatusForbidden, rejected: true,
			rules: []any{rule(1004, "first"), rule(1005, "second")},
		},
		{
			name: "response phase", query: "leak=1", status: http.StatusForbidden, rejected: true,
			rules: []any{rule(1006, "leak")},
		},
	}

	handler := testWAFHandler(t, nil)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t, slog.LevelInfo)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/file?"+test.query, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, test.status, rec.Code)

			entries := logEntries(t, logs, "waf rejected request")

			if !test.rejected {
				assert.Empty(t, entries)
				return
			}

			require.Len(t, entries, 1)
			entry := entries[0]

			assert.Equal(t, "WARN", entry["level"])
			assert.InDelta(t, float64(test.status), entry["status"], 0)
			assert.Equal(t, http.MethodGet, entry["method"])
			assert.Equal(t, "/file", entry["path"])
			assert.Equal(t, req.RemoteAddr, entry["client"])
			assert.NotContains(t, entry, "client_ip")
			assert.NotContains(t, entry, "trace_id")

			if test.rules == nil {
				assert.NotContains(t, entry, "rules")
				return
			}

			assert.Equal(t, test.rules, entry["rules"])
		})
	}
}

func TestWAFRejectionClientIP(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	handler := testWAFHandler(t, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?attack=1", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	entries := logEntries(t, logs, "waf rejected request")
	require.Len(t, entries, 1)
	assert.Equal(t, "192.0.2.10:1234", entries[0]["client"])
	assert.Equal(t, "203.0.113.7", entries[0]["client_ip"])
}

func TestWAFRuleMatchDebugLogging(t *testing.T) {
	logs := captureLogs(t, slog.LevelDebug)
	handler := testWAFHandler(t, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/file?suspicious=1", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	entries := logEntries(t, logs, "waf rule matched")
	require.Len(t, entries, 1)
	assert.Equal(t, "DEBUG", entries[0]["level"])
	assert.Equal(t, req.RemoteAddr, entries[0]["client"])
	assert.Equal(t, http.MethodGet, entries[0]["method"])
	assert.Equal(t, "/file", entries[0]["path"])
	assert.NotContains(t, entries[0], "client_ip")
	assert.NotContains(t, entries[0], "trace_id")
	assert.InDelta(t, 1003.0, entries[0]["rule_id"], 0)
	assert.Equal(t, "suspicious", entries[0]["message"])
}

func TestParseTrustedProxies(t *testing.T) {
	t.Parallel()

	got, err := parseTrustedProxies([]string{
		"10.0.0.0/8", "192.168.1.7/16", "203.0.113.1", "2001:db8::1", "2001:db8::/32",
	})
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("203.0.113.1/32"),
		netip.MustParsePrefix("2001:db8::1/128"),
		netip.MustParsePrefix("2001:db8::/32"),
	}, got)

	got, err = parseTrustedProxies(nil)
	require.NoError(t, err)
	assert.Empty(t, got)

	for _, invalid := range []string{"", "example.org", "10.0.0.0/33", "10.0.0.256"} {
		_, err = parseTrustedProxies([]string{invalid})
		require.ErrorIs(t, err, ErrInvalidTrustedProxy, invalid)
	}
}

func TestAccessLogClientIP(t *testing.T) {
	tests := []struct {
		name           string
		trustedProxies []netip.Prefix
		traced         bool
		clientIP       any
		traceID        any
	}{
		{name: "without trusted proxies"},
		{
			name:           "with trusted proxies",
			trustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
			clientIP:       "203.0.113.7",
		},
		{name: "with trace", traced: true, traceID: testTraceID},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t, slog.LevelInfo)

			handler, cleanup, err := generateFileHandler(false, "/", "testroot/", true, nil, nil, nil,
				test.trustedProxies)
			require.NoError(t, err)
			t.Cleanup(cleanup)

			ctx := t.Context()

			if test.traced {
				ctx = traceContext(t)
			}

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/index.html", nil)
			req.RemoteAddr = "192.0.2.10:1234"
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			handler.ServeHTTP(httptest.NewRecorder(), req)

			entries := logEntries(t, logs, "access")
			require.Len(t, entries, 1)
			assert.Equal(t, "192.0.2.10:1234", entries[0]["client"])
			assert.Equal(t, "/index.html", entries[0]["path"])
			assert.Equal(t, test.clientIP, entries[0]["client_ip"])
			assert.Equal(t, test.traceID, entries[0]["trace_id"])
		})
	}
}

func TestWAFTraceID(t *testing.T) {
	logs := captureLogs(t, slog.LevelDebug)
	handler := testWAFHandler(t, nil)

	req := httptest.NewRequestWithContext(traceContext(t), http.MethodGet, "/?multi=1", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	matched := logEntries(t, logs, "waf rule matched")
	require.Len(t, matched, 2)

	rejected := logEntries(t, logs, "waf rejected request")
	require.Len(t, rejected, 1)

	for _, entry := range append(matched, rejected...) {
		assert.Equal(t, testTraceID, entry["trace_id"])
	}
}
