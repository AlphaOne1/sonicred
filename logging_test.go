// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSetupLogging is not parallel, as it replaces the default logger.
func TestSetupLogging(t *testing.T) {
	// with logStyle auto, the text format is used, if the parent is not the init process
	autoIsText := os.Getppid() > 1

	const (
		levelInfo = "info"
		styleText = "text"
	)

	tests := []struct {
		level     string
		style     string
		wantText  bool
		wantLevel slog.Level
		wantErr   error // nil checks only that there is an error, if wantFail is set
		wantFail  bool
	}{
		{level: levelInfo, style: styleText, wantText: true, wantLevel: slog.LevelInfo},
		{level: "debug", style: logStyleJSON, wantLevel: slog.LevelDebug},
		{level: "WARN", style: "auto", wantText: autoIsText, wantLevel: slog.LevelWarn},
		{level: "error+2", style: logStyleJSON, wantLevel: slog.LevelError + 2},
		{level: "verbose", style: styleText, wantFail: true},
		{level: "", style: styleText, wantFail: true},
		{level: levelInfo, style: "xml", wantErr: errLogConfig, wantFail: true},
		{level: levelInfo, style: "", wantErr: errLogConfig, wantFail: true},
	}

	for _, test := range tests {
		t.Run(test.level+"-"+test.style, func(t *testing.T) {
			previous := slog.Default()

			t.Cleanup(func() { slog.SetDefault(previous) })

			err := setupLogging(test.level, test.style)

			if test.wantFail {
				require.Error(t, err)

				if test.wantErr != nil {
					require.ErrorIs(t, err, test.wantErr)
				}

				assert.Same(t, previous, slog.Default(), "logger must not be changed on error")

				return
			}

			require.NoError(t, err)

			handler := slog.Default().Handler()

			if test.wantText {
				assert.IsType(t, &slog.TextHandler{}, handler)
			} else {
				assert.IsType(t, &slog.JSONHandler{}, handler)
			}

			assert.True(t, handler.Enabled(t.Context(), test.wantLevel), "level %v enabled", test.wantLevel)
			assert.False(t, handler.Enabled(t.Context(), test.wantLevel-1), "level below %v enabled", test.wantLevel)
		})
	}
}
