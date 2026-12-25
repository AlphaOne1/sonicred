// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"

	"github.com/AlphaOne1/midgard/helper"

	"github.com/corazawaf/coraza/v3"
	corhttp "github.com/corazawaf/coraza/v3/http"
	"github.com/corazawaf/coraza/v3/types"
)

// wafStateKey is the context key under which the per-request WAF state is stored.
type wafStateKey struct{}

// wafState collects what happens to a single request inside the WAF.
type wafState struct {
	mu        sync.Mutex
	request   []slog.Attr         // attributes describing the request in the log
	matches   []types.MatchedRule // rules matched by the WAF that are marked for logging
	reached   bool                // the request passed the WAF and reached the next handler
	appStatus int                 // status code written by the next handler
}

// addMatch records a matched rule.
func (s *wafState) addMatch(rule types.MatchedRule) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.matches = append(s.matches, rule)
}

// statusRecorder records the first status code written to the wrapped response writer.
type statusRecorder struct {
	http.ResponseWriter

	status *int
}

// newStatusRecorder wraps w and records the first status code written into status.
func newStatusRecorder(w http.ResponseWriter, status *int) *statusRecorder {
	return &statusRecorder{ResponseWriter: w, status: status}
}

// WriteHeader records the status code and passes it on.
func (s *statusRecorder) WriteHeader(code int) {
	s.record(code)
	s.ResponseWriter.WriteHeader(code)
}

// Write records the implicit status code 200 and passes the data on.
func (s *statusRecorder) Write(b []byte) (int, error) {
	s.record(http.StatusOK)

	n, err := s.ResponseWriter.Write(b)

	if err != nil {
		return n, fmt.Errorf("could not write response: %w", err)
	}

	return n, nil
}

// ReadFrom records the implicit status code 200 and copies the data from src. It allows the wrapped
// response writer to use its own ReadFrom, e.g. sendfile for files of the http.FileServer.
func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	s.record(http.StatusOK)

	n, err := io.Copy(s.ResponseWriter, src)

	if err != nil {
		return n, fmt.Errorf("could not write response: %w", err)
	}

	return n, nil
}

// Flush flushes the wrapped response writer, if it supports flushing.
func (s *statusRecorder) Flush() {
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

// Unwrap returns the wrapped response writer, for use by [http.ResponseController].
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// record stores code, if no status code was recorded before.
func (s *statusRecorder) record(code int) {
	if *s.status == 0 {
		*s.status = code
	}
}

// wafRequestAttrs returns the attributes describing the request in the WAF log messages:
// client, client IP behind the trusted proxies (if configured), method and path.
func wafRequestAttrs(r *http.Request, trustedProxies []netip.Prefix) []slog.Attr {
	attrs := []slog.Attr{slog.String("client", r.RemoteAddr)}

	if len(trustedProxies) > 0 {
		if clientIP, ok := helper.ClientIP(r, trustedProxies); ok {
			attrs = append(attrs, slog.String("client_ip", clientIP.String()))
		}
	}

	return append(attrs,
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path))
}

// collectWAFMatch is the error callback of the WAF. It logs the matched rule on debug level
// and stores it in the state of its request, so that a rejection can be logged with the matched rules.
func collectWAFMatch(rule types.MatchedRule) {
	ctx := context.Background()

	if ctxRule, ok := rule.(interface{ Context() context.Context }); ok && ctxRule.Context() != nil {
		ctx = ctxRule.Context()
	}

	state, hasState := ctx.Value(wafStateKey{}).(*wafState)
	attrs := traceAttrs(ctx)

	if hasState {
		attrs = append(attrs, state.request...)
	} else {
		attrs = append(attrs,
			slog.String("client", rule.ClientIPAddress()),
			slog.String("uri", rule.URI()))
	}

	slog.LogAttrs(ctx, slog.LevelDebug, "waf rule matched", append(attrs,
		slog.Int("rule_id", rule.Rule().ID()),
		slog.String("message", rule.Message()),
		slog.String("data", rule.Data()))...)

	if hasState {
		state.addMatch(rule)
	}
}

// isWAFRejection decides, whether the WAF rejected the request. The WAF rejected it, if it
// did not pass it on to the next handler, or if it replaced the status code of the next
// handler while inspecting the response. A request that did not pass the WAF with status 500
// and without matched rules is a processing error, not a rejection.
func isWAFRejection(state *wafState, status int) bool {
	if !state.reached {
		return status != http.StatusInternalServerError || len(state.matches) > 0
	}

	return state.appStatus != 0 && status != 0 && status != state.appStatus
}

// wafRuleInfo describes a rule matched by the WAF in the rejection log.
type wafRuleInfo struct {
	ID      int    `json:"id"`
	Message string `json:"message"`
}

// logWAFRejection logs a request rejected by the WAF, together with the rules it matched.
// Only rules marked for logging are listed; the rule causing the rejection is not necessarily
// among them, e.g. if it is marked with nolog.
func logWAFRejection(r *http.Request, state *wafState, status int) {
	attrs := append(traceAttrs(r.Context()), slog.Int("status", status))
	attrs = append(attrs, state.request...)

	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.matches) > 0 {
		rules := make([]wafRuleInfo, 0, len(state.matches))

		for _, match := range state.matches {
			rules = append(rules, wafRuleInfo{ID: match.Rule().ID(), Message: match.Message()})
		}

		attrs = append(attrs, slog.Any("rules", rules))
	}

	slog.LogAttrs(r.Context(), slog.LevelWarn, "waf rejected request", attrs...)
}

// wafMiddleware generates the web application firewall middleware. Requests rejected by the WAF
// are logged, including the client IP behind the given trusted proxies.
func wafMiddleware(configs []string, trustedProxies []netip.Prefix) (func(http.Handler) http.Handler, error) {
	wafConfig := coraza.NewWAFConfig().WithErrorCallback(collectWAFMatch)

	for _, config := range configs {
		slog.Info("adding waf configuration", slog.String("config", config))
		wafConfig = wafConfig.WithDirectivesFromFile(config)
	}

	// First, we initialize our waf and our seclang parser
	waf, wafErr := coraza.NewWAF(wafConfig)

	// Now we parse our rules
	if wafErr != nil {
		return nil, fmt.Errorf("could not initialize waf %w", wafErr)
	}

	return func(next http.Handler) http.Handler {
		// passed marks the request as having passed the WAF and records the status
		// code the next handler writes, to detect replacements by the WAF
		passed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state, ok := r.Context().Value(wafStateKey{}).(*wafState)

			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			state.reached = true
			next.ServeHTTP(newStatusRecorder(w, &state.appStatus), r)
		})

		wafHandler := corhttp.WrapHandler(waf, passed)

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state := &wafState{request: wafRequestAttrs(r, trustedProxies)}
			status := 0

			wafHandler.ServeHTTP(
				newStatusRecorder(w, &status),
				r.WithContext(context.WithValue(r.Context(), wafStateKey{}, state)))

			if isWAFRejection(state, status) {
				logWAFRejection(r, state, status)
			}
		})
	}, nil
}
