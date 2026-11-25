// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap/zapcore"
)

const (
	// engineLogRepeat is how often one kind of engine message is written.
	engineLogRepeat = time.Hour
	// engineLogKinds bounds the kinds of messages remembered.
	engineLogKinds = 256
)

// engineLogLevels are the values of log.level. "none" is above every level
// of the engine.
var engineLogLevels = map[string]zapcore.Level{
	"debug": zapcore.DebugLevel,
	"info":  zapcore.InfoLevel,
	"warn":  zapcore.WarnLevel,
	"error": zapcore.ErrorLevel,
	"none":  zapcore.FatalLevel + 1,
}

// benignEngineErrors are messages the engine logs as errors for events that
// need no attention. They are written only at the debug level.
var benignEngineErrors = []string{
	// A process exited between two steps of the engine's bookkeeping.
	"Failed to unload interpreter for PID",
}

// engineLog is where the embedded engine logs. The engine writes one line per
// event, attaches a Go stack trace to every error, and reports many events
// that concern one short-lived process. Under the Agent that fills the
// journal, so this core:
//   - writes only messages at the configured level or above;
//   - leaves the stack traces out;
//   - leaves known benign errors out;
//   - writes each kind of message (the text with its numbers removed) once
//     per engineLogRepeat, with the count of the ones left out.
//
// At the debug level every message is written.
type engineLog struct {
	level zapcore.Level
	write func(line string)
	now   func() time.Time

	mu    sync.Mutex
	kinds map[string]*engineLogKind
}

type engineLogKind struct {
	last    time.Time
	skipped int
}

func newEngineLog(level zapcore.Level) *engineLog {
	return &engineLog{
		level: level,
		write: func(line string) { logf("%s", line) },
		now:   time.Now,
		kinds: map[string]*engineLogKind{},
	}
}

func (l *engineLog) Enabled(level zapcore.Level) bool { return level >= l.level }

// With ignores fields: the engine formats its messages itself.
func (l *engineLog) With([]zapcore.Field) zapcore.Core { return l }

func (l *engineLog) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if l.Enabled(entry.Level) {
		return checked.AddCore(entry, l)
	}
	return checked
}

func (l *engineLog) Sync() error { return nil }

// Write implements zapcore.Core. The stack trace of the entry is not used.
func (l *engineLog) Write(entry zapcore.Entry, _ []zapcore.Field) error {
	message := strings.TrimSpace(entry.Message)
	if l.level > zapcore.DebugLevel {
		for _, benign := range benignEngineErrors {
			if strings.HasPrefix(message, benign) {
				return nil
			}
		}
		skipped, ok := l.admit(message)
		if !ok {
			return nil
		}
		if skipped > 0 {
			message += fmt.Sprintf(" (%d similar messages not shown)", skipped)
		}
	}
	l.write(fmt.Sprintf("engine %s: %s", entry.Level, message))
	return nil
}

// admit reports whether a message is written now, and how many of its kind
// were left out since the last one written.
func (l *engineLog) admit(message string) (skipped int, ok bool) {
	kind := messageKind(message)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := l.kinds[kind]
	if seen == nil {
		if len(l.kinds) >= engineLogKinds {
			clear(l.kinds)
		}
		l.kinds[kind] = &engineLogKind{last: now}
		return 0, true
	}
	if now.Sub(seen.last) < engineLogRepeat {
		seen.skipped++
		return 0, false
	}
	skipped, seen.skipped, seen.last = seen.skipped, 0, now
	return skipped, true
}

// messageKind removes the numbers (process IDs, addresses, counts) from a
// message, so that messages about different processes are of one kind.
func messageKind(message string) string {
	var kind strings.Builder
	inNumber := false
	for i := 0; i < len(message); i++ {
		c := message[i]
		if c >= '0' && c <= '9' {
			if !inNumber {
				kind.WriteByte('N')
			}
			inNumber = true
			continue
		}
		inNumber = false
		kind.WriteByte(c)
	}
	return kind.String()
}
