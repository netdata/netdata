// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type drivesInfoResponse struct {
	Controllers []struct {
		CommandStatus struct {
			Controller int    `json:"Controller"`
			Status     string `json:"Status"`
		} `json:"Command Status"`
		ResponseData map[string]json.RawMessage `json:"Response Data"`
	} `json:"Controllers"`
}

type (
	driveInfo struct {
		EIDSlt string `json:"EID:Slt"`
		Med    string `json:"Med"`
	}
	driveState struct {
		MediaErrorCount        storNumber `json:"Media Error Count"`
		OtherErrorCount        storNumber `json:"Other Error Count"`
		DriveTemperature       string     `json:"Drive Temperature"`
		PredictiveFailureCount storNumber `json:"Predictive Failure Count"`
		SmartAlertFlagged      string     `json:"S.M.A.R.T alert flagged by drive"`
	}
	driveAttrs struct {
		WWN string `json:"WWN"`
	}
)

type storNumber string // some int values can be 'N/A'

func (n *storNumber) UnmarshalJSON(b []byte) error { *n = storNumber(b); return nil }

type physicalDrive struct {
	controller int
	info       *driveInfo
	state      *driveState
}

func (c *Collector) queryDrivesInfo() (map[string]physicalDrive, error) {
	bs, err := c.exec.drivesInfo()
	if err != nil {
		return nil, err
	}

	if len(bs) == 0 {
		return nil, errors.New("empty response")
	}

	var resp drivesInfoResponse
	if err := json.Unmarshal(bs, &resp); err != nil {
		return nil, err
	}

	if len(resp.Controllers) == 0 {
		return nil, errors.New("no controllers found")
	}
	if st := resp.Controllers[0].CommandStatus.Status; st != "Success" {
		return nil, fmt.Errorf("command status error: %s", st)
	}

	drives := make(map[string]physicalDrive)
	for _, cntrl := range resp.Controllers {
		for key := range cntrl.ResponseData {
			if !strings.HasSuffix(key, "Detailed Information") {
				continue
			}
			// Drive /c0/e252/s0 - Detailed Information
			parts := strings.Fields(key)
			if len(parts) < 2 || !strings.Contains(parts[1], "/") {
				continue
			}
			id := parts[1]
			info, err := getDriveInfo(cntrl.ResponseData, id)
			if err != nil {
				return nil, err
			}
			data, err := getDriveDetailedInfo(cntrl.ResponseData, id)
			if err != nil {
				return nil, err
			}
			state, err := getDriveState(data, id)
			if err != nil {
				return nil, err
			}
			attrs, err := getDriveAttrs(data, id)
			if err != nil {
				return nil, err
			}
			// Each WWN belongs to the first controller that reported it for
			// this job. Other paths must neither duplicate nor feed its charts.
			wwn := attrs.WWN
			controller := cntrl.CommandStatus.Controller
			if wwn == "" {
				continue
			}
			if charts := c.drives[wwn]; charts != nil && charts.controller != controller {
				continue
			}
			if _, seen := drives[wwn]; seen {
				continue
			}
			drives[wwn] = physicalDrive{
				controller: controller,
				info:       info,
				state:      state,
			}
		}
	}
	return drives, nil
}

func getDriveInfo(respData map[string]json.RawMessage, id string) (*driveInfo, error) {
	k := fmt.Sprintf("Drive %s", id)
	raw, ok := respData[k]
	if !ok {
		return nil, fmt.Errorf("drive info not found for '%s'", id)
	}

	var drive []driveInfo
	if err := json.Unmarshal(raw, &drive); err != nil {
		return nil, err
	}

	if len(drive) == 0 {
		return nil, fmt.Errorf("drive info not found for '%s'", id)
	}

	return &drive[0], nil
}

func getDriveDetailedInfo(respData map[string]json.RawMessage, id string) (map[string]json.RawMessage, error) {
	k := fmt.Sprintf("Drive %s - Detailed Information", id)
	raw, ok := respData[k]
	if !ok {
		return nil, fmt.Errorf("drive detailed info not found for '%s'", id)
	}

	var info map[string]json.RawMessage
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}

	return info, nil
}

func getDriveState(driveDetailedInfo map[string]json.RawMessage, id string) (*driveState, error) {
	k := fmt.Sprintf("Drive %s State", id)
	raw, ok := driveDetailedInfo[k]
	if !ok {
		return nil, fmt.Errorf("drive detailed info state not found for '%s'", id)
	}

	var state driveState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}

	return &state, nil
}

func getDriveAttrs(driveDetailedInfo map[string]json.RawMessage, id string) (*driveAttrs, error) {
	k := fmt.Sprintf("Drive %s Device attributes", id)
	raw, ok := driveDetailedInfo[k]
	if !ok {
		return nil, fmt.Errorf("drive device attributes not found for '%s'", id)
	}

	var attrs driveAttrs
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return nil, err
	}

	return &attrs, nil
}

func getTemperature(temp string) string {
	// ' 28C (82.40 F)' (drive) or '33C' (bbu)
	before, _, ok := strings.Cut(temp, "C")
	if !ok {
		return ""
	}
	return strings.TrimSpace(before)
}

func parseInt(s string) (int64, bool) {
	i, err := strconv.ParseInt(s, 10, 64)
	return i, err == nil
}
