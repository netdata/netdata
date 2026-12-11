// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
	ipc "github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/collection_ownership"
)

// Request is one consumer request as a provider sees it. It owns its
// strings, so a provider may keep any part of it.
type Request struct {
	// ConsumerID is random per consumer process start.
	ConsumerID uint64
	// ConsumerName is the plugin name, for diagnostics.
	ConsumerName string
	Items        []Item
}

// Item is one unit of a request.
type Item struct {
	// Release ends the consumer's lease for the unit; otherwise the item
	// starts or renews it.
	Release bool
	// Collecting says whether the consumer collects the unit now.
	Collecting bool
	Unit       Unit
}

// Reply is a provider's answer to one request.
type Reply struct {
	// ProviderInstance is random per provider start and never zero.
	ProviderInstance uint64
	// Lease is the lease the provider applies; Renew is when the consumer
	// should renew. Both are whole milliseconds, Lease is at least MinLease
	// and Renew is positive and at most Lease.
	Lease time.Duration
	Renew time.Duration
	// Statuses answers Items in order: StatusReleased for every release,
	// never for a renewal.
	Statuses []Status
}

// Provider decides ownership. The server calls it from one goroutine per
// consumer session, so it must be safe for concurrent use.
type Provider interface {
	// HandleOwnership answers req. A false return fails the consumer's
	// call, which the consumer treats as an unreachable provider.
	HandleOwnership(req *Request) (Reply, bool)
}

// Server serves a Provider on the collection-ownership endpoint.
type Server struct {
	inner *ipc.Server
}

// NewServer returns a server for the endpoint in runDir. Run starts it.
func NewServer(runDir string, authToken uint64, provider Provider, log *logger.Logger) *Server {
	if log == nil {
		log = logger.New()
	}
	h := &serverHandler{provider: provider, log: log}
	return &Server{inner: ipc.NewServerWithWorkers(runDir, ServiceName, serverConfig(authToken), ipc.Handler{Handle: h.handle}, ServerWorkers)}
}

// Run serves until Stop. It returns an error when the endpoint cannot be
// created.
func (s *Server) Run() error { return s.inner.Run() }

// Stop stops the server and closes every session.
func (s *Server) Stop() { s.inner.Stop() }

// Listening is closed once the server accepts connections.
func (s *Server) Listening() <-chan struct{} { return s.inner.Listening() }

type serverHandler struct {
	provider Provider
	log      *logger.Logger
}

func (h *serverHandler) handle(view *protocol.OwnershipRequestView, builder *protocol.OwnershipBuilder) bool {
	req, err := requestFromView(view)
	if err != nil {
		h.log.Limit("ownership-request", 1, time.Minute).Errorf("collection ownership: decoding a request item: %v", err)
		return false
	}
	reply, ok := h.provider.HandleOwnership(req)
	if !ok {
		return false
	}
	if reason := replyContractViolation(req, &reply); reason != "" {
		h.log.Limit("ownership-reply", 1, time.Minute).Errorf("collection ownership: provider reply rejected: %s", reason)
		return false
	}
	builder.SetHeader(reply.ProviderInstance, uint32(reply.Lease.Milliseconds()), uint32(reply.Renew.Milliseconds()))
	for i, status := range reply.Statuses {
		if builder.SetStatus(uint32(i), uint16(status)) != nil {
			return false
		}
	}
	return true
}

func requestFromView(view *protocol.OwnershipRequestView) (*Request, error) {
	req := &Request{
		ConsumerID:   view.ConsumerID,
		ConsumerName: view.ConsumerName.String(),
		Items:        make([]Item, view.ItemCount),
	}
	for i := range view.ItemCount {
		v, err := view.Item(i)
		if err != nil {
			return nil, err
		}
		req.Items[i] = Item{
			Release:    v.Intent == protocol.OwnershipIntentRelease,
			Collecting: v.Flags&protocol.OwnershipFlagCollecting != 0,
			Unit: Unit{
				ID:     v.Unit.String(),
				Group:  v.Group.String(),
				Module: v.Module.String(),
				Job:    v.Job.String(),
				NodeID: v.NodeID,
			},
		}
	}
	return req, nil
}

// replyContractViolation returns why reply breaks the contract, or "".
func replyContractViolation(req *Request, reply *Reply) string {
	const maxMs = time.Duration(^uint32(0)) * time.Millisecond
	switch {
	case reply.ProviderInstance == 0:
		return "zero provider instance"
	case reply.Lease < MinLease || reply.Lease > maxMs || reply.Lease%time.Millisecond != 0:
		return "lease is not a whole number of milliseconds of at least " + MinLease.String()
	case reply.Renew <= 0 || reply.Renew > reply.Lease || reply.Renew%time.Millisecond != 0:
		return "renewal is not a positive whole number of milliseconds within the lease"
	case len(reply.Statuses) != len(req.Items):
		return "status count differs from the item count"
	}
	for i, status := range reply.Statuses {
		item := req.Items[i]
		switch {
		case status > StatusInvalidUnit:
			return "unknown status " + status.String()
		case item.Release && status != StatusReleased:
			return "a release answered " + status.String()
		case !item.Release && status == StatusReleased:
			return "a renewal answered released"
		}
	}
	return ""
}
