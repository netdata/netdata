// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"encoding/xml"
	"errors"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type xmlStats struct {
	XMLName     xml.Name          `xml:"statistics"`
	Version     string            `xml:"version,attr"`
	BootTime    string            `xml:"server>boot-time"`
	CurrentTime string            `xml:"server>current-time"`
	Server      []xmlCounterGroup `xml:"server>counters"`
	Views       []struct {
		Name   string            `xml:"name,attr"`
		Groups []xmlCounterGroup `xml:"counters"`
	} `xml:"views>view"`
}

type xmlCounterGroup struct {
	Type     string `xml:"type,attr"`
	Counters []struct {
		Name  string `xml:"name,attr"`
		Value uint64 `xml:",chardata"`
	} `xml:"counter"`
}

func (g xmlCounterGroup) values() counters {
	values := make(counters, len(g.Counters))
	for _, counter := range g.Counters {
		values[counter.Name] = counter.Value
	}
	return values
}

func readXMLStats(client *http.Client, req *http.Request) (*serverStats, error) {
	var data xmlStats
	if err := web.DoHTTP(client).RequestXML(req, &data); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(data.Version, "3.") {
		return nil, errors.New("expected BIND XML v3 statistics")
	}

	stats := &serverStats{
		BootTime:    data.BootTime,
		CurrentTime: data.CurrentTime,
		Views:       make(map[string]viewStats, len(data.Views)),
	}
	for _, group := range data.Server {
		switch group.Type {
		case "opcode":
			stats.OpCodes = group.values()
		case "rcode":
			stats.RCodes = group.values()
		case "qtype":
			stats.QTypes = group.values()
		case "resstat":
			stats.Dispatch = group.values()
		case "nsstat":
			stats.NSStats = group.values()
		case "zonestat":
			stats.ZoneStats = group.values()
		}
	}
	for _, view := range data.Views {
		var resolver resolverStats
		for _, group := range view.Groups {
			switch group.Type {
			case "resstats":
				resolver.Stats = group.values()
			case "resqtype":
				resolver.QTypes = group.values()
			case "cachestats":
				resolver.CacheStats = group.values()
			}
		}
		stats.Views[view.Name] = viewStats{
			Resolver: resolver,
		}
	}
	return stats, nil
}
