// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"errors"
	"io"
	"log"

	modbuslib "github.com/simonvetter/modbus"
)

// client is what the collector may do to a device. It has no write operation on purpose: a PLC drives machines.
type client interface {
	Open() error
	Close() error
	SetUnitId(id uint8) error
	ReadCoils(address, quantity uint16) ([]bool, error)
	ReadDiscreteInputs(address, quantity uint16) ([]bool, error)
	// ReadRawBytes reads quantity bytes, not registers, in wire order.
	ReadRawBytes(address, quantity uint16, table modbuslib.RegType) ([]byte, error)
}

var libParity = map[string]uint{
	parityNone: modbuslib.PARITY_NONE,
	parityEven: modbuslib.PARITY_EVEN,
	parityOdd:  modbuslib.PARITY_ODD,
}

func newClient(cfg Config) (client, error) {
	c, err := modbuslib.NewClient(&modbuslib.ClientConfiguration{
		URL:      cfg.URL,
		Speed:    uint(cfg.Serial.BaudRate),
		DataBits: uint(cfg.Serial.DataBits),
		Parity:   libParity[cfg.Serial.Parity],
		StopBits: uint(cfg.Serial.StopBits),
		Timeout:  cfg.Timeout.Duration(),
		// The library writes to standard output by default, which carries the plugin's metrics to Netdata.
		// Every failure it logs is also returned as an error.
		Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// failure tells what an error says about the device and the rest of the poll.
type failure int

const (
	// failureTag: the device answered and refused this request only, usually for an address it does not have.
	failureTag failure = iota
	// failureBusy: the device answered and asked to be left alone.
	failureBusy
	// failureOffline: a gateway answered, but the device behind it does not.
	failureOffline
	// failureConnection: no usable answer came back.
	failureConnection
)

func classify(err error) failure {
	switch {
	case errors.Is(err, modbuslib.ErrIllegalFunction),
		errors.Is(err, modbuslib.ErrIllegalDataAddress),
		errors.Is(err, modbuslib.ErrIllegalDataValue),
		errors.Is(err, modbuslib.ErrServerDeviceFailure),
		errors.Is(err, modbuslib.ErrMemoryParityError):
		return failureTag
	case errors.Is(err, modbuslib.ErrServerDeviceBusy), errors.Is(err, modbuslib.ErrAcknowledge):
		return failureBusy
	case errors.Is(err, modbuslib.ErrGWPathUnavailable), errors.Is(err, modbuslib.ErrGWTargetFailedToRespond):
		return failureOffline
	}
	return failureConnection
}
