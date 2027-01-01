// SPDX-License-Identifier: GPL-3.0-or-later

// Package plctag turns the values an operator names in a PLC, a meter or an industrial server into metrics and
// charts. The industrial collectors read a device each in its own protocol, and share this contract: how a tag is
// named, scaled and labeled, and which charts tell whether the device answers.
package plctag

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const (
	KindGauge   = "gauge"
	KindCounter = "counter"
)

// Config holds the options every tag has, whatever the protocol.
type Config struct {
	Name   string            `yaml:"name"             json:"name"`
	Unit   string            `yaml:"unit,omitempty"   json:"unit"`
	Kind   string            `yaml:"kind,omitempty"   json:"kind,omitempty"`
	Scale  float64           `yaml:"scale,omitempty"  json:"scale,omitempty"`
	Offset float64           `yaml:"offset,omitempty" json:"offset,omitempty"`
	Family string            `yaml:"family,omitempty" json:"family"`
	Labels map[string]string `yaml:"labels,omitempty" json:"labels"`
}

const defaultUnit = "value"

func (c Config) kind() string {
	if c.Kind == "" {
		return KindGauge
	}
	return c.Kind
}

func (c Config) unit() string {
	if c.Unit == "" {
		return defaultUnit
	}
	return c.Unit
}

// scale treats 0 as not set: a tag scaled by zero would always read zero.
func (c Config) scale() float64 {
	if c.Scale == 0 {
		return 1
	}
	return c.Scale
}

func (c Config) labelKeys() []string { return slices.Sorted(maps.Keys(c.Labels)) }

var (
	reName  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	reLabel = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
)

// Validate checks the tags of one job. Tags may share a name when their labels tell them apart, such as the zones of
// an oven. They are then instances of one chart, so everything but the label values must agree.
func Validate(tags []Config) error {
	if len(tags) == 0 {
		return errors.New("no tags: list at least one value to read in 'tags'")
	}

	var errs []error
	first := make(map[string]Config)
	seen := make(map[string]bool)

	for i, tag := range tags {
		where := fmt.Sprintf("tags[%d] (%q)", i+1, tag.Name)
		if !reName.MatchString(tag.Name) {
			errs = append(errs, fmt.Errorf("%s: 'name' must start with a lowercase letter and hold only lowercase letters, digits and underscores", where))
			continue
		}
		if k := tag.kind(); k != KindGauge && k != KindCounter {
			errs = append(errs, fmt.Errorf("%s: 'kind' must be %q or %q", where, KindGauge, KindCounter))
		}
		if tag.kind() == KindCounter && tag.scale() < 0 {
			errs = append(errs, fmt.Errorf("%s: a counter cannot have a negative 'scale'", where))
		}
		for key, value := range tag.Labels {
			if !reLabel.MatchString(key) {
				errs = append(errs, fmt.Errorf("%s: invalid label name %q", where, key))
			}
			if strings.TrimSpace(value) == "" {
				errs = append(errs, fmt.Errorf("%s: label %q has no value", where, key))
			}
		}

		id := tag.Name
		for _, key := range tag.labelKeys() {
			id += "\x00" + key + "\x00" + tag.Labels[key]
		}
		if seen[id] {
			errs = append(errs, fmt.Errorf("%s: another tag has the same name and labels", where))
		}
		seen[id] = true

		other, ok := first[tag.Name]
		if !ok {
			first[tag.Name] = tag
			continue
		}
		if other.unit() != tag.unit() || other.kind() != tag.kind() || other.Family != tag.Family ||
			!slices.Equal(other.labelKeys(), tag.labelKeys()) {
			errs = append(errs, fmt.Errorf("%s: tags with the same name must have the same unit, kind, family and label names", where))
		}
	}
	return errors.Join(errs...)
}
