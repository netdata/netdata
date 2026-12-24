// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import "time"

// The API objects, without the fields that no chart uses.
// https://nginx.org/en/docs/http/ngx_http_api_module.html#definitions

type (
	nginxInfo struct {
		LoadTimestamp time.Time `json:"load_timestamp"`
		Timestamp     time.Time `json:"timestamp"`
	}
	connections struct {
		Accepted int64 `json:"accepted"`
		Dropped  int64 `json:"dropped"`
		Active   int64 `json:"active"`
		Idle     int64 `json:"idle"`
	}
	ssl struct {
		Handshakes       int64 `json:"handshakes"`
		HandshakesFailed int64 `json:"handshakes_failed"`
		SessionReuses    int64 `json:"session_reuses"`
		NoCommonProtocol int64 `json:"no_common_protocol"`
		NoCommonCipher   int64 `json:"no_common_cipher"`
		HandshakeTimeout int64 `json:"handshake_timeout"`
		PeerRejectedCert int64 `json:"peer_rejected_cert"`
		VerifyFailures   struct {
			NoCert           int64 `json:"no_cert"`
			ExpiredCert      int64 `json:"expired_cert"`
			RevokedCert      int64 `json:"revoked_cert"`
			HostnameMismatch int64 `json:"hostname_mismatch"`
			Other            int64 `json:"other"`
		} `json:"verify_failures"`
	}
	resolverZone struct {
		Requests struct {
			Name int64 `json:"name"`
			Srv  int64 `json:"srv"`
			Addr int64 `json:"addr"`
		} `json:"requests"`
		Responses struct {
			NoError  int64 `json:"noerror"`
			FormErr  int64 `json:"formerr"`
			ServFail int64 `json:"servfail"`
			NXDomain int64 `json:"nxdomain"`
			NotImp   int64 `json:"notimp"`
			Refused  int64 `json:"refused"`
			TimedOut int64 `json:"timedout"`
			Unknown  int64 `json:"unknown"`
		} `json:"responses"`
	}
)

type (
	httpRequests struct {
		Total   int64 `json:"total"`
		Current int64 `json:"current"`
	}
	httpResponses struct {
		Class1xx int64 `json:"1xx"`
		Class2xx int64 `json:"2xx"`
		Class3xx int64 `json:"3xx"`
		Class4xx int64 `json:"4xx"`
		Class5xx int64 `json:"5xx"`
	}
	// httpZone is a location zone. A server zone has the same counters.
	httpZone struct {
		Requests  int64         `json:"requests"`
		Responses httpResponses `json:"responses"`
		Discarded int64         `json:"discarded"`
		Received  int64         `json:"received"`
		Sent      int64         `json:"sent"`
	}
	httpServerZone struct {
		httpZone
		Processing int64 `json:"processing"`
	}
	httpUpstream struct {
		Zone      string     `json:"zone"`
		Keepalive int64      `json:"keepalive"`
		Zombies   int64      `json:"zombies"`
		Peers     []httpPeer `json:"peers"`
	}
	httpPeer struct {
		peer
		Requests     int64         `json:"requests"`
		Responses    httpResponses `json:"responses"`
		HeaderTime   int64         `json:"header_time"`   // milliseconds
		ResponseTime int64         `json:"response_time"` // milliseconds
	}
	httpCache struct {
		Size        int64       `json:"size"`
		Cold        bool        `json:"cold"`
		Hit         cacheReads  `json:"hit"`
		Stale       cacheReads  `json:"stale"`
		Updating    cacheReads  `json:"updating"`
		Revalidated cacheReads  `json:"revalidated"`
		Miss        cacheMisses `json:"miss"`
		Expired     cacheMisses `json:"expired"`
		Bypass      cacheMisses `json:"bypass"`
	}
	// cacheReads counts responses read from the cache.
	cacheReads struct {
		Responses int64 `json:"responses"`
		Bytes     int64 `json:"bytes"`
	}
	// cacheMisses counts responses read from the proxied server, and those of them written to the cache.
	cacheMisses struct {
		Responses        int64 `json:"responses"`
		Bytes            int64 `json:"bytes"`
		ResponsesWritten int64 `json:"responses_written"`
		BytesWritten     int64 `json:"bytes_written"`
	}
)

type (
	streamServerZone struct {
		Processing  int64 `json:"processing"`
		Connections int64 `json:"connections"`
		Sessions    struct {
			Class2xx int64 `json:"2xx"`
			Class4xx int64 `json:"4xx"`
			Class5xx int64 `json:"5xx"`
		} `json:"sessions"`
		Discarded int64 `json:"discarded"`
		Received  int64 `json:"received"`
		Sent      int64 `json:"sent"`
	}
	streamUpstream struct {
		Zone    string       `json:"zone"`
		Zombies int64        `json:"zombies"`
		Peers   []streamPeer `json:"peers"`
	}
	streamPeer struct {
		peer
		Connections int64 `json:"connections"`
	}
)

// peer is a server of an HTTP or stream upstream.
type peer struct {
	Server   string `json:"server"` // address
	Name     string `json:"name"`   // as in the NGINX configuration
	State    string `json:"state"`
	Active   int64  `json:"active"`
	Sent     int64  `json:"sent"`
	Received int64  `json:"received"`
	Downtime int64  `json:"downtime"` // milliseconds
}
