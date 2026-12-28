// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var errNoStats = errors.New("no known statistics in the nsd-control output")

// stats holds the fields of one nsd-control reply.
//
// NSD leaves out many of the types, opcodes, classes and response codes that it has not counted, so a missing one is
// zero. A missing server field is NaN.
type stats struct {
	queryTypes   fieldValues
	queryOpcodes fieldValues
	queryClasses fieldValues
	answerRcodes fieldValues
	server       fieldValues
}

type fieldValues map[string]metrix.SampleValue

func newFieldValues(fields []string, missing metrix.SampleValue) fieldValues {
	values := make(fieldValues, len(fields))
	for _, field := range fields {
		values[field] = missing
	}
	return values
}

// set stores the value of a known field and reports whether the field is known.
func (v fieldValues) set(field string, value metrix.SampleValue) bool {
	if _, ok := v[field]; !ok {
		return false
	}
	v[field] = value
	return true
}

// parseStats reads the output of `nsd-control stats_noreset`: one name=value pair per line.
func parseStats(output []byte) (*stats, error) {
	s := &stats{
		queryTypes:   newFieldValues(queryTypes, 0),
		queryOpcodes: newFieldValues(queryOpcodes, 0),
		queryClasses: newFieldValues(queryClasses, 0),
		answerRcodes: newFieldValues(answerRcodes, 0),
		server:       newFieldValues(serverFields, math.NaN()),
	}

	var found bool
	for line := range strings.Lines(string(output)) {
		name, text, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		if s.set(name, value) {
			found = true
		}
	}

	if !found {
		return nil, errNoStats
	}
	return s, nil
}

// set stores the value of a known statistic and reports whether the statistic is known.
func (s *stats) set(name string, value metrix.SampleValue) bool {
	var group string
	field := name
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		group, field = name[:i], name[i+1:]
	}

	switch group {
	case "num.type":
		return s.queryTypes.set(field, value)
	case "num.opcode":
		return s.queryOpcodes.set(field, value)
	case "num.class":
		return s.queryClasses.set(field, value)
	case "num.rcode":
		return s.answerRcodes.set(field, value)
	default:
		return s.server.set(strings.ReplaceAll(name, ".", "_"), value)
	}
}
