// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunittest

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type keysDuration time.Duration

func (d *keysDuration) UnmarshalYAML(func(any) error) error { return nil }

type keysOptions struct {
	Port    int          `yaml:"port"`
	Timeout keysDuration `yaml:"timeout"`
}

type keysBase struct {
	Hostname string `yaml:"hostname"`
}

type keysConfig struct {
	keysBase   `yaml:",inline"`
	Options    keysOptions       `yaml:"options,omitempty"`
	Labels     map[string]string `yaml:"labels"`
	Name       string
	Ignored    string `yaml:"-"`
	unexported string
}

func TestYAMLKeys(t *testing.T) {
	tests := map[string]struct {
		all  bool
		want []string
	}{
		"leaves": {
			want: []string{"hostname", "options.port", "options.timeout", "labels", "name"},
		},
		"all": {
			all:  true,
			want: []string{"hostname", "options", "options.port", "options.timeout", "labels", "name"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, yamlKeys(reflect.TypeOf(&keysConfig{}), "", test.all))
		})
	}
}
