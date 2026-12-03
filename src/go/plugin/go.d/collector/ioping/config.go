// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const (
	modeRead  = "read"
	modeWrite = "write"
	modeBoth  = "both"
)

// maxRequestSize bounds the buffer each probe allocates and equals the private file size.
const maxRequestSize = confopt.MiB

type modeSpec struct{}

func (modeSpec) Values() []string { return []string{modeRead, modeWrite, modeBoth} }
func (modeSpec) Default() string  { return modeRead }

type Config struct {
	Vnode       string                 `yaml:"vnode,omitempty"        json:"vnode"`
	UpdateEvery int                    `yaml:"update_every,omitempty" json:"update_every"`
	Destination string                 `yaml:"destination"            json:"destination"`
	Mode        confopt.Enum[modeSpec] `yaml:"mode"                   json:"mode"`
	RequestSize confopt.ByteSize       `yaml:"request_size"           json:"request_size"`
}

func (c *Collector) validateConfig() error {
	if !filepath.IsAbs(c.Destination) {
		return errors.New("destination must be an absolute path")
	}
	if err := c.Mode.Validate(); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if c.RequestSize < 1 || c.RequestSize > maxRequestSize {
		return fmt.Errorf("request_size must be between 1 byte and %s", maxRequestSize)
	}
	return nil
}

// enabledOperations lists the operations the mode measures, in measurement order.
func (c *Collector) enabledOperations() []operation {
	switch c.Mode.Normalized() {
	case modeWrite:
		return []operation{opWrite}
	case modeBoth:
		return []operation{opRead, opWrite}
	default:
		return []operation{opRead}
	}
}
