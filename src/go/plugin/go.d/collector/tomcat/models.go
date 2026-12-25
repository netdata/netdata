// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"encoding/xml"
	"strings"
)

type (
	statusResponse struct {
		XMLName xml.Name `xml:"status"`

		JVM struct {
			Memory struct {
				Free  int64 `xml:"free,attr"`
				Total int64 `xml:"total,attr"`
			} `xml:"memory"`
			MemoryPools []memoryPoolStatus `xml:"memorypool"`
		} `xml:"jvm"`

		Connectors []connectorStatus `xml:"connector"`
	}

	memoryPoolStatus struct {
		Name           string `xml:"name,attr"`
		Type           string `xml:"type,attr"`
		UsageCommitted int64  `xml:"usageCommitted,attr"`
		UsageMax       int64  `xml:"usageMax,attr"` // -1 when Java defines no maximum for the pool
		UsageUsed      int64  `xml:"usageUsed,attr"`
	}

	connectorStatus struct {
		QuotedName string `xml:"name,attr"`

		// The thread counts are negative when Tomcat does not know them, for example with virtual threads.
		ThreadInfo struct {
			CurrentThreadCount int64 `xml:"currentThreadCount,attr"`
			CurrentThreadsBusy int64 `xml:"currentThreadsBusy,attr"`
		} `xml:"threadInfo"`

		RequestInfo struct {
			ProcessingTime int64 `xml:"processingTime,attr"` // milliseconds
			RequestCount   int64 `xml:"requestCount,attr"`
			ErrorCount     int64 `xml:"errorCount,attr"`
			BytesReceived  int64 `xml:"bytesReceived,attr"`
			BytesSent      int64 `xml:"bytesSent,attr"`
		} `xml:"requestInfo"`
	}
)

// name returns the connector name without the quotes that Tomcat puts around it.
func (s *connectorStatus) name() string { return strings.Trim(s.QuotedName, `"`) }
