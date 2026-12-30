// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"maps"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	snmpdiag "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/diagnostics"
	snmptopology "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_topology"
	snmptraps "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/reversedns"

	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/activemq"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/adaptecraid"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ap"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/apache"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/apcupsd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/azure_monitor"

	// _ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/as400" // Moved to ibm.d.plugin (requires CGO)
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/beanstalk"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/bind"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/boinc"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cassandra"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cato_networks"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ceph"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/chrony"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/clickhouse"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cloudwatch"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cockroachdb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/consul"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/coredns"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/couchbase"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/couchdb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dcgm"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dmcache"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dnsdist"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dnsmasq"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dnsmasq_dhcp"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dnsquery"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/docker"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/docker_engine"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dockerhub"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/dovecot"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/elasticsearch"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/envoy"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ethtool"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/exim"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/fail2ban"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/filecheck"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/fluentd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/freeradius"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/gearman"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/geth"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/hddtemp"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/hdfs"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/hpssa"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/httpcheck"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/icecast"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/intelgpu"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ioping"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ipfs"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/isc_dhcpd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/jetson"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/k8s_apiserver"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/k8s_kubelet"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/k8s_kubeproxy"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/k8s_state"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/lighttpd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/litespeed"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/logind"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/logstash"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/lvm"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/maxscale"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/megacli"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/memcached"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/meraki"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/modbus"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mongodb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/monit"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mysql"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nats"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nginx"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nginxplus"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nginxunit"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nginxvts"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nsd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ntpd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nvidia_smi"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nvme"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/opcua"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/openldap"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/openvpn"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/openvpn_status_log"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/oracledb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/panos"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/pgbouncer"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/phpdaemon"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/phpfpm"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/pihole"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/pika"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/ping"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/portcheck"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postfix"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/powerdns"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/powerdns_recursor"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/powerstore"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/powervault"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/prometheus"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/proxysql"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/pulsar"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/puppet"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rabbitmq"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redfish"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rethinkdb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/riakkv"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rspamd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/s7"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/s3check"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/samba"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smbios_memory"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/spigotmc"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/squid"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/squidlog"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/storcli"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/supervisord"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/systemdunits"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/tengine"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/testrandom"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/tomcat"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/tor"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/traefik"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/typesense"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/unbound"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/upsd"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/uwsgi"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/varnish"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vcsa"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vernemq"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vsphere"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/w1sensor"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/weblog"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/whoisquery"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/wireguard"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/x509check"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/yugabytedb"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/zfspool"
	_ "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/zookeeper"
)

// Services are the process services that collectors of one registry share.
type Services struct {
	// SNMPPublisher publishes SNMP diagnostics under the state directory.
	SNMPPublisher *snmpdiag.Publisher
	// PlanHistory is the postgres plan history journal stream.
	PlanHistory *postgres.PlanHistory
	// SessionHistory holds the mssql session history, one journal stream per job.
	SessionHistory *mssql.SessionHistory
}

// NewRegistry gives each Agent its own shared SNMP state and publisher, and its own postgres plan history and mssql
// session history.
func NewRegistry(stateDir string) (collectorapi.Registry, Services) {
	registry := maps.Clone(collectorapi.DefaultRegistry)

	// These collectors share SNMP state; wire them together here instead of
	// exposing package-global registries from the individual collector packages.
	deviceStore := ddsnmp.NewDeviceStore()
	trapEnrichment := snmptopology.NewTrapEnrichmentHandle()
	reverseDNS := reversedns.New(reversedns.Config{
		LookupTimeout: reversedns.DefaultLookupTimeout,
		PositiveTTL:   reversedns.DefaultPositiveTTL,
		NegativeTTL:   reversedns.DefaultNegativeTTL,
		MaxEntries:    reversedns.DefaultMaxEntries,
		MaxConcurrent: reversedns.DefaultMaxConcurrent,
	})

	publisher := snmpdiag.NewPublisher(deviceStore, stateDir)
	registry["snmp"] = snmp.Creator(deviceStore, publisher)
	registry["snmp_topology"] = snmptopology.Creator(deviceStore, trapEnrichment, reverseDNS, publisher)
	registry["snmp_traps"] = snmptraps.Creator(deviceStore, trapEnrichment, reverseDNS)

	planHistory := postgres.NewPlanHistory()
	registry["postgres"] = postgres.Creator(planHistory)

	sessionHistory := mssql.NewSessionHistory()
	registry["mssql"] = mssql.Creator(sessionHistory)

	services := Services{
		SNMPPublisher:  publisher,
		PlanHistory:    planHistory,
		SessionHistory: sessionHistory,
	}
	return registry, services
}
