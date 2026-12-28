// SPDX-FileCopyrightText: 2025 Dinko Korunic
// SPDX-License-Identifier: MIT

package logger

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// TestLogLevels verifies that Debug, Info, Warn and Error all write to the
// logger. Must not run in parallel because it temporarily swaps the global Logger.
func TestLogLevels(t *testing.T) {
	var buf bytes.Buffer
	origLogger := Logger
	Logger = Logger.Output(&buf).Level(zerolog.DebugLevel)

	defer func() { Logger = origLogger }()

	Debug().Msg("test-debug")
	Info().Msg("test-info")
	Warn().Msg("test-warn")
	Error().Msg("test-error")

	output := buf.String()

	for _, expected := range []string{"test-debug", "test-info", "test-warn", "test-error"} {
		if !strings.Contains(output, expected) {
			t.Errorf("log level function did not write %q to the buffer", expected)
		}
	}
}
