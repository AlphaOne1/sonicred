// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package service

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nameOne   = "one"
	nameTwo   = "two"
	nameThree = "three"
)

func TestNewGroup(t *testing.T) {
	t.Parallel()

	server1 := &http.Server{ReadHeaderTimeout: time.Second}
	server2 := &http.Server{ReadHeaderTimeout: time.Second}
	logger := slog.New(slog.DiscardHandler)

	tests := []struct {
		name        string
		options     []Option
		wantErrs    []error
		wantTimeout time.Duration
		wantLogger  *slog.Logger // nil checks only that a logger is set
		wantNames   []string
	}{
		{name: "defaults", wantTimeout: serverShutdownTimeout},
		{
			name:        "single server",
			options:     []Option{WithServer(server1, nameOne)},
			wantTimeout: serverShutdownTimeout,
			wantNames:   []string{nameOne},
		},
		{
			name:        "servers in order",
			options:     []Option{WithServer(server1, nameOne), WithServers([]*http.Server{server2}, []string{nameTwo})},
			wantTimeout: serverShutdownTimeout,
			wantNames:   []string{nameOne, nameTwo},
		},
		{
			name:        "logger and timeout",
			options:     []Option{WithLogger(logger), WithShutdownTimeout(time.Millisecond)},
			wantTimeout: time.Millisecond,
			wantLogger:  logger,
		},
		{name: "nil server", options: []Option{WithServer(nil, nameOne)}, wantErrs: []error{ErrNilServer}},
		{
			name:     "length mismatch",
			options:  []Option{WithServers([]*http.Server{server1}, []string{nameOne, nameTwo})},
			wantErrs: []error{ErrServerNameLenMismatch},
		},
		{
			name:     "multiple nil servers",
			options:  []Option{WithServers([]*http.Server{nil, server1, nil}, []string{nameOne, nameTwo, nameThree})},
			wantErrs: []error{ErrNilServer},
		},
		{
			name:     "errors of all options",
			options:  []Option{WithServer(nil, nameOne), WithServers(nil, []string{nameTwo})},
			wantErrs: []error{ErrNilServer, ErrServerNameLenMismatch},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			group, err := NewGroup(test.options...)

			if test.wantErrs != nil {
				for _, wantErr := range test.wantErrs {
					require.ErrorIs(t, err, wantErr)
				}

				assert.Nil(t, group)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.wantTimeout, group.shutdownTimeout)
			assert.Equal(t, test.wantNames, group.serverNames)
			assert.Len(t, group.servers, len(test.wantNames))
			assert.NotNil(t, group.log)

			if test.wantLogger != nil {
				assert.Same(t, test.wantLogger, group.log)
			}
		})
	}
}

func TestWithServersReportsAllNilServers(t *testing.T) {
	t.Parallel()

	_, err := NewGroup(WithServers([]*http.Server{nil, nil}, []string{nameOne, nameTwo}))
	require.ErrorIs(t, err, ErrNilServer)
	require.ErrorContains(t, err, `"`+nameOne+`"`)
	require.ErrorContains(t, err, `"`+nameTwo+`"`)
}

func TestStartAllLengthMismatch(t *testing.T) {
	t.Parallel()

	// not reachable via the options, which check the lengths themselves
	group := &Group{
		log:         slog.New(slog.DiscardHandler),
		servers:     []*http.Server{{ReadHeaderTimeout: time.Second}},
		serverNames: []string{nameOne, nameTwo},
	}

	require.ErrorIs(t, group.StartAll(t.Context()), ErrServerNameLenMismatch)
	assert.Zero(t, group.ServerCount())
}
