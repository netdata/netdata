// SPDX-License-Identifier: GPL-3.0-or-later

// Package ownership implements the Netdata side of the collection-ownership
// netipc service: the contract types, the consumer that collection plugins
// run, and the server adapter that an ownership provider runs.
//
// The wire contract is the netipc codec (method COLLECTION_OWNERSHIP). The
// rules both sides follow on top of it are in ARCHITECTURE.md.
package ownership

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
	ipc "github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/collection_ownership"
)

// ServiceName is the netipc service name. Its endpoint lives in the Agent run
// directory.
const ServiceName = "collection-ownership"

// Provider timing defaults and consumer timing rules.
const (
	// DefaultLease is the lease a provider applies unless configured otherwise.
	DefaultLease = 30 * time.Second
	// MinLease is the shortest lease a provider may apply. With the renewal
	// clamped to at least MinRenew, a shorter lease leaves a consumer less
	// than one renewal of margin; the server adapter rejects it.
	MinLease = 2 * time.Second
	// DefaultRenew is the renewal interval a provider asks for unless configured
	// otherwise.
	DefaultRenew = 5 * time.Second
	// MinRenew is the shortest renewal interval a consumer follows.
	MinRenew = time.Second
	// NoAnswerGrace is how long a consumer keeps a unit in standby when no
	// authoritative answer has arrived for it since it was added; then it
	// collects the unit.
	NoAnswerGrace = 60 * time.Second
)

// Transport limits. Consumer and provider configure the same request limit,
// so a consumer splits its units into requests that always fit and no call
// needs an overflow reconnect.
const (
	// MaxRequestBytes is the largest request payload a consumer sends.
	MaxRequestBytes = 64 * 1024
	// MaxResponseBytes is enough for the reply to any request that fits
	// MaxRequestBytes: the smallest item is 64 bytes and costs 8 in the reply.
	MaxResponseBytes = 16 * 1024
	// ServerWorkers is the provider's session limit: the consumer plugins of
	// one host, diagnostics clients, and the overlap while a consumer
	// reconnects.
	ServerWorkers = 32
)

// Status is the provider's answer for one unit.
type Status uint16

// Answers. StatusNone is not on the wire: it marks a unit that has had no
// answer yet.
const (
	StatusOwned       = Status(protocol.OwnershipStatusOwned)
	StatusStandby     = Status(protocol.OwnershipStatusStandby)
	StatusPending     = Status(protocol.OwnershipStatusPending)
	StatusReleased    = Status(protocol.OwnershipStatusReleased)
	StatusNoGroup     = Status(protocol.OwnershipStatusNoGroup)
	StatusInvalidUnit = Status(protocol.OwnershipStatusInvalidUnit)
	StatusNone        = Status(0xFFFF)
)

func (s Status) String() string {
	switch s {
	case StatusOwned:
		return "owned"
	case StatusStandby:
		return "standby"
	case StatusPending:
		return "pending"
	case StatusReleased:
		return "released"
	case StatusNoGroup:
		return "no group"
	case StatusInvalidUnit:
		return "invalid unit"
	case StatusNone:
		return "none"
	default:
		return fmt.Sprintf("status(%d)", uint16(s))
	}
}

// Unit is one ownership unit as a consumer reports it.
type Unit struct {
	// ID is the unit identifier, "<type>:<value>". The provider treats it
	// as an opaque key.
	ID string
	// Group is the coordination group; empty means the provider's only
	// group.
	Group string
	// Module and Job label the job that holds the unit, for operators.
	Module string
	Job    string
	// NodeID is the node the job reports into, once known; zero until then.
	NodeID [16]byte
}

// jobLabel names the job that holds the unit for operator messages: the
// last job registered on the unit, as on the provider.
func (u Unit) jobLabel() string { return u.Module + "/" + u.Job }

// key identifies the provider's lease for a unit. The provider may map an
// empty group to its only group; the consumer does not, so two jobs that
// name the same group differently send two items.
type unitKey struct {
	group string
	id    string
}

func (u Unit) key() unitKey { return unitKey{group: u.Group, id: u.ID} }

// ErrInvalidUnit means a unit breaks the identifier grammar or a length
// limit of the wire contract.
var ErrInvalidUnit = errors.New("ownership: invalid unit")

// Validate checks the unit identifier grammar and the wire length limits.
func (u Unit) Validate() error {
	if !ValidUnitID(u.ID) {
		return fmt.Errorf("%w: identifier %q is not <type>:<value> with type [a-z]{1,%d} and at most %d bytes",
			ErrInvalidUnit, u.ID, maxUnitTypeLen, protocol.OwnershipUnitMax)
	}
	checks := []struct {
		name     string
		value    string
		min, max int
	}{
		{"group", u.Group, 0, protocol.OwnershipGroupMax},
		{"module", u.Module, 1, protocol.OwnershipModuleMax},
		{"job", u.Job, 1, protocol.OwnershipJobMax},
	}
	for _, c := range checks {
		if len(c.value) < c.min || len(c.value) > c.max || hasNUL(c.value) {
			return fmt.Errorf("%w: %s must be %d to %d bytes without NUL", ErrInvalidUnit, c.name, c.min, c.max)
		}
	}
	return nil
}

const maxUnitTypeLen = 16

// ValidUnitID reports whether id is "<type>:<value>": type is 1 to 16
// lowercase ASCII letters, value is not empty, the whole identifier is at
// most the wire limit and holds no NUL.
func ValidUnitID(id string) bool {
	if len(id) > protocol.OwnershipUnitMax || hasNUL(id) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c == ':' {
			return i > 0 && i < len(id)-1
		}
		if c < 'a' || c > 'z' || i >= maxUnitTypeLen {
			return false
		}
	}
	return false
}

func hasNUL(s string) bool { return strings.IndexByte(s, 0) >= 0 }

func clientConfig(authToken uint64) ipc.ClientConfig {
	return ipc.ClientConfig{
		SupportedProfiles:       protocol.ProfileBaseline,
		PreferredProfiles:       protocol.ProfileBaseline,
		MaxRequestPayloadBytes:  MaxRequestBytes,
		MaxRequestBatchItems:    1,
		MaxResponsePayloadBytes: MaxResponseBytes,
		AuthToken:               authToken,
	}
}

func serverConfig(authToken uint64) ipc.ServerConfig {
	return ipc.ServerConfig(clientConfig(authToken))
}
