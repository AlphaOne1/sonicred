// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/acme"
)

func TestGenerateTLSConfig(t *testing.T) {
	t.Parallel()

	cert, key := generateCertAndKey()

	t.Cleanup(func() {
		_ = os.Remove(cert)
		_ = os.Remove(key)
	})

	missing := t.TempDir() + "/missing.pem"
	domains := []string{exampleDomain}

	tests := []struct {
		name          string
		cert          string
		key           string
		acmeDomains   []string
		acmeEndpoint  string
		clientCAs     []string
		wantErr       error // checked with errors.Is, if wantFail is set and wantErr is not nil
		wantFail      bool
		wantNil       bool
		wantACME      bool
		wantClientCAs bool
	}{
		{name: "no tls", wantNil: true},
		{name: "cert without key", cert: cert, wantErr: errTLSConfig, wantFail: true},
		{name: "key without cert", key: key, wantErr: errTLSConfig, wantFail: true},
		{name: "cert and acme", cert: cert, key: key, acmeDomains: domains, wantErr: errTLSConfig, wantFail: true},
		{name: "client CAs without tls", clientCAs: []string{cert}, wantErr: errTLSConfig, wantFail: true},
		{name: "missing cert", cert: missing, key: key, wantErr: os.ErrNotExist, wantFail: true},
		{name: "key is no key", cert: cert, key: cert, wantFail: true},
		{name: "cert", cert: cert, key: key},
		{name: "cert with client CAs", cert: cert, key: key, clientCAs: []string{cert}, wantClientCAs: true},
		{
			name: "cert with invalid client CA", cert: cert, key: key, clientCAs: []string{key},
			wantErr: errTLSConfig, wantFail: true,
		},
		{name: "acme", acmeDomains: domains, wantACME: true},
		{name: "acme with endpoint", acmeDomains: domains, acmeEndpoint: "https://acme.invalid/dir", wantACME: true},
		{name: "acme with client CAs", acmeDomains: domains, clientCAs: []string{cert}, wantACME: true, wantClientCAs: true},
		{
			name: "acme with missing client CA", acmeDomains: domains, clientCAs: []string{missing},
			wantErr: os.ErrNotExist, wantFail: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			config, err := generateTLSConfig(
				test.cert, test.key, test.acmeDomains, t.TempDir(), test.acmeEndpoint, test.clientCAs)

			if test.wantFail {
				require.Error(t, err)

				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
				}

				assert.Nil(t, config)

				return
			}

			require.NoError(t, err)

			if test.wantNil {
				assert.Nil(t, config)
				return
			}

			require.NotNil(t, config)
			assert.Equal(t, uint16(tls.VersionTLS13), config.MinVersion)

			if test.wantACME {
				assert.NotNil(t, config.GetCertificate, "acme certificates are fetched on demand")
				assert.True(t, slices.Contains(config.NextProtos, acme.ALPNProto), "acme challenges supported")
			} else {
				assert.Len(t, config.Certificates, 1)
			}

			if test.wantClientCAs {
				assert.Equal(t, tls.RequireAndVerifyClientCert, config.ClientAuth)
				assert.NotNil(t, config.ClientCAs)
			} else {
				assert.Equal(t, tls.NoClientCert, config.ClientAuth)
			}

			// only acme challenges have to bypass the client certificate check
			assert.Equal(t, test.wantACME && test.wantClientCAs, config.GetConfigForClient != nil)
		})
	}
}

// TestDefaultCertCache is not parallel, as it modifies the environment.
func TestDefaultCertCache(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("XDG_CACHE_HOME is only used on linux")
	}

	tests := []struct {
		name      string
		cacheHome string
		home      string
		want      string
		wantWarn  bool
	}{
		{name: "xdg cache home", cacheHome: "/xdg", home: "/home/user", want: "/xdg/sonicred/autocert"},
		{name: "home", home: "/home/user", want: "/home/user/.cache/sonicred/autocert"},
		{name: "fallback", want: filepath.Join(os.TempDir(), "sonicred-autocert"), wantWarn: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", test.cacheHome)
			t.Setenv("HOME", test.home)

			logs := captureLogs(t, 0)

			assert.Equal(t, test.want, defaultCertCache())
			assert.Equal(t, test.wantWarn, len(logEntries(t, logs,
				"could not determine user cache directory, using temporary directory for certificate cache")) > 0)
		})
	}
}
