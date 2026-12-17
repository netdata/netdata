// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The controller drivers whose reports the collector can read.
const (
	driverMegaRAID = "megaraid_sas"
	driverSAS      = "mpt3sas"
)

// raidReport is what StorCLI reported in one poll. Looking up a controller or a drive it does not contain gives nil.
type raidReport struct {
	driver      string                  // of the first controller, decides how all controllers are read
	controllers map[int]*controllerInfo // by controller number
	drives      map[driveID]*driveInfo
}

func newRAIDReport(controllers []*controllerInfo) *raidReport {
	report := &raidReport{
		driver:      controllers[0].Version.DriverName,
		controllers: make(map[int]*controllerInfo),
	}
	for _, controller := range controllers {
		number := controller.Basics.Number
		// A failed controller replies without data, which reads as controller 0. Controller 0 keeps its own readings
		// but takes the missing status, so it shows as unhealthy.
		if known := report.controllers[number]; known != nil && controller.Version.DriverName == "" {
			known.Status.Controller = controller.Status.Controller
			continue
		}
		report.controllers[number] = controller
	}
	return report
}

// controllerReply is the part of the StorCLI output about one controller.
type controllerReply[T any] struct {
	CommandStatus struct {
		ControllerNumber int    `json:"Controller"`
		Status           string `json:"Status"`
		Description      string `json:"Description"`
	} `json:"Command Status"`
	ResponseData T `json:"Response Data"`
}

// parseReplies returns at least one reply. Only the first one is known to have succeeded.
func parseReplies[T any](output []byte) ([]controllerReply[T], error) {
	if len(output) == 0 {
		return nil, errors.New("StorCLI returned no output")
	}
	var response struct {
		Controllers []controllerReply[T] `json:"Controllers"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return nil, fmt.Errorf("decode the StorCLI output: %w", err)
	}
	if len(response.Controllers) == 0 {
		return nil, errors.New("StorCLI reported no controllers")
	}
	if first := response.Controllers[0].CommandStatus; first.Status != "Success" {
		return nil, fmt.Errorf("StorCLI reported status %q, description %q", first.Status, first.Description)
	}
	return response.Controllers, nil
}

// textValue is the text of a field that holds a number, or a string such as "N/A".
type textValue string

func (v *textValue) UnmarshalJSON(data []byte) error {
	*v = textValue(bytes.Trim(data, `"`))
	return nil
}

func (v textValue) reading() float64 {
	return parseReading(string(v))
}

// parseTemperature returns the degrees Celsius in a value such as "34C" or " 28C (82.40 F)", or NaN if there are none.
func parseTemperature(value string) float64 {
	celsius, _, ok := strings.Cut(value, "C")
	if !ok {
		return math.NaN()
	}
	return parseReading(strings.TrimSpace(celsius))
}

// parseReading returns the number, or NaN if the value is not one.
func parseReading(value string) float64 {
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}
