// SPDX-License-Identifier: GPL-3.0-or-later

package snmputils

import (
	"context"
	"math"

	"github.com/netdata/gosnmp"
)

//go:generate go run go.uber.org/mock/mockgen@v0.6.0 -source=client.go -destination=snmpmock/client.go -package=snmpmock

// ScalarClient is sufficient for system and device metadata acquisition.
type ScalarClient interface {
	Get(ctx context.Context, oids []string) (*gosnmp.Message, error)
}

// Client is the request interface of Netdata's SNMP polling, which
// *gosnmp.Client satisfies. The SNMP version, the maximum OIDs per request and
// max-repetitions are configuration values the caller passes; nothing reads
// them back from a client.
type Client interface {
	ScalarClient
	WalkAll(ctx context.Context, rootOid string) ([]gosnmp.VarBind, gosnmp.WalkEnd, error)
	BulkWalkAll(ctx context.Context, rootOid string, maxRepetitions uint32) ([]gosnmp.VarBind, gosnmp.WalkEnd, error)
}

// Session is a Client together with the lifecycle its owner drives.
type Session interface {
	Client
	Connect(ctx context.Context) error
	Close() error
}

// MaxOIDsOrDefault is the maximum OIDs per request a client configured with
// maxOIDs uses: 0 takes the library default, as gosnmp.NewClient does.
func MaxOIDsOrDefault(maxOIDs int) int {
	if maxOIDs == 0 {
		return gosnmp.MaxOids
	}
	return maxOIDs
}

// DropMissingOID splits an indexed noSuchName GET failure into the unavailable
// OID and a fresh batch for retry. A proxy can return this status even over
// SNMPv2c or v3 (RFC 3416, section 4.2.4).
func DropMissingOID(oids []string, status *gosnmp.StatusError) (missing string, remaining []string, ok bool) {
	if status.Status != gosnmp.NoSuchName {
		return "", nil, false
	}
	index := int(status.Index)
	if index < 1 || index > len(oids) {
		return "", nil, false
	}
	// gosnmp reports larger indexes as 255, so the OID would be ambiguous.
	if index == math.MaxUint8 && len(oids) > math.MaxUint8 {
		return "", nil, false
	}
	remaining = make([]string, 0, len(oids)-1)
	remaining = append(remaining, oids[:index-1]...)
	remaining = append(remaining, oids[index:]...)
	return oids[index-1], remaining, true
}
