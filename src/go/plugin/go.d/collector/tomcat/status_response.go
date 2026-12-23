// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import "encoding/xml"

type serverStatusResponse struct {
	XMLName xml.Name `xml:"status"`

	JVM struct {
		Memory struct {
			Free  int64 `xml:"free,attr"`
			Total int64 `xml:"total,attr"`
			Max   int64 `xml:"max,attr"`
		} `xml:"memory"`

		MemoryPools []struct {
			Name           string `xml:"name,attr"`
			Type           string `xml:"type,attr"`
			UsageInit      int64  `xml:"usageInit,attr"`
			UsageCommitted int64  `xml:"usageCommitted,attr"`
			UsageMax       int64  `xml:"usageMax,attr"`
			UsageUsed      int64  `xml:"usageUsed,attr"`
		} `xml:"memorypool"`
	} `xml:"jvm"`

	Connectors []struct {
		Name string `xml:"name,attr"`

		ThreadInfo struct {
			MaxThreads         int64 `xml:"maxThreads,attr"`
			CurrentThreadCount int64 `xml:"currentThreadCount,attr"`
			CurrentThreadsBusy int64 `xml:"currentThreadsBusy,attr"`
		} `xml:"threadInfo"`

		RequestInfo struct {
			MaxTime        int64 `xml:"maxTime,attr"`
			ProcessingTime int64 `xml:"processingTime,attr"`
			RequestCount   int64 `xml:"requestCount,attr"`
			ErrorCount     int64 `xml:"errorCount,attr"`
			BytesReceived  int64 `xml:"bytesReceived,attr"`
			BytesSent      int64 `xml:"bytesSent,attr"`
		} `xml:"requestInfo"`
	} `xml:"connector"`
}
