// SPDX-License-Identifier: GPL-3.0-or-later

package snmptrapsfunc

import (
	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	LogsMethodID           = "logs"
	FunctionName           = "snmp:traps"
	logsSourceSelectorName = "Trap Jobs"
	logsSourceSelectorHelp = "Select the trap jobs to query"
)

// NewHandler answers the logs method over root, the directory that holds every job's trap journal.
func NewHandler(root string) *eventjournal.LogsHandler {
	return eventjournal.NewLogsHandler(logsConfig(root))
}

func LogsFunctionConfig(available func() bool) funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:                LogsMethodID,
		FunctionName:      FunctionName,
		Name:              "SNMP Trap Logs",
		UpdateEvery:       1,
		Help:              "Query SNMP trap journal entries received by SNMP trap listener jobs",
		RequireCloud:      true,
		RequireCommercial: true,
		Tags:              "logs",
		ResponseType:      "logs",
		Available:         available,
		RawRequest:        true,
	}
}

func NewJournalFunction() sdkjournal.NetdataJournalFunction {
	return logsConfig("").JournalFunction()
}

func logsConfig(root string) eventjournal.LogsConfig {
	return eventjournal.LogsConfig{
		Dir:                root,
		Method:             LogsMethodID,
		FunctionName:       FunctionName,
		SourceSelectorName: logsSourceSelectorName,
		SourceSelectorHelp: logsSourceSelectorHelp,
		DefaultFacets:      DefaultLogFacets(),
		DefaultViewKeys:    DefaultViewKeys(),
		DefaultHistogram:   "TRAP_NAME",
		VisibleColumns:     []string{"TRAP_NAME"},
		Subject:            "SNMP trap",
	}
}

func DefaultLogFacets() []string {
	return []string{
		"TRAP_CATEGORY",
		"TRAP_DEVICE_VENDOR",
		"TRAP_NAME",
		"TRAP_SEVERITY",
		"TRAP_SOURCE_IP",
		"_HOSTNAME",
		"TRAP_JOB",
	}
}

func DefaultViewKeys() []string {
	return []string{
		"MESSAGE",
		"_HOSTNAME",
		"TRAP_NAME",
		"TRAP_SEVERITY",
		"TRAP_CATEGORY",
		"TRAP_JOB",
		"TRAP_DECODE_ERROR_KIND",
		"TRAP_DECODE_ERROR",
		"TRAP_SOURCE_IP",
		"TRAP_SOURCE_UDP_PEER",
		"TRAP_SOURCE_UDP_PORT",
		"TRAP_REVERSE_DNS",
		"TRAP_DEVICE_VENDOR",
		"TRAP_OID",
		"TRAP_PACKET_SIZE",
		"TRAP_PACKET_SHA256",
		"TRAP_JSON",
	}
}
