// SPDX-License-Identifier: GPL-3.0-or-later

package nats

// The response types hold the fields that the collector uses. NATS defines the responses in server/monitor.go, and
// AccountStat, the row of /accstatz, in server/events.go:
// https://github.com/nats-io/nats-server/blob/v2.10.24/server/monitor.go
// https://github.com/nats-io/nats-server/blob/v2.10.24/server/events.go

type healthzResponse struct {
	Status string `json:"status"` // "ok", "unavailable" or "error"
}

type varzResponse struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	Cluster    struct {
		Name string `json:"name"`
	} `json:"cluster"`
	Uptime           string            `json:"uptime"`
	Mem              int64             `json:"mem"`
	CPU              float64           `json:"cpu"`
	Connections      int               `json:"connections"`
	TotalConnections uint64            `json:"total_connections"`
	InMsgs           int64             `json:"in_msgs"`
	OutMsgs          int64             `json:"out_msgs"`
	InBytes          int64             `json:"in_bytes"`
	OutBytes         int64             `json:"out_bytes"`
	HTTPReqStats     map[string]uint64 `json:"http_req_stats"` // requests by endpoint path
}

type (
	accstatzResponse struct {
		Accounts []accountInfo `json:"account_statz"`
	}
	accountInfo struct {
		Account    string `json:"acc"`
		Conns      int    `json:"conns"`
		TotalConns int    `json:"total_conns"`
		LeafNodes  int    `json:"leafnodes"`
		NumSubs    uint32 `json:"num_subscriptions"`
		Sent       struct {
			Msgs  int64 `json:"msgs"`
			Bytes int64 `json:"bytes"`
		} `json:"sent"`
		Received struct {
			Msgs  int64 `json:"msgs"`
			Bytes int64 `json:"bytes"`
		} `json:"received"`
		SlowConsumers int64 `json:"slow_consumers"`
	}
)

type (
	routezResponse struct {
		Routes []routeInfo `json:"routes"`
	}
	routeInfo struct {
		ID       uint64 `json:"rid"`
		RemoteID string `json:"remote_id"`
		InMsgs   int64  `json:"in_msgs"`
		OutMsgs  int64  `json:"out_msgs"`
		InBytes  int64  `json:"in_bytes"`
		OutBytes int64  `json:"out_bytes"`
		NumSubs  uint32 `json:"subscriptions"`
	}
)

type (
	// The gateway maps are keyed by the name of the remote gateway.
	gatewayzResponse struct {
		Name             string                         `json:"name"`
		OutboundGateways map[string]remoteGatewayInfo   `json:"outbound_gateways"`
		InboundGateways  map[string][]remoteGatewayInfo `json:"inbound_gateways"`
	}
	remoteGatewayInfo struct {
		Connection *gatewayConnInfo `json:"connection"`
	}
	gatewayConnInfo struct {
		ID       uint64 `json:"cid"`
		Uptime   string `json:"uptime"`
		InMsgs   int64  `json:"in_msgs"`
		OutMsgs  int64  `json:"out_msgs"`
		InBytes  int64  `json:"in_bytes"`
		OutBytes int64  `json:"out_bytes"`
		NumSubs  uint32 `json:"subscriptions"`
	}
)

type (
	leafzResponse struct {
		LeafNodes []leafNodeInfo `json:"leafs"`
	}
	leafNodeInfo struct {
		Name     string `json:"name"` // name of the remote server, or its ID when it has no name
		Account  string `json:"account"`
		IP       string `json:"ip"`
		Port     int    `json:"port"`
		RTT      string `json:"rtt"`
		InMsgs   int64  `json:"in_msgs"`
		OutMsgs  int64  `json:"out_msgs"`
		InBytes  int64  `json:"in_bytes"`
		OutBytes int64  `json:"out_bytes"`
		NumSubs  uint32 `json:"subscriptions"`
	}
)

type jszResponse struct {
	Disabled  bool   `json:"disabled"`
	Streams   int    `json:"streams"`
	Consumers int    `json:"consumers"`
	Messages  uint64 `json:"messages"`
	Bytes     uint64 `json:"bytes"`
	Memory    uint64 `json:"memory"`
	Storage   uint64 `json:"storage"`
	API       struct {
		Total    uint64 `json:"total"`
		Errors   uint64 `json:"errors"`
		Inflight uint64 `json:"inflight"`
	} `json:"api"`
}
