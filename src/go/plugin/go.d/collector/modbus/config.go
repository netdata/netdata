// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URL                string           `yaml:"url"                           json:"url"`
	UnitID             int              `yaml:"unit_id"                       json:"unit_id"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	RequestDelay       confopt.Duration `yaml:"request_delay"                 json:"request_delay"`
	ByteOrder          string           `yaml:"byte_order,omitempty"          json:"byte_order"`
	Serial             SerialConfig     `yaml:"serial,omitempty"              json:"serial"`
	Tags               []TagConfig      `yaml:"tags"                          json:"tags"`
}

// SerialConfig applies to rtu:// only.
type SerialConfig struct {
	BaudRate int    `yaml:"baud_rate,omitempty" json:"baud_rate"`
	DataBits int    `yaml:"data_bits,omitempty" json:"data_bits"`
	Parity   string `yaml:"parity,omitempty"    json:"parity"`
	StopBits int    `yaml:"stop_bits,omitempty" json:"stop_bits"`
}

type TagConfig struct {
	plctag.Config `yaml:",inline" json:""`

	Table   string `yaml:"table,omitempty" json:"table,omitempty"`
	Address int    `yaml:"address"         json:"address"`
	Type    string `yaml:"type,omitempty"  json:"type,omitempty"`
	Bit     *int   `yaml:"bit,omitempty"   json:"bit,omitempty"`
}

const (
	tableHolding  = "holding"
	tableInput    = "input"
	tableCoil     = "coil"
	tableDiscrete = "discrete"

	typeBool = "bool"

	parityNone = "none"
	parityEven = "even"
	parityOdd  = "odd"

	addressSpace = 65536
)

var (
	tables     = []string{tableHolding, tableInput, tableCoil, tableDiscrete}
	byteOrders = []string{orderABCD, orderCDAB, orderBADC, orderDCBA}
	parities   = []string{parityNone, parityEven, parityOdd}
	schemes    = []string{"tcp", "udp", "rtuovertcp", "rtu"}
)

func defaultConfig() Config {
	return Config{
		URL:          "tcp://127.0.0.1:502",
		UnitID:       1,
		Timeout:      confopt.Duration(2 * time.Second),
		RequestDelay: confopt.Duration(20 * time.Millisecond),
		ByteOrder:    orderABCD,
		Serial: SerialConfig{
			BaudRate: 9600,
			DataBits: 8,
			Parity:   parityNone,
			StopBits: 1,
		},
	}
}

func (t TagConfig) table() string {
	if t.Table == "" {
		return tableHolding
	}
	return t.Table
}

// isBitTable reports whether the table holds single bits instead of 16-bit registers.
func (t TagConfig) isBitTable() bool { return t.table() == tableCoil || t.table() == tableDiscrete }

func (t TagConfig) valueType() string {
	if t.Type != "" {
		return t.Type
	}
	if t.isBitTable() {
		return typeBool
	}
	return "uint16"
}

// size returns the addresses the tag spans: bits in a bit table, registers otherwise.
func (t TagConfig) size() int {
	if n, ok := registerCount[t.valueType()]; ok {
		return n
	}
	return 1
}

func (c *Config) validate() error {
	var errs []error

	scheme, target, ok := strings.Cut(c.URL, "://")
	if !ok || target == "" || !slices.Contains(schemes, scheme) {
		errs = append(errs, fmt.Errorf("'url' must be one of %s://, followed by host:port or a serial device", strings.Join(schemes, "://, ")))
	}
	if c.UnitID < 0 || c.UnitID > 255 {
		errs = append(errs, errors.New("'unit_id' must be between 0 and 255"))
	}
	if c.Timeout.Duration() <= 0 {
		errs = append(errs, errors.New("'timeout' must be positive"))
	}
	if c.RequestDelay.Duration() < 0 {
		errs = append(errs, errors.New("'request_delay' cannot be negative"))
	}
	if !slices.Contains(byteOrders, c.ByteOrder) {
		errs = append(errs, fmt.Errorf("'byte_order' must be one of %s", strings.Join(byteOrders, ", ")))
	}
	if scheme == "rtu" && !slices.Contains(parities, c.Serial.Parity) {
		errs = append(errs, fmt.Errorf("'serial.parity' must be one of %s", strings.Join(parities, ", ")))
	}

	common := make([]plctag.Config, 0, len(c.Tags))
	for i, tag := range c.Tags {
		common = append(common, tag.Config)
		if err := tag.validate(); err != nil {
			errs = append(errs, fmt.Errorf("tags[%d] (%q): %w", i+1, tag.Name, err))
		}
	}
	errs = append(errs, plctag.Validate(common))

	return errors.Join(errs...)
}

func (t TagConfig) validate() error {
	if !slices.Contains(tables, t.table()) {
		return fmt.Errorf("'table' must be one of %s", strings.Join(tables, ", "))
	}

	switch {
	case t.isBitTable():
		if t.valueType() != typeBool || t.Bit != nil {
			return fmt.Errorf("the %s table holds single bits: leave out 'type' and 'bit'", t.table())
		}
	case t.valueType() == typeBool:
		if t.Bit == nil || *t.Bit < 0 || *t.Bit > 15 {
			return errors.New("a bool in a register needs 'bit', from 0 (lowest) to 15")
		}
	default:
		if _, ok := registerCount[t.valueType()]; !ok {
			return fmt.Errorf("unknown 'type' %q", t.Type)
		}
		if t.Bit != nil {
			return errors.New("'bit' applies to type bool only")
		}
	}
	if t.Address < 0 || t.Address+t.size() > addressSpace {
		return errors.New("'address' is outside 0 to 65535")
	}
	return nil
}
