// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestEngineLog(t *testing.T) {
	type message struct {
		after time.Duration // time since the previous message
		level zapcore.Level
		text  string
	}
	tests := map[string]struct {
		level    string
		messages []message
		want     []string
	}{
		"messages below the level are left out": {
			level: "error",
			messages: []message{
				{0, zapcore.InfoLevel, "started"},
				{0, zapcore.WarnLevel, "Failed to load /example/program: symbol not found"},
				{0, zapcore.ErrorLevel, "Failed to attach"},
			},
			want: []string{"engine error: Failed to attach"},
		},
		"known benign errors are left out": {
			level: "warn",
			messages: []message{
				{0, zapcore.ErrorLevel, "Failed to unload interpreter for PID 4242: delete: key does not exist"},
				{0, zapcore.WarnLevel, "something else"},
			},
			want: []string{"engine warn: something else"},
		},
		"one kind of message is written once per period": {
			level: "error",
			messages: []message{
				{0, zapcore.ErrorLevel, "Failed to delete mappings for PID 100: gone"},
				{time.Minute, zapcore.ErrorLevel, "Failed to delete mappings for PID 2000: gone"},
				{time.Minute, zapcore.ErrorLevel, "Failed to delete mappings for PID 30: gone"},
				{time.Minute, zapcore.ErrorLevel, "another failure"},
				{engineLogRepeat, zapcore.ErrorLevel, "Failed to delete mappings for PID 4: gone"},
				{engineLogRepeat, zapcore.ErrorLevel, "Failed to delete mappings for PID 5: gone"},
			},
			want: []string{
				"engine error: Failed to delete mappings for PID 100: gone",
				"engine error: another failure",
				"engine error: Failed to delete mappings for PID 4: gone (2 similar messages not shown)",
				"engine error: Failed to delete mappings for PID 5: gone",
			},
		},
		"debug writes everything": {
			level: "debug",
			messages: []message{
				{0, zapcore.DebugLevel, "detail"},
				{0, zapcore.ErrorLevel, "Failed to unload interpreter for PID 1: gone"},
				{0, zapcore.ErrorLevel, "Failed to unload interpreter for PID 2: gone"},
			},
			want: []string{
				"engine debug: detail",
				"engine error: Failed to unload interpreter for PID 1: gone",
				"engine error: Failed to unload interpreter for PID 2: gone",
			},
		},
		"none writes nothing": {
			level:    "none",
			messages: []message{{0, zapcore.ErrorLevel, "Failed to attach"}, {0, zapcore.DPanicLevel, "broken"}},
			want:     []string{},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core := newEngineLog(engineLogLevels[tc.level])
			got := []string{}
			core.write = func(line string) { got = append(got, line) }
			now := time.Unix(1_000_000, 0)
			core.now = func() time.Time { return now }
			// The stack trace option is what the engine's logging adds to errors.
			logger := zap.New(core, zap.AddStacktrace(zapcore.ErrorLevel))

			for _, m := range tc.messages {
				now = now.Add(m.after)
				if entry := logger.Check(m.level, m.text); entry != nil {
					entry.Write(zap.Int("field", 1))
				}
			}

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMessageKind(t *testing.T) {
	tests := map[string]struct {
		message string
		want    string
	}{
		"process ID":      {"Failed for PID 1234: gone", "Failed for PID N: gone"},
		"several numbers": {"PID 12 page 0x1f/34", "PID N page NxNf/N"},
		"no numbers":      {"Attached tracer program", "Attached tracer program"},
		"empty":           {"", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, messageKind(tc.message))
		})
	}
}
