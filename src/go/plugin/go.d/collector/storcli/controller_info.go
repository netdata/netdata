// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import "strings"

// controllerInfo is one controller in the output of storcli-controllers-info (/cALL show all).
type controllerInfo struct {
	Basics struct {
		Number int    `json:"Controller"`
		Model  string `json:"Model"`
	} `json:"Basics"`
	Version struct {
		DriverName string `json:"Driver Name"`
	} `json:"Version"`
	Status struct {
		Controller string     `json:"Controller Status"`
		BBU        *textValue `json:"BBU Status"`
	} `json:"Status"`
	Hardware struct {
		ROCSensor      string `json:"Temperature Sensor for ROC"`
		ROCTemperature int    `json:"ROC temperature(Degree Celsius)"`
	} `json:"HwCfg"`
	BBUs           []bbuInfo  `json:"BBU_Info"`
	PhysicalDrives []struct{} `json:"PD LIST"`
}

type bbuInfo struct {
	Model       string `json:"Model"`
	Temperature string `json:"Temp"`
}

// parseControllers returns the controllers in the order of the output, at least one.
func parseControllers(output []byte) ([]*controllerInfo, error) {
	replies, err := parseReplies[controllerInfo](output)
	if err != nil {
		return nil, err
	}
	controllers := make([]*controllerInfo, len(replies))
	for i := range replies {
		controllers[i] = &replies[i].ResponseData
	}
	return controllers, nil
}

func (c *controllerInfo) hasROCSensor() bool {
	return strings.EqualFold(c.Hardware.ROCSensor, "present")
}

// bbuState returns the state of the BBU status chart, or "" if the controller did not report a BBU status.
func (c *controllerInfo) bbuState() string {
	if c.Status.BBU == nil {
		return ""
	}
	// https://github.com/prometheus-community/node-exporter-textfile-collector-scripts/issues/27
	switch *c.Status.BBU {
	case "0", "8", "4096": // 0 is optimal, 8 is charging
		return "healthy"
	case "NA", "N/A": // no BBU
		return "na"
	default:
		return "unhealthy"
	}
}
