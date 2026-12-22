// SPDX-License-Identifier: GPL-3.0-or-later

package monit

// monitStatus is the XML status document of Monit, limited to the elements that the collector uses.
// See status_xml(): https://bitbucket.org/tildeslash/monit/src/release-5-34-3/src/http/xml.c
type monitStatus struct {
	Server   *serverStatus  `xml:"server"` // nil when the document is not a Monit status
	Services []serviceCheck `xml:"service"`
}

type serverStatus struct {
	Uptime   int64  `xml:"uptime"`
	Hostname string `xml:"localhostname"`
}

type serviceCheck struct {
	Type       string `xml:"type,attr"`
	Name       string `xml:"name"`
	ErrorFlags int    `xml:"status"`  // one bit for each kind of failed test
	Monitor    int    `xml:"monitor"` // monitoring state, see the monitor constants
}

// Values of serviceCheck.Monitor. Monit combines the bits of a monitored service: a check that waits for its `every`
// schedule also has the waiting bit (0x4), next to the bit that tells whether it has run before.
// See Monitor_State: https://bitbucket.org/tildeslash/monit/src/release-5-34-3/src/monit.h
const (
	monitorNone = 0x0 // the service is not monitored
	monitorInit = 0x2 // the check has not run yet
)

const (
	statusOK           = "ok"
	statusError        = "error"
	statusInitializing = "initializing"
	statusNotMonitored = "not_monitored"
)

// serviceStatuses lists the values of status.
var serviceStatuses = []string{statusOK, statusError, statusInitializing, statusNotMonitored}

// status follows the status column of Monit, see get_service_status():
// https://bitbucket.org/tildeslash/monit/src/release-5-34-3/src/http/cervlet.c
func (s *serviceCheck) status() string {
	switch {
	case s.Monitor == monitorNone:
		return statusNotMonitored
	case s.Monitor&monitorInit != 0:
		return statusInitializing
	case s.ErrorFlags != 0:
		return statusError
	default:
		return statusOK
	}
}

// typeName names the service type, see Service_Type:
// https://bitbucket.org/tildeslash/monit/src/release-5-34-3/src/monit.h
func (s *serviceCheck) typeName() string {
	switch s.Type {
	case "0":
		return "filesystem"
	case "1":
		return "directory"
	case "2":
		return "file"
	case "3":
		return "process"
	case "4":
		return "host"
	case "5":
		return "system"
	case "6":
		return "fifo"
	case "7":
		return "program"
	case "8":
		return "network"
	default:
		return "unknown"
	}
}
