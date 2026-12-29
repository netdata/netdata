// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

// config has the settings of one pipeline.
type config struct {
	// Load is for the applications that Include matches. All others get "never".
	Load confopt.Enum[host.LoadSpec] `json:"load"`
	// Include has simple patterns for the names of the applications. It is nil after
	// a setting without a value, which must not mean all applications.
	Include *string `json:"include"`
}

func defaultConfig() config {
	var load host.LoadSpec
	return config{
		Load:    confopt.Enum[host.LoadSpec](load.Default()),
		Include: new("*"),
	}
}

// Users see these texts, so none of them may contain a setting.
var (
	errSettings    = refusal("the only settings of the discovery are load and include, and both are text")
	errLoad        = refusal(`load must be "never", "startup" or "runtime"`)
	errNoPattern   = refusal("include is empty, use * for all applications")
	errOnlyExclude = refusal("include only excludes applications, add * at its end to include all others")
)

// refusal is an error that the user sees.
func refusal(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return dyncfg.NewPublicError(err.Error(), err)
}

// selection decides about every application, also about those that start later.
type selection struct {
	load     host.Load
	include  matcher.Matcher
	patterns []pattern
}

// pattern is one word of the option include.
type pattern struct {
	matcher.Matcher
	excludes bool
	// all is set when it matches every application.
	all bool
}

// newSelection refuses all settings that can only be a mistake. An unknown setting is
// one, too, because the agent would get into applications that it should keep out.
func newSelection(raw json.RawMessage) (*selection, error) {
	cfg := defaultConfig()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, errors.Join(errSettings, err)
	}
	if cfg.Load.Validate() != nil {
		return nil, errLoad
	}
	var words []string
	if cfg.Include != nil {
		words = strings.Fields(*cfg.Include)
	}
	if len(words) == 0 {
		return nil, errNoPattern
	}
	s := &selection{
		load: host.Load(cfg.Load),
	}
	for i, word := range words {
		if i > 0 && s.patterns[i-1].all {
			return nil, refusal("pattern %d of include matches every application, "+
				"so the patterns after it have no effect, put it at the end", i)
		}
		p, err := newPattern(word)
		if err != nil {
			return nil, refusal("pattern %d of include has a syntax error", i+1)
		}
		s.patterns = append(s.patterns, p)
	}
	include, err := matcher.NewSimplePatternListMatcher(words)
	if err != nil {
		// Each pattern is valid on its own.
		return nil, errOnlyExclude
	}
	s.include = include
	return s, nil
}

func newPattern(word string) (pattern, error) {
	glob, excludes := strings.CutPrefix(word, "!")
	if glob == "" {
		return pattern{}, errors.New("no name after !")
	}
	m, err := matcher.NewGlobMatcher(glob)
	return pattern{
		Matcher:  m,
		excludes: excludes,
		all:      strings.Trim(glob, "*") == "",
	}, err
}

// loadOf returns the value of load for the job of an application.
func (s *selection) loadOf(application string) string {
	if s.include.MatchString(application) {
		return string(s.load)
	}
	return string(host.LoadNever)
}

// test looks for mistakes that only show with the names of the applications.
func (s *selection) test(applications []string) error {
	var unmatched, ineffective []int
	for i, p := range s.patterns {
		matched := slices.DeleteFunc(slices.Clone(applications), func(name string) bool { return !p.MatchString(name) })
		switch {
		case p.all:
		case len(matched) == 0:
			unmatched = append(unmatched, i+1)
		case !slices.ContainsFunc(matched, func(name string) bool { return s.include.MatchString(name) != p.excludes }):
			ineffective = append(ineffective, i+1)
		}
	}
	switch {
	case len(ineffective) > 0:
		return refusal(
			"an earlier pattern already decides the opposite for every application that matches %s of include. "+
				"Put exceptions first",
			numbered(ineffective),
		)
	case len(unmatched) > 0:
		return refusal("no running application matches %s of include. Compare the names with the column Application "+
			"of the table Java applications. Upper and lower case matter. "+
			"If the application is only not running at the moment, you can still save", numbered(unmatched))
	default:
		return nil
	}
}

// numbered names patterns by their position, because their text is a setting.
func numbered(positions []int) string {
	var words []string
	for _, position := range positions {
		words = append(words, strconv.Itoa(position))
	}
	if last := len(words) - 1; last > 0 {
		return "patterns " + strings.Join(words[:last], ", ") + " and " + words[last]
	}
	return "pattern " + words[0]
}
