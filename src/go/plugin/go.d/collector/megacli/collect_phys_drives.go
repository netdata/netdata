// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"errors"
	"strings"
)

type (
	megaAdapter struct {
		number     string
		state      string
		physDrives map[string]*megaPhysDrive
	}
	megaPhysDrive struct {
		adapterNumber          string
		wwn                    string
		slotNumber             string
		drivePosition          string
		pdType                 string
		mediaErrorCount        string
		predictiveFailureCount string
	}
)

func (c *Collector) collectPhysDrives() (map[string]*megaAdapter, error) {
	bs, err := c.exec.physDrivesInfo()
	if err != nil {
		return nil, err
	}
	adapters := parsePhysDrivesInfo(bs)
	if len(adapters) == 0 {
		return nil, errors.New("no adapters found")
	}
	return adapters, nil
}

func parsePhysDrivesInfo(bs []byte) map[string]*megaAdapter {
	adapters := make(map[string]*megaAdapter)

	var ad *megaAdapter
	var pd *megaPhysDrive

	for raw := range bytes.Lines(bs) {
		line := bytes.TrimSpace(raw)

		switch {
		case bytes.HasPrefix(line, []byte("Adapter #")):
			idx := string(line[len("Adapter #"):])
			ad = &megaAdapter{number: idx, physDrives: make(map[string]*megaPhysDrive)}
			adapters[idx] = ad
			pd = nil
		case bytes.HasPrefix(line, []byte("State")) && ad != nil:
			ad.state = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("PD:")) && ad != nil:
			if parts := strings.Fields(string(line)); len(parts) == 3 {
				idx := parts[1]
				pd = &megaPhysDrive{adapterNumber: ad.number}
				ad.physDrives[idx] = pd
			}
		case bytes.HasPrefix(line, []byte("Slot Number:")) && pd != nil:
			pd.slotNumber = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Drive's position:")) && pd != nil:
			pd.drivePosition = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("WWN:")) && pd != nil:
			pd.wwn = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("PD Type:")) && pd != nil:
			pd.pdType = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Media Error Count:")) && pd != nil:
			pd.mediaErrorCount = getColonSepNumValue(line)
		case bytes.HasPrefix(line, []byte("Predictive Failure Count:")) && pd != nil:
			pd.predictiveFailureCount = getColonSepNumValue(line)
		}
	}

	return adapters
}
