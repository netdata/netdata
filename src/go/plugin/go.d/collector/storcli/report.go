// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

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

// raidReport is what StorCLI reported in one poll. Looking up a controller or a drive it does not contain gives nil.
type raidReport struct {
	controllers       map[int]*controllerInfo // by controller number, without those that have an unsupported driver
	failedControllers map[int]bool            // numbers of the controllers that StorCLI could not read
	drives            map[driveID]*driveInfo
}

// newRAIDReport returns an error if none of the controllers that StorCLI could read has a supported driver.
func newRAIDReport(replies []controllerReply[controllerInfo]) (*raidReport, error) {
	report := &raidReport{
		controllers:       make(map[int]*controllerInfo),
		failedControllers: make(map[int]bool),
	}
	var unsupportedDriver string
	for i := range replies {
		controller := &replies[i].ResponseData
		switch {
		case replies[i].CommandStatus.err() != nil:
			report.failedControllers[replies[i].CommandStatus.ControllerNumber] = true
		case controller.kind() == kindUnknown:
			unsupportedDriver = controller.Version.DriverName
		default:
			report.controllers[controller.Basics.Number] = controller
		}
	}
	if len(report.controllers) == 0 {
		return nil, fmt.Errorf("unsupported controller driver %q", unsupportedDriver)
	}
	return report, nil
}

func (r *raidReport) hasDrives() bool {
	for _, controller := range r.controllers {
		if controller.hasDrives() {
			return true
		}
	}
	return false
}

// controllerReply is the part of the StorCLI output about one controller. It has no data if the command failed.
type controllerReply[T any] struct {
	CommandStatus commandStatus `json:"Command Status"`
	ResponseData  T             `json:"Response Data"`
}

type commandStatus struct {
	ControllerNumber int    `json:"Controller"`
	Status           string `json:"Status"`
	Description      string `json:"Description"`
}

func (s commandStatus) err() error {
	if s.Status == "Success" {
		return nil
	}
	return fmt.Errorf("StorCLI reported status %q, description %q", s.Status, s.Description)
}

// parseReplies returns the replies of all controllers, at least one.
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
	return response.Controllers, nil
}

// errIfAllFailed returns an error if the command failed on every controller.
func errIfAllFailed[T any](replies []controllerReply[T]) error {
	var failures []string
	for _, reply := range replies {
		err := reply.CommandStatus.err()
		if err == nil {
			return nil
		}
		failures = append(failures, err.Error())
	}
	return errors.New(strings.Join(failures, "; "))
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
