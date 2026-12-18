// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"encoding/json"
	"fmt"
)

const (
	urlPathAPIWhoami      = "/api/whoami"
	urlPathAPIDefinitions = "/api/definitions"
	urlPathAPIOverview    = "/api/overview"
	urlPathAPINodes       = "/api/nodes"
	urlPathAPIVhosts      = "/api/vhosts"
	urlPathAPIQueues      = "/api/queues"
)

type apiWhoamiResp struct {
	Name string        `json:"name"`
	Tags apiWhoamiTags `json:"tags"`
}

type apiWhoamiTags []string

func (a *apiWhoamiTags) UnmarshalJSON(data []byte) error {
	var multi []string
	if err := json.Unmarshal(data, &multi); err == nil {
		*a = multi
		return nil
	}

	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*a = []string{single}
		return nil
	}
	return fmt.Errorf("unexpected whoami tags format")
}

type apiDefinitionsResp struct {
	GlobalParams []struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	} `json:"global_parameters"`
}

// https://www.rabbitmq.com/monitoring.html#cluster-wide-metrics
type apiOverviewResp struct {
	ObjectTotals struct {
		Consumers   int64 `json:"consumers"`
		Queues      int64 `json:"queues"`
		Exchanges   int64 `json:"exchanges"`
		Connections int64 `json:"connections"`
		Channels    int64 `json:"channels"`
	} `json:"object_totals"`
	ChurnRates struct {
		ChannelClosed     int64 `json:"channel_closed"`
		ChannelCreated    int64 `json:"channel_created"`
		ConnectionClosed  int64 `json:"connection_closed"`
		ConnectionCreated int64 `json:"connection_created"`
		QueueCreated      int64 `json:"queue_created"`
		QueueDeclared     int64 `json:"queue_declared"`
		QueueDeleted      int64 `json:"queue_deleted"`
	} `json:"churn_rates"`
	QueueTotals struct {
		MessagesReady          int64 `json:"messages_ready"`
		MessagesUnacknowledged int64 `json:"messages_unacknowledged"`
	} `json:"queue_totals"`
	MessageStats apiMessageStats `json:"message_stats"`
}

// https://www.rabbitmq.com/monitoring.html#node-metrics
type (
	apiNodeResp struct {
		Name          string           `json:"name"`
		OsPid         string           `json:"os_pid"`
		Partitions    []string         `json:"partitions"` // network partitions https://www.rabbitmq.com/docs/partitions#detecting
		FDUsed        int64            `json:"fd_used"`
		MemUsed       int64            `json:"mem_used"`
		SocketsUsed   int64            `json:"sockets_used"`
		ProcUsed      int64            `json:"proc_used"`
		DiskFree      int64            `json:"disk_free"`
		RunQueue      int64            `json:"run_queue"`
		Uptime        int64            `json:"uptime"`
		Running       bool             `json:"running"`
		MemAlarm      bool             `json:"mem_alarm"`
		DiskFreeAlarm bool             `json:"disk_free_alarm"`
		ClusterLinks  []apiClusterPeer `json:"cluster_links"`
	}
	apiClusterPeer struct {
		Name      string `json:"name"`
		RecvBytes int64  `json:"recv_bytes"`
		SendBytes int64  `json:"send_bytes"`
	}
)

type apiVhostResp struct {
	Name                   string            `json:"name"`
	ClusterState           map[string]string `json:"cluster_state"`
	MessagesReady          int64             `json:"messages_ready"`
	MessagesUnacknowledged int64             `json:"messages_unacknowledged"`
	MessageStats           apiMessageStats   `json:"message_stats"`
}

// https://www.rabbitmq.com/monitoring.html#queue-metrics
type apiQueueResp struct {
	Name                   string          `json:"name"`
	Node                   string          `json:"node"`
	Vhost                  string          `json:"vhost"`
	Type                   string          `json:"type"`
	State                  string          `json:"state"`
	IdleSince              *any            `json:"idle_since"`
	MessagesReady          int64           `json:"messages_ready"`
	MessagesUnacknowledged int64           `json:"messages_unacknowledged"`
	MessagesPagedOut       int64           `json:"messages_paged_out"`
	MessagesPersistent     int64           `json:"messages_persistent"`
	MessageStats           apiMessageStats `json:"message_stats"`
}

// https://rawcdn.githack.com/rabbitmq/rabbitmq-server/v3.11.5/deps/rabbitmq_management/priv/www/api/index.html
type apiMessageStats struct {
	Ack              int64 `json:"ack"`
	Publish          int64 `json:"publish"`
	PublishIn        int64 `json:"publish_in"`
	PublishOut       int64 `json:"publish_out"`
	Confirm          int64 `json:"confirm"`
	Deliver          int64 `json:"deliver"`
	DeliverNoAck     int64 `json:"deliver_no_ack"`
	Get              int64 `json:"get"`
	GetEmpty         int64 `json:"get_empty"`
	GetNoAck         int64 `json:"get_no_ack"`
	DeliverGet       int64 `json:"deliver_get"`
	Redeliver        int64 `json:"redeliver"`
	ReturnUnroutable int64 `json:"return_unroutable"`
}
