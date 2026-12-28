// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeServer writes the readings of the charts that always exist.
func (m *metrics) writeServer(res *pollResult) {
	writeSection(m.nginx, res.nginx, nginxFields)
	writeSection(m.connections, res.connections, connectionFields)
	writeSection(m.ssl, res.ssl, sslFields)
	writeSection(m.httpRequests, res.httpRequests, httpRequestFields)
}

func writeSection[T any](r metrix.SnapshotMeasureSetGauge, answer *T, fields func(*T) map[string]metrix.SampleValue) {
	var values map[string]float64
	if answer != nil {
		values = fields(answer)
	}
	r.ObserveExpected(values)
}

// observeSnapshot remembers entities even if they disappear before the first Collect.
func (c *Collector) observeSnapshot(res *pollResult) error {
	m := &c.metrics
	for name, zone := range res.httpServerZones {
		m.httpServerZones.Add(entityKey{name: name}, httpServerZoneFields(&zone),
			metrix.Label{Key: "http_server_zone", Value: name})
	}
	for name, zone := range res.httpLocationZones {
		m.httpLocationZones.Add(entityKey{name: name}, httpZoneFields(&zone),
			metrix.Label{Key: "http_location_zone", Value: name})
	}
	for name, upstream := range res.httpUpstreams {
		m.observeHTTPUpstream(name, &upstream)
	}
	for name, cache := range res.httpCaches {
		m.httpCaches.Add(entityKey{name: name}, httpCacheFields(&cache),
			metrix.Label{Key: "http_cache", Value: name})
	}
	for name, zone := range res.streamServerZones {
		m.streamServerZones.Add(entityKey{name: name}, streamServerZoneFields(&zone),
			metrix.Label{Key: "stream_server_zone", Value: name})
	}
	for name, upstream := range res.streamUpstreams {
		m.observeStreamUpstream(name, &upstream)
	}
	for name, zone := range res.resolverZones {
		m.resolverZones.Add(entityKey{name: name}, resolverZoneFields(&zone),
			metrix.Label{Key: "resolver_zone", Value: name})
	}
	for _, group := range m.entityGroups() {
		group.EndPoll(3)
	}
	return nil
}

func (m *metrics) observeHTTPUpstream(name string, u *httpUpstream) {
	nameLabel := metrix.Label{Key: "http_upstream_name", Value: name}
	zoneLabel := metrix.Label{Key: "http_upstream_zone", Value: u.Zone}

	m.httpUpstreams.Add(entityKey{name: name, zone: u.Zone}, httpUpstreamFields(u), nameLabel, zoneLabel)
	for i := range u.Peers {
		p := &u.Peers[i]
		m.httpPeers.Add(entityKey{name: name, zone: u.Zone, address: p.Server}, httpPeerFields(p),
			nameLabel, zoneLabel,
			metrix.Label{Key: "http_upstream_server_address", Value: p.Server},
			metrix.Label{Key: "http_upstream_server_name", Value: p.Name},
		)
	}
}

func (m *metrics) observeStreamUpstream(name string, u *streamUpstream) {
	nameLabel := metrix.Label{Key: "stream_upstream_name", Value: name}
	zoneLabel := metrix.Label{Key: "stream_upstream_zone", Value: u.Zone}

	m.streamUpstreams.Add(entityKey{name: name, zone: u.Zone}, streamUpstreamFields(u), nameLabel, zoneLabel)
	for i := range u.Peers {
		p := &u.Peers[i]
		m.streamPeers.Add(entityKey{name: name, zone: u.Zone, address: p.Server}, streamPeerFields(p),
			nameLabel, zoneLabel,
			metrix.Label{Key: "stream_upstream_server_address", Value: p.Server},
			metrix.Label{Key: "stream_upstream_server_name", Value: p.Name},
		)
	}
}

func nginxFields(v *nginxInfo) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"uptime": float64(v.Timestamp.Sub(v.LoadTimestamp) / time.Second),
	}
}

func connectionFields(v *connections) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"accepted": float64(v.Accepted),
		"dropped":  float64(v.Dropped),
		"active":   float64(v.Active),
		"idle":     float64(v.Idle),
	}
}

func sslFields(v *ssl) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"handshakes":                        float64(v.Handshakes),
		"handshakes_failed":                 float64(v.HandshakesFailed),
		"session_reuses":                    float64(v.SessionReuses),
		"no_common_protocol":                float64(v.NoCommonProtocol),
		"no_common_cipher":                  float64(v.NoCommonCipher),
		"handshake_timeout":                 float64(v.HandshakeTimeout),
		"peer_rejected_cert":                float64(v.PeerRejectedCert),
		"verify_failures_no_cert":           float64(v.VerifyFailures.NoCert),
		"verify_failures_expired_cert":      float64(v.VerifyFailures.ExpiredCert),
		"verify_failures_revoked_cert":      float64(v.VerifyFailures.RevokedCert),
		"verify_failures_hostname_mismatch": float64(v.VerifyFailures.HostnameMismatch),
		"verify_failures_other":             float64(v.VerifyFailures.Other),
	}
}

func httpRequestFields(v *httpRequests) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"total":   float64(v.Total),
		"current": float64(v.Current),
	}
}

func httpServerZoneFields(v *httpServerZone) map[string]metrix.SampleValue {
	fields := httpZoneFields(&v.httpZone)
	fields["requests_processing"] = float64(v.Processing)
	return fields
}

func httpZoneFields(v *httpZone) map[string]metrix.SampleValue {
	fields := httpResponseFields(&v.Responses)
	fields["requests"] = float64(v.Requests)
	fields["requests_discarded"] = float64(v.Discarded)
	fields["bytes_received"] = float64(v.Received)
	fields["bytes_sent"] = float64(v.Sent)
	return fields
}

func httpResponseFields(v *httpResponses) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"responses_1xx": float64(v.Class1xx),
		"responses_2xx": float64(v.Class2xx),
		"responses_3xx": float64(v.Class3xx),
		"responses_4xx": float64(v.Class4xx),
		"responses_5xx": float64(v.Class5xx),
	}
}

func httpUpstreamFields(v *httpUpstream) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"peers":     float64(len(v.Peers)),
		"zombies":   float64(v.Zombies),
		"keepalive": float64(v.Keepalive),
	}
}

func httpPeerFields(v *httpPeer) map[string]metrix.SampleValue {
	fields := httpResponseFields(&v.Responses)
	setPeerFields(fields, &v.peer)
	fields["requests"] = float64(v.Requests)
	fields["response_time"] = float64(v.ResponseTime)
	fields["header_time"] = float64(v.HeaderTime)
	fields["state_draining"] = flag(v.State == "draining")
	return fields
}

// setPeerFields adds the fields that HTTP and stream upstream servers share. In a state that NGINX adds later, all
// state fields are 0.
func setPeerFields(fields map[string]metrix.SampleValue, v *peer) {
	fields["active"] = float64(v.Active)
	fields["bytes_received"] = float64(v.Received)
	fields["bytes_sent"] = float64(v.Sent)
	fields["downtime"] = float64(v.Downtime / 1000)
	fields["state_up"] = flag(v.State == "up")
	fields["state_down"] = flag(v.State == "down")
	fields["state_unavail"] = flag(v.State == "unavail")
	fields["state_checking"] = flag(v.State == "checking")
	fields["state_unhealthy"] = flag(v.State == "unhealthy")
}

func httpCacheFields(v *httpCache) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"state_cold":         flag(v.Cold),
		"state_warm":         flag(!v.Cold),
		"size":               float64(v.Size),
		"served_responses":   float64(v.Hit.Responses + v.Stale.Responses + v.Updating.Responses + v.Revalidated.Responses),
		"served_bytes":       float64(v.Hit.Bytes + v.Stale.Bytes + v.Updating.Bytes + v.Revalidated.Bytes),
		"bypassed_responses": float64(v.Miss.Responses + v.Expired.Responses + v.Bypass.Responses),
		"bypassed_bytes":     float64(v.Miss.Bytes + v.Expired.Bytes + v.Bypass.Bytes),
		"written_responses":  float64(v.Miss.ResponsesWritten + v.Expired.ResponsesWritten + v.Bypass.ResponsesWritten),
		"written_bytes":      float64(v.Miss.BytesWritten + v.Expired.BytesWritten + v.Bypass.BytesWritten),
	}
}

func streamServerZoneFields(v *streamServerZone) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"connections":            float64(v.Connections),
		"connections_processing": float64(v.Processing),
		"connections_discarded":  float64(v.Discarded),
		"bytes_received":         float64(v.Received),
		"bytes_sent":             float64(v.Sent),
		"sessions_2xx":           float64(v.Sessions.Class2xx),
		"sessions_4xx":           float64(v.Sessions.Class4xx),
		"sessions_5xx":           float64(v.Sessions.Class5xx),
	}
}

func streamUpstreamFields(v *streamUpstream) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"peers":   float64(len(v.Peers)),
		"zombies": float64(v.Zombies),
	}
}

func streamPeerFields(v *streamPeer) map[string]metrix.SampleValue {
	fields := map[string]metrix.SampleValue{
		"connections": float64(v.Connections),
	}
	setPeerFields(fields, &v.peer)
	return fields
}

func resolverZoneFields(v *resolverZone) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"requests_name":      float64(v.Requests.Name),
		"requests_srv":       float64(v.Requests.Srv),
		"requests_addr":      float64(v.Requests.Addr),
		"responses_noerror":  float64(v.Responses.NoError),
		"responses_formerr":  float64(v.Responses.FormErr),
		"responses_servfail": float64(v.Responses.ServFail),
		"responses_nxdomain": float64(v.Responses.NXDomain),
		"responses_notimp":   float64(v.Responses.NotImp),
		"responses_refused":  float64(v.Responses.Refused),
		"responses_timedout": float64(v.Responses.TimedOut),
		"responses_unknown":  float64(v.Responses.Unknown),
	}
}

func flag(ok bool) metrix.SampleValue {
	if ok {
		return 1
	}
	return 0
}
