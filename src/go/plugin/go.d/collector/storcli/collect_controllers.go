// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type (
	controllersInfoResponse struct {
		Controllers []struct {
			CommandStatus struct {
				Controller int    `json:"Controller"`
				Status     string `json:"Status"`
			} `json:"Command Status"`
			ResponseData controllerInfo `json:"Response Data"`
		} `json:"Controllers"`
	}
	controllerInfo struct {
		Basics struct {
			Controller int    `json:"Controller"`
			Model      string `json:"Model"`
		} `json:"Basics"`
		Version struct {
			DriverName string `json:"Driver Name"`
		} `json:"Version"`
		Status struct {
			ControllerStatus string      `json:"Controller Status"`
			BBUStatus        *storNumber `json:"BBU Status"`
		} `json:"Status"`
		HwCfg struct {
			TemperatureSensorForROC string `json:"Temperature Sensor for ROC"`
			ROCTemperatureC         int    `json:"ROC temperature(Degree Celsius)"`
		} `json:"HwCfg"`
		BBUInfo []struct {
			Model string `json:"Model"`
			Temp  string `json:"Temp"`
		} `json:"BBU_Info"`
		PDList []struct{} `json:"PD LIST"`
	}
)

func (c *controllerInfo) hasROCSensor() bool {
	return strings.EqualFold(c.HwCfg.TemperatureSensorForROC, "present")
}

func (c *Collector) queryControllersInfo() (*controllersInfoResponse, error) {
	bs, err := c.exec.controllersInfo()
	if err != nil {
		return nil, err
	}

	if len(bs) == 0 {
		return nil, errors.New("empty response")
	}

	var resp controllersInfoResponse
	if err := json.Unmarshal(bs, &resp); err != nil {
		return nil, err
	}
	if len(resp.Controllers) == 0 {
		return nil, errors.New("no controllers found")
	}
	if st := resp.Controllers[0].CommandStatus.Status; st != "Success" {
		return nil, fmt.Errorf("command status error: %s", st)
	}

	return &resp, nil
}
