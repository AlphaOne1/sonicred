// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package service_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AlphaOne1/sonicred/service"
)

// notCancellableMsg is logged, if the group is started with a context that cannot be cancelled.
const notCancellableMsg = "server group context is not cancellable, consider providing a cancellable context"

// testTimeout limits the waiting for asynchronous events in the tests.
const testTimeout = 5 * time.Second

// syncBuffer is a buffer safe for concurrent use, as the servers log from their own goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck // bytes.Buffer does not return errors
}

// entries returns the parsed log entries with the given message.
func (b *syncBuffer) entries(t *testing.T, msg string) []map[string]any {
	t.Helper()

	b.mu.Lock()
	content := b.buf.String()
	b.mu.Unlock()

	var result []map[string]any

	for line := range strings.Lines(content) {
		entry := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(line), &entry))

		if entry["msg"] == msg {
			result = append(result, entry)
		}
	}

	return result
}

// waitForLog waits until a log entry with the given message is written for the named server.
func (b *syncBuffer) waitForLog(t *testing.T, msg, name string) map[string]any {
	t.Helper()

	var found map[string]any

	require.Eventually(t, func() bool {
		for _, entry := range b.entries(t, msg) {
			if entry["name"] == name {
				found = entry
				return true
			}
		}

		return false
	}, testTimeout, time.Millisecond, "no log %q for server %q", msg, name)

	return found
}

// newTestGroup creates a group logging into the returned buffer.
func newTestGroup(t *testing.T, options ...service.Option) (*service.Group, *syncBuffer) {
	t.Helper()

	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	group, err := service.NewGroup(append([]service.Option{service.WithLogger(logger)}, options...)...)
	require.NoError(t, err)

	return group, logs
}

// newServer creates a server listening on a random local port.
func newServer(handler http.Handler) *http.Server {
	return &http.Server{Addr: "127.0.0.1:0", Handler: handler, ReadHeaderTimeout: time.Second}
}

// waitShutdown waits until all servers of the group are shut down.
func waitShutdown(t *testing.T, group *service.Group) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		group.WaitAllServersShutdown()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("servers did not shut down")
	}

	assert.Zero(t, group.ServerCount())
}

// freeAddr returns a local address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	return addr
}

func TestStartAllErrors(t *testing.T) {
	t.Parallel()

	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = occupied.Close() })

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	firstAddr := freeAddr(t)

	tests := []struct {
		name    string
		ctx     context.Context //nolint:containedctx // context to start the group with
		servers []*http.Server
		wantErr error
		errText string
		check   func(t *testing.T)
	}{
		{name: "cancelled context", ctx: cancelled, servers: []*http.Server{newServer(nil)}, wantErr: context.Canceled},
		{name: "no servers", ctx: t.Context(), wantErr: service.ErrNoServers},
		{
			name: "address in use",
			ctx:  t.Context(),
			servers: []*http.Server{
				{Addr: firstAddr, ReadHeaderTimeout: time.Second},
				{Addr: occupied.Addr().String(), ReadHeaderTimeout: time.Second},
			},
			errText: "could not listen for server server1",
			check: func(t *testing.T) {
				t.Helper()

				// the listener bound for the first server has to be closed again
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", firstAddr)
				require.NoError(t, err, "listener of the first server was not closed")
				require.NoError(t, listener.Close())
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			names := make([]string, len(test.servers))

			for i := range test.servers {
				names[i] = "server" + string(rune('0'+i))
			}

			group, _ := newTestGroup(t, service.WithServers(test.servers, names))
			err := group.StartAll(test.ctx)

			if test.errText != "" {
				require.ErrorContains(t, err, test.errText)
			} else {
				require.ErrorIs(t, err, test.wantErr)
			}

			assert.Zero(t, group.ServerCount())

			if test.check != nil {
				test.check(t)
			}
		})
	}
}

func TestCancelShutsDownAllServers(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})

	group, logs := newTestGroup(t,
		service.WithServer(newServer(handler), "first"),
		service.WithServer(newServer(handler), "second"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, group.StartAll(ctx))
	assert.Equal(t, 2, group.ServerCount())

	for _, name := range []string{"first", "second"} {
		started := logs.waitForLog(t, "server started", name)

		addr, ok := started["addr"].(string)
		require.True(t, ok, "address of %s not logged", name)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
		require.NoError(t, err)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, "ok", string(body), name)
	}

	assert.Empty(t, logs.entries(t, notCancellableMsg))

	cancel()
	waitShutdown(t, group)

	for _, name := range []string{"first", "second"} {
		logs.waitForLog(t, "server received cancellation", name)
		logs.waitForLog(t, "server shut down", name)
	}
}

func TestServerClosedExternally(t *testing.T) {
	t.Parallel()

	server := newServer(nil)
	group, logs := newTestGroup(t, service.WithServer(server, "external"))

	// not cancellable, the server is stopped by closing it
	require.NoError(t, group.StartAll(context.WithoutCancel(t.Context())))
	assert.NotEmpty(t, logs.entries(t, notCancellableMsg))

	logs.waitForLog(t, "server started", "external")
	require.NoError(t, server.Close())

	waitShutdown(t, group)
	logs.waitForLog(t, "server stopped to accept new connections", "external")
}

func TestServerStoppedWithError(t *testing.T) {
	t.Parallel()

	// TLS without any certificate cannot be served
	server := newServer(nil)
	server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13}

	group, logs := newTestGroup(t, service.WithServer(server, "broken"))

	require.NoError(t, group.StartAll(t.Context()))
	waitShutdown(t, group)

	entry := logs.waitForLog(t, "server stopped with error", "broken")
	assert.NotEmpty(t, entry["error"])
}

func TestTLSServer(t *testing.T) {
	t.Parallel()

	cert, pool := selfSignedCert(t)

	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("secure"))
	}))
	server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}

	group, logs := newTestGroup(t, service.WithServer(server, "tls"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, group.StartAll(ctx))

	addr, ok := logs.waitForLog(t, "server started", "tls")["addr"].(string)
	require.True(t, ok)

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool},
	}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+addr+"/", nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "secure", string(body))

	cancel()
	waitShutdown(t, group)
	logs.waitForLog(t, "server shut down", "tls")
}

func TestShutdownTimeout(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	release := make(chan struct{})

	server := newServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
	}))

	group, logs := newTestGroup(t,
		service.WithServer(server, "slow"),
		service.WithShutdownTimeout(50*time.Millisecond))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, group.StartAll(ctx))

	addr, ok := logs.waitForLog(t, "server started", "slow")["addr"].(string)
	require.True(t, ok)

	// the request blocks the graceful shutdown, until it is released
	go func() {
		req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()),
			http.MethodGet, "http://"+addr+"/", nil)

		if err != nil {
			return
		}

		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("request did not reach the handler")
	}

	cancel()
	waitShutdown(t, group)
	close(release)

	entry := logs.waitForLog(t, "error shutting down server", "slow")
	assert.Contains(t, entry["error"], "deadline exceeded")
	assert.Empty(t, logs.entries(t, "server shut down"))
}

// selfSignedCert creates a self-signed certificate for 127.0.0.1 and a pool containing it.
func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, pool
}
