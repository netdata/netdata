// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import "encoding/xml"

// inventory holds the queues and topics that ActiveMQ reports in one collection.
type inventory struct {
	queues []destination
	topics []destination
}

type (
	queuesPage struct {
		XMLName xml.Name      `xml:"queues"`
		Items   []destination `xml:"queue"`
	}

	topicsPage struct {
		XMLName xml.Name      `xml:"topics"`
		Items   []destination `xml:"topic"`
	}

	// destination is a queue or a topic.
	destination struct {
		Name  string           `xml:"name,attr"`
		Stats destinationStats `xml:"stats"`
	}

	// destinationStats has the message counts since the start of the broker.
	destinationStats struct {
		ConsumerCount int64 `xml:"consumerCount,attr"`
		EnqueueCount  int64 `xml:"enqueueCount,attr"`
		DequeueCount  int64 `xml:"dequeueCount,attr"`
	}
)
