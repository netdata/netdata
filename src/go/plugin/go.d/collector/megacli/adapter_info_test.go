// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseAdapters(t *testing.T) {
	output := `Adapter #0

Number of Virtual Disks: 0
Adapter #1

Virtual Drive: 0 (Target Id: 0)
State               : Degraded
Number of Spans: 1
Span: 0 - Number of PDs: 2

PD: 0 Information
Enclosure Device ID: 32
Slot Number: 4
Drive's position: DiskGroup: 0, Span: 0, Arm: 0
WWN: disk1
Media Error Count: 12
Other Error Count: 99
Predictive Failure Count: 1
Last Predictive Failure Event Seq Number: 99
PD Type: SATA
Firmware state: Online, Spun Up
Foreign State: None

PD: 1 Information
Slot Number: 5
WWN: disk2

Exit Code: 0x00
`
	want := map[string]*adapterInfo{
		"0": {},
		"1": {
			state: stateDegraded,
			drives: []*driveInfo{
				{
					adapterNumber:      "1",
					enclosureNumber:    "32",
					slotNumber:         "4",
					wwn:                "disk1",
					position:           "DiskGroup: 0, Span: 0, Arm: 0",
					driveType:          "SATA",
					mediaErrors:        "12",
					predictiveFailures: "1",
				},
				{
					adapterNumber: "1",
					slotNumber:    "5",
					wwn:           "disk2",
				},
			},
		},
	}
	assert.Equal(t, want, parseAdapters([]byte(output)))
	assert.Equal(t, want, parseAdapters([]byte(strings.ReplaceAll(output, "\n", "\r\n"))), "Windows line endings")
	assert.Equal(t, want, parseAdapters([]byte(strings.ReplaceAll(output, "position:", "postion:"))), "old MegaCLI spelling")
}
