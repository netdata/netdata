// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeGlobal(data *nginxMetrics) {
	if v := data.info; v != nil {
		uptime := v.Timestamp.Sub(v.LoadTimestamp) / time.Second
		m.info.ObserveFields(map[string]float64{"uptime": float64(uptime)})
	} else {
		m.info.ObservePoint(m.info.gap)
	}
	if v := data.connections; v != nil {
		m.connections.ObserveFields(map[string]float64{
			"accepted": float64(v.Accepted),
			"dropped":  float64(v.Dropped),
			"active":   float64(v.Active),
			"idle":     float64(v.Idle),
		})
	} else {
		m.connections.ObservePoint(m.connections.gap)
	}
	if v := data.ssl; v != nil {
		m.ssl.ObserveFields(map[string]float64{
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
		})
	} else {
		m.ssl.ObservePoint(m.ssl.gap)
	}
	if v := data.httpRequests; v != nil {
		m.httpRequests.ObserveFields(map[string]float64{"total": float64(v.Total), "current": float64(v.Current)})
	} else {
		m.httpRequests.ObservePoint(m.httpRequests.gap)
	}
}

func (m *metrics) updateEntities(data *nginxMetrics, probe bool) {
	m.updateHTTPCaches(data.httpCaches, probe)
	m.updateHTTPZones(data, probe)
	m.updateHTTPUpstreams(data.httpUpstreams, probe)
	m.updateStreamZones(data.streamServerZones, probe)
	m.updateStreamUpstreams(data.streamUpstreams, probe)
	m.updateResolvers(data.resolvers, probe)

	for _, group := range [...]*entityGroup{
		&m.httpCaches, &m.httpServerZones, &m.httpLocationZones, &m.httpUpstreams, &m.httpPeers,
		&m.streamServerZones, &m.streamUpstreams, &m.streamPeers, &m.resolvers,
	} {
		group.finishPoll(probe)
	}
}

func (m *metrics) updateHTTPCaches(caches nginxHTTPCaches, probe bool) {
	for name, v := range caches {
		labels := m.httpCaches.named("http_cache", name)
		if probe {
			continue
		}
		m.httpCaches.ObserveFields(map[string]float64{
			"state_cold":         flag(v.Cold),
			"state_warm":         flag(!v.Cold),
			"size":               float64(v.Size),
			"served_responses":   float64(v.Hit.Responses + v.Stale.Responses + v.Updating.Responses + v.Revalidated.Responses),
			"written_responses":  float64(v.Miss.ResponsesWritten + v.Expired.ResponsesWritten + v.Bypass.ResponsesWritten),
			"bypassed_responses": float64(v.Miss.Responses + v.Expired.Responses + v.Bypass.Responses),
			"served_bytes":       float64(v.Hit.Bytes + v.Stale.Bytes + v.Updating.Bytes + v.Revalidated.Bytes),
			"written_bytes":      float64(v.Miss.BytesWritten + v.Expired.BytesWritten + v.Bypass.BytesWritten),
			"bypassed_bytes":     float64(v.Miss.Bytes + v.Expired.Bytes + v.Bypass.Bytes),
		}, labels)
	}
}

func (m *metrics) updateHTTPZones(data *nginxMetrics, probe bool) {
	for name, v := range data.httpServerZones {
		labels := m.httpServerZones.named("http_server_zone", name)
		if probe {
			continue
		}
		values := httpZoneValues(v.Requests, v.Discarded, v.Received, v.Sent, v.Responses)
		values["requests_processing"] = float64(v.Processing)
		m.httpServerZones.ObserveFields(values, labels)
	}
	for name, v := range data.httpLocationZones {
		labels := m.httpLocationZones.named("http_location_zone", name)
		if probe {
			continue
		}
		values := httpZoneValues(v.Requests, v.Discarded, v.Received, v.Sent, v.Responses)
		m.httpLocationZones.ObserveFields(values, labels)
	}
}

func httpZoneValues(requests, discarded, received, sent int64, responses nginxHTTPResponses) map[string]float64 {
	values := httpResponseValues(responses)
	values["requests"] = float64(requests)
	values["requests_discarded"] = float64(discarded)
	values["bytes_received"] = float64(received)
	values["bytes_sent"] = float64(sent)
	return values
}

func httpResponseValues(v nginxHTTPResponses) map[string]float64 {
	return map[string]float64{
		"responses_1xx": float64(v.Class1xx),
		"responses_2xx": float64(v.Class2xx),
		"responses_3xx": float64(v.Class3xx),
		"responses_4xx": float64(v.Class4xx),
		"responses_5xx": float64(v.Class5xx),
	}
}

func (m *metrics) updateHTTPUpstreams(upstreams nginxHTTPUpstreams, probe bool) {
	for name, v := range upstreams {
		upstream := metrix.Label{Key: "http_upstream_name", Value: name}
		zone := metrix.Label{Key: "http_upstream_zone", Value: v.Zone}
		labels := m.httpUpstreams.track(entityID{name: name, zone: v.Zone}, upstream, zone)
		if !probe {
			m.httpUpstreams.ObserveFields(map[string]float64{
				"peers":     float64(len(v.Peers)),
				"zombies":   float64(v.Zombies),
				"keepalive": float64(v.Keepalive),
			}, labels)
		}
		for _, p := range v.Peers {
			labels := m.httpPeers.track(entityID{name: name, zone: v.Zone, address: p.Server}, upstream, zone,
				metrix.Label{Key: "http_upstream_server_address", Value: p.Server},
				metrix.Label{Key: "http_upstream_server_name", Value: p.Name},
			)
			if probe {
				continue
			}
			values := httpResponseValues(p.Responses)
			values["requests"] = float64(p.Requests)
			values["response_time"] = float64(p.ResponseTime)
			values["header_time"] = float64(p.HeaderTime)
			values["state_draining"] = flag(p.State == "draining")
			setPeerValues(values, p.Active, p.Received, p.Sent, p.Downtime, p.State)
			m.httpPeers.ObserveFields(values, labels)
		}
	}
}

func (m *metrics) updateStreamZones(zones nginxStreamServerZones, probe bool) {
	for name, v := range zones {
		labels := m.streamServerZones.named("stream_server_zone", name)
		if probe {
			continue
		}
		m.streamServerZones.ObserveFields(map[string]float64{
			"connections":            float64(v.Connections),
			"connections_processing": float64(v.Processing),
			"connections_discarded":  float64(v.Discarded),
			"bytes_received":         float64(v.Received),
			"bytes_sent":             float64(v.Sent),
			"sessions_2xx":           float64(v.Sessions.Class2xx),
			"sessions_4xx":           float64(v.Sessions.Class4xx),
			"sessions_5xx":           float64(v.Sessions.Class5xx),
		}, labels)
	}
}

func (m *metrics) updateStreamUpstreams(upstreams nginxStreamUpstreams, probe bool) {
	for name, v := range upstreams {
		upstream := metrix.Label{Key: "stream_upstream_name", Value: name}
		zone := metrix.Label{Key: "stream_upstream_zone", Value: v.Zone}
		labels := m.streamUpstreams.track(entityID{name: name, zone: v.Zone}, upstream, zone)
		if !probe {
			m.streamUpstreams.ObserveFields(map[string]float64{
				"peers":   float64(len(v.Peers)),
				"zombies": float64(v.Zombies),
			}, labels)
		}
		for _, p := range v.Peers {
			labels := m.streamPeers.track(entityID{name: name, zone: v.Zone, address: p.Server}, upstream, zone,
				metrix.Label{Key: "stream_upstream_server_address", Value: p.Server},
				metrix.Label{Key: "stream_upstream_server_name", Value: p.Name},
			)
			if probe {
				continue
			}
			values := map[string]float64{"connections": float64(p.Connections)}
			setPeerValues(values, p.Active, p.Received, p.Sent, p.Downtime, p.State)
			m.streamPeers.ObserveFields(values, labels)
		}
	}
}

func setPeerValues(values map[string]float64, active, received, sent, downtime int64, state string) {
	values["active"] = float64(active)
	values["bytes_received"] = float64(received)
	values["bytes_sent"] = float64(sent)
	values["downtime"] = float64(downtime / 1000)
	values["state_up"] = flag(state == "up")
	values["state_down"] = flag(state == "down")
	values["state_unavail"] = flag(state == "unavail")
	values["state_checking"] = flag(state == "checking")
	values["state_unhealthy"] = flag(state == "unhealthy")
}

func (m *metrics) updateResolvers(resolvers nginxResolvers, probe bool) {
	for name, v := range resolvers {
		labels := m.resolvers.named("resolver_zone", name)
		if probe {
			continue
		}
		m.resolvers.ObserveFields(map[string]float64{
			"requests_name":      float64(v.Requests.Name),
			"requests_srv":       float64(v.Requests.Srv),
			"requests_addr":      float64(v.Requests.Addr),
			"responses_noerror":  float64(v.Responses.NoError),
			"responses_formerr":  float64(v.Responses.Formerr),
			"responses_servfail": float64(v.Responses.Servfail),
			"responses_nxdomain": float64(v.Responses.Nxdomain),
			"responses_notimp":   float64(v.Responses.Notimp),
			"responses_refused":  float64(v.Responses.Refused),
			"responses_timedout": float64(v.Responses.TimedOut),
			"responses_unknown":  float64(v.Responses.Unknown),
		}, labels)
	}
}

func flag(ok bool) float64 {
	if ok {
		return 1
	}
	return 0
}
