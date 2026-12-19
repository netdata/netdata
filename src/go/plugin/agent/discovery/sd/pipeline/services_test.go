// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestServiceEngine_compose(t *testing.T) {
	// Config A:
	// - rule1: matches exactly Name == "mock1" and yields 1 config
	// - rule2: matches Name == "mock2" or "mock3" and yields 2 configs (YAML list)
	// - drop1: matches Name == "dropme" but has no config_template => hard drop (break)
	// - rule3: another rule matching Name == "mock3" to validate multi-rule aggregation
	configA := `
- id: "rule1"
  match: '{{ eq .Name "mock1" }}'
  config_template: |
    name: {{ .Name }}-1
- id: "rule2"
  match: '{{ or (eq .Name "mock2") (eq .Name "mock3") }}'
  config_template: |
    - name: {{ .Name }}-2
    - name: {{ .Name }}-3
- id: "drop1"
  match: '{{ eq .Name "dropme" }}'
- id: "rule3"
  match: '{{ eq .Name "mock3" }}'
  config_template: |
    - name: {{ .Name }}-4
`

	// Config B:
	// - drop3: matches Name == "mock3" with no template => hard drop (break)
	// - rule2/rule3 exist but must NOT be evaluated if drop3 matches
	configB := `
- id: "rule1"
  match: '{{ eq .Name "mock1" }}'
  config_template: |
    name: {{ .Name }}-1
- id: "drop3"
  match: '{{ eq .Name "mock3" }}'
- id: "rule2"
  match: '{{ or (eq .Name "mock2") (eq .Name "mock3") }}'
  config_template: |
    - name: {{ .Name }}-2
    - name: {{ .Name }}-3
- id: "rule3"
  match: '{{ eq .Name "mock3" }}'
  config_template: |
    - name: {{ .Name }}-4
`

	type tc struct {
		configYAML  string
		target      model.Target
		wantConfigs []confgroup.Config
	}

	tests := map[string]tc{
		"no rules match": {
			configYAML:  configA,
			target:      newMockTarget("nothing"),
			wantConfigs: nil,
		},
		"drop rule hit (no config_template)": {
			configYAML:  configA,
			target:      newMockTarget("dropme"),
			wantConfigs: nil,
		},
		"one rule -> one config": {
			configYAML: configA,
			target:     newMockTarget("mock1"),
			wantConfigs: []confgroup.Config{
				{"name": "mock1-1", "module": "rule1"},
			},
		},
		"one rule -> two configs (YAML list)": {
			configYAML: configA,
			target:     newMockTarget("mock2"),
			wantConfigs: []confgroup.Config{
				{"name": "mock2-2", "module": "rule2"},
				{"name": "mock2-3", "module": "rule2"},
			},
		},
		"multiple rules aggregated (no drop before)": {
			configYAML: configA,
			target:     newMockTarget("mock3"),
			wantConfigs: []confgroup.Config{
				{"name": "mock3-2", "module": "rule2"},
				{"name": "mock3-3", "module": "rule2"},
				{"name": "mock3-4", "module": "rule3"},
			},
		},
		"hard drop stops further evaluation": {
			configYAML:  configB,
			target:      newMockTarget("mock3"),
			wantConfigs: nil, // drop3 matches first => break => rule2/rule3 ignored
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var cfg []ServiceRuleConfig
			err := yaml.Unmarshal([]byte(test.configYAML), &cfg)
			require.NoErrorf(t, err, "yaml unmarshalling of services config")

			svr, err := newServiceEngine(cfg)
			require.NoErrorf(t, err, "service engine creation")

			assert.Equal(t, test.wantConfigs, svr.compose(test.target))
		})
	}
}

func TestServiceEngine_composeHTTPItems(t *testing.T) {
	tests := map[string]struct {
		configYAML  string
		target      model.Target
		wantConfigs []confgroup.Config
	}{
		"full job pass-through preserves module": {
			configYAML: `
- id: "passthrough"
  match: '{{ true }}'
  config_template: |
    {{ .Item | toYaml }}
`,
			target: &itemTarget{Item: map[string]any{
				"module": "nginx",
				"name":   "local",
				"url":    "http://127.0.0.1/stub_status",
			}},
			wantConfigs: []confgroup.Config{
				{"module": "nginx", "name": "local", "url": "http://127.0.0.1/stub_status"},
			},
		},
		"full job pass-through preserves numeric fields": {
			configYAML: `
- id: "passthrough"
  match: '{{ true }}'
  config_template: |
    {{ .Item | toYaml }}
`,
			target: &itemTarget{Item: map[string]any{
				"module": "httpcheck",
				"name":   "api",
				"url":    "http://127.0.0.1/health",
				"port":   float64(80),
			}},
			wantConfigs: []confgroup.Config{
				{"module": "httpcheck", "name": "api", "url": "http://127.0.0.1/health", "port": 80},
			},
		},
		"endpoint object fills module from rule id": {
			configYAML: `
- id: "httpcheck"
  match: '{{ hasKey .Item "url" }}'
  config_template: |
    name: {{ .Item.name }}
    url: {{ .Item.url }}
`,
			target: &itemTarget{Item: map[string]any{
				"name": "api",
				"url":  "http://127.0.0.1/health",
			}},
			wantConfigs: []confgroup.Config{
				{"module": "httpcheck", "name": "api", "url": "http://127.0.0.1/health"},
			},
		},
		"scalar endpoint string uses TUID": {
			configYAML: `
- id: "httpcheck"
  match: '{{ kindIs "string" .Item }}'
  config_template: |
    name: {{ .TUID }}
    url: {{ .Item }}
`,
			target: &itemTarget{Item: "http://127.0.0.1/health", tuid: "http_item_1"},
			wantConfigs: []confgroup.Config{
				{"module": "httpcheck", "name": "http_item_1", "url": "http://127.0.0.1/health"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var cfg []ServiceRuleConfig
			err := yaml.Unmarshal([]byte(test.configYAML), &cfg)
			require.NoErrorf(t, err, "yaml unmarshalling of services config")

			svr, err := newServiceEngine(cfg)
			require.NoErrorf(t, err, "service engine creation")

			assert.Equal(t, test.wantConfigs, svr.compose(test.target))
		})
	}
}

func TestStockTypesenseRulesPreserveAPIKeyAsString(t *testing.T) {
	tests := map[string]struct {
		file    string
		jobName string
		target  func(string) model.Target
	}{
		"docker": {
			file:    "docker.conf",
			jobName: "docker_typesense",
			target: func(apiKey string) model.Target {
				return &dockerStockTarget{
					Name:        "typesense",
					Image:       "typesense/typesense:latest",
					Command:     "typesense-server --api-key=" + apiKey,
					PrivatePort: "8108",
					Address:     "127.0.0.1:8108",
				}
			},
		},
		"network listener": {
			file:    "net_listeners.conf",
			jobName: "local",
			target: func(apiKey string) model.Target {
				return &netListenersStockTarget{
					Port:    "8108",
					Comm:    "typesense-server",
					Cmdline: "typesense-server --api-key=" + apiKey,
					Address: "127.0.0.1:8108",
				}
			},
		},
	}

	apiKeys := map[string]string{
		"ordinary":               "ordinary-key",
		"empty":                  "",
		"null":                   "null",
		"boolean":                "true",
		"number":                 "123",
		"flow collection":        "[abc]",
		"flow map":               "{key:value}",
		"quotes and backslashes": `quote"and\\backslash`,
		"secret reference":       "${file:/synthetic/typesense}",
		"escaped reference":      "$${env:VALUE}",
		"newline":                "line1\nline2",
		"trailing newline":       "line1\n",
		"structure injection":    "key\nextra:\n-	${env:VALUE}",
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join("../../../../go.d/config/go.d/sd", test.file)
			bs, err := os.ReadFile(path)
			require.NoError(t, err)

			var cfg Config
			require.NoError(t, yaml.Unmarshal(bs, &cfg))

			var typesenseRule ServiceRuleConfig
			for _, rule := range cfg.Services {
				if rule.ID == "typesense" {
					typesenseRule = rule
					break
				}
			}
			require.Equal(t, "typesense", typesenseRule.ID)

			svr, err := newServiceEngine([]ServiceRuleConfig{typesenseRule})
			require.NoError(t, err)

			for keyName, apiKey := range apiKeys {
				t.Run(keyName, func(t *testing.T) {
					configs := svr.compose(test.target(apiKey))
					require.Len(t, configs, 1)
					assert.Equal(t, []confgroup.Config{{
						"module": "typesense", "name": test.jobName,
						"url": "http://127.0.0.1:8108", "api_key": apiKey,
					}}, configs)
				})
			}
		})
	}
}

// Discovery creates one target per port, and every port of a container or a
// process has the same image, command name and command line. A stock rule that
// can match without a port condition therefore creates a job for every port of
// the service, and only one of them serves what the collector reads.
func TestStockRulesMatchOnlyTheCollectorPort(t *testing.T) {
	// A port a container publishes besides the ports its image exposes.
	const publishedPort = "443"

	tests := map[string]struct {
		file string
		// Jobs of other modules are left out: some rules match a port number
		// alone, such as the exporter rule on well-known exporter ports.
		modules  []string
		targets  []model.Target
		wantJobs map[string][]string // port: "module/name" of each job
	}{
		// Docker: the ports each image exposes, from its image config (linux/amd64).
		"docker apache (httpd)": {
			file:     "docker.conf",
			modules:  []string{"apache"},
			targets:  stockContainerTargets("web", "httpd:2.4", "httpd-foreground", "80", publishedPort),
			wantJobs: map[string][]string{"80": {"apache/docker_web"}},
		},
		"docker apache (bitnami)": {
			file:     "docker.conf",
			modules:  []string{"apache"},
			targets:  stockContainerTargets("web", "bitnamilegacy/apache:latest", "/opt/bitnami/scripts/apache/run.sh", "8080", "8443"),
			wantJobs: map[string][]string{"8080": {"apache/docker_web"}},
		},
		"docker beanstalk": {
			file:     "docker.conf",
			modules:  []string{"beanstalk"},
			targets:  stockContainerTargets("queue", "schickling/beanstalkd:latest", "beanstalkd -p 11300", "11300", publishedPort),
			wantJobs: map[string][]string{"11300": {"beanstalk/docker_queue"}},
		},
		"docker boinc": {
			file:     "docker.conf",
			modules:  []string{"boinc"},
			targets:  stockContainerTargets("boinc", "boinc/client:latest", "start-boinc.sh", "31416", publishedPort),
			wantJobs: map[string][]string{"31416": {"boinc/docker_boinc"}},
		},
		"docker cockroachdb": {
			file:     "docker.conf",
			modules:  []string{"cockroachdb"},
			targets:  stockContainerTargets("crdb", "cockroachdb/cockroach:latest", "/cockroach/cockroach.sh start-single-node --insecure", "8080", "26257"),
			wantJobs: map[string][]string{"8080": {"cockroachdb/docker_crdb"}},
		},
		"docker consul": {
			file:     "docker.conf",
			modules:  []string{"consul"},
			targets:  stockContainerTargets("consul", "hashicorp/consul:latest", "docker-entrypoint.sh agent -dev -client 0.0.0.0", "8300", "8301", "8302", "8500", "8600"),
			wantJobs: map[string][]string{"8500": {"consul/docker_consul"}},
		},
		"docker coredns": {
			file:    "docker.conf",
			modules: []string{"coredns"},
			// The image exposes only 53; the metrics port 9153 needs --expose or -p.
			targets:  stockContainerTargets("dns", "coredns/coredns:latest", "/coredns -conf /Corefile", "53", "9153"),
			wantJobs: map[string][]string{"9153": {"coredns/docker_dns"}},
		},
		"docker couchbase": {
			file:    "docker.conf",
			modules: []string{"couchbase"},
			targets: stockContainerTargets("cb", "couchbase:latest", "/entrypoint.sh couchbase-server",
				"8091", "8092", "8093", "8094", "8095", "8096", "8097", "9123", "11207", "11210", "11280",
				"18091", "18092", "18093", "18094", "18095", "18096", "18097"),
			wantJobs: map[string][]string{"8091": {"couchbase/docker_cb"}},
		},
		"docker couchdb": {
			file:     "docker.conf",
			modules:  []string{"couchdb"},
			targets:  stockContainerTargets("couch", "couchdb:latest", "tini -- /docker-entrypoint.sh /opt/couchdb/bin/couchdb", "4369", "5984", "9100"),
			wantJobs: map[string][]string{"5984": {"couchdb/docker_couch"}},
		},
		"docker dovecot": {
			file:    "docker.conf",
			modules: []string{"dovecot"},
			// The image does not expose the old_stats port 24242; the operator does.
			targets:  stockContainerTargets("mail", "dovecot/dovecot:2.3-latest", "/usr/sbin/dovecot -F", "24", "110", "143", "587", "990", "993", "4190", "24242"),
			wantJobs: map[string][]string{"24242": {"dovecot/docker_mail"}},
		},
		"docker elasticsearch": {
			file:     "docker.conf",
			modules:  []string{"elasticsearch"},
			targets:  stockContainerTargets("es", "elasticsearch:8.17.0", "/bin/tini -- /usr/local/bin/docker-entrypoint.sh eswrapper", "9200", "9300"),
			wantJobs: map[string][]string{"9200": {"elasticsearch/docker_es"}},
		},
		"docker opensearch": {
			file:     "docker.conf",
			modules:  []string{"elasticsearch"},
			targets:  stockContainerTargets("os", "opensearchproject/opensearch:latest", "./opensearch-docker-entrypoint.sh opensearch", "9200", "9300", "9600", "9650"),
			wantJobs: map[string][]string{"9200": {"elasticsearch/docker_os"}},
		},
		"docker lighttpd": {
			file:     "docker.conf",
			modules:  []string{"lighttpd"},
			targets:  stockContainerTargets("web", "sebp/lighttpd:latest", "start.sh", "80", publishedPort),
			wantJobs: map[string][]string{"80": {"lighttpd/docker_web"}},
		},
		"docker maxscale": {
			file:     "docker.conf",
			modules:  []string{"maxscale"},
			targets:  stockContainerTargets("mxs", "mariadb/maxscale:latest", "/usr/bin/tini -- docker-entrypoint.sh maxscale -d -U maxscale -lstdout", "3306", "8989"),
			wantJobs: map[string][]string{"8989": {"maxscale/docker_mxs"}},
		},
		"docker mysql": {
			file:     "docker.conf",
			modules:  []string{"mysql"},
			targets:  stockContainerTargets("db", "mysql:8.4", "docker-entrypoint.sh mysqld", "3306", "33060"),
			wantJobs: map[string][]string{"3306": {"mysql/docker_db"}},
		},
		"docker nginx": {
			file:    "docker.conf",
			modules: []string{"nginx"},
			targets: stockContainerTargets("web", "nginx:latest", "/docker-entrypoint.sh nginx -g 'daemon off;'", "80", publishedPort),
			wantJobs: map[string][]string{
				"80": {"nginx/docker_web", "nginx/docker_web", "nginx/docker_web", "nginx/docker_web"},
			},
		},
		"docker nginxunit": {
			file:    "docker.conf",
			modules: []string{"nginxunit"},
			// The image exposes no ports: 80 is an application listener, 8000 the control API.
			targets:  stockContainerTargets("unit", "nginx/unit:latest", "/usr/local/bin/docker-entrypoint.sh unitd --no-daemon", "80", "8000"),
			wantJobs: map[string][]string{"8000": {"nginxunit/docker_unit"}},
		},
		"docker pika": {
			file:     "docker.conf",
			modules:  []string{"pika"},
			targets:  stockContainerTargets("pika", "pikadb/pika:latest", "/pika/bin/pika -c /pika/conf/pika.conf", "9221", publishedPort),
			wantJobs: map[string][]string{"9221": {"pika/docker_pika"}},
		},
		"docker proxysql": {
			file:    "docker.conf",
			modules: []string{"proxysql"},
			// The image exposes no ports: 6032 is the admin interface, 6033 the client port.
			targets:  stockContainerTargets("proxy", "proxysql/proxysql:latest", "proxysql -f -D /var/lib/proxysql", "6032", "6033"),
			wantJobs: map[string][]string{"6032": {"proxysql/docker_proxy"}},
		},
		"docker rabbitmq": {
			file:    "docker.conf",
			modules: []string{"rabbitmq"},
			targets: stockContainerTargets("mq", "rabbitmq:4-management", "docker-entrypoint.sh rabbitmq-server",
				"4369", "5671", "5672", "15671", "15672", "15691", "15692", "25672"),
			wantJobs: map[string][]string{"15672": {"rabbitmq/docker_mq"}},
		},
		"docker squid": {
			file:     "docker.conf",
			modules:  []string{"squid"},
			targets:  stockContainerTargets("proxy", "ubuntu/squid:latest", "entrypoint.sh -f /etc/squid/squid.conf -NYC", "3128", publishedPort),
			wantJobs: map[string][]string{"3128": {"squid/docker_proxy"}},
		},
		"docker tengine": {
			file:     "docker.conf",
			modules:  []string{"tengine"},
			targets:  stockContainerTargets("web", "axizdkr/tengine:latest", "nginx -g 'daemon off;'", "80", "443"),
			wantJobs: map[string][]string{"80": {"tengine/docker_web"}},
		},
		"docker tomcat": {
			file:     "docker.conf",
			modules:  []string{"tomcat"},
			targets:  stockContainerTargets("app", "bitnamilegacy/tomcat:latest", "/opt/bitnami/scripts/tomcat/run.sh", "8009", "8080"),
			wantJobs: map[string][]string{"8080": {"tomcat/docker_app"}},
		},
		"docker typesense": {
			file:    "docker.conf",
			modules: []string{"typesense"},
			// 8107 is the peering port of a cluster node.
			targets:  stockContainerTargets("search", "typesense/typesense:29.0", "/opt/typesense-server --data-dir /data --api-key=xyz", "8107", "8108"),
			wantJobs: map[string][]string{"8108": {"typesense/docker_search"}},
		},
		"docker vernemq": {
			file:    "docker.conf",
			modules: []string{"vernemq"},
			targets: stockContainerTargets("mqtt", "vernemq/vernemq:latest", "start_vernemq",
				"1883", "4369", "8080", "8883", "8888", "9100", "9101", "9102", "9103", "9104", "9105", "9106", "9107",
				"9108", "9109", "44053"),
			wantJobs: map[string][]string{"8888": {"vernemq/docker_mqtt"}},
		},
		"docker zookeeper": {
			file:     "docker.conf",
			modules:  []string{"zookeeper"},
			targets:  stockContainerTargets("zk", "bitnamilegacy/zookeeper:latest", "/opt/bitnami/scripts/zookeeper/run.sh", "2181", "2888", "3888", "8080"),
			wantJobs: map[string][]string{"2181": {"zookeeper/docker_zk"}},
		},

		// Network listeners: the ports each service listens on by default.
		"network listener couchbase": {
			file: "net_listeners.conf",
			// Couchbase runs its own memcached process.
			modules: []string{"couchbase", "memcached"},
			targets: slices.Concat(
				stockListenerTargets("beam.smp", "/opt/couchbase/lib/erlang/erts-13.2/bin/beam.smp -A 16 -- -root /opt/couchbase/lib/erlang -progname erl -- -home /opt/couchbase", "8091", "8092", "18091", "18092", "21100"),
				stockListenerTargets("memcached", "/opt/couchbase/bin/memcached -C /opt/couchbase/var/lib/couchbase/config/memcached.json", "11207", "11210", "11280"),
				stockListenerTargets("cbq-engine", "/opt/couchbase/bin/cbq-engine --datastore=http://127.0.0.1:8091", "8093", "18093"),
				stockListenerTargets("cbft", "/opt/couchbase/bin/cbft -cfg=metakv -server=http://127.0.0.1:8091", "8094", "18094"),
				stockListenerTargets("prometheus", "/opt/couchbase/bin/prometheus --config.file /opt/couchbase/var/lib/couchbase/config/prometheus.yml", "9123"),
				stockListenerTargets("indexer", "/opt/couchbase/bin/indexer -adminPort=9100", "9100", "9101", "9102", "9105"),
			),
			wantJobs: map[string][]string{"8091": {"couchbase/local"}},
		},
		"network listener couchdb": {
			file:    "net_listeners.conf",
			modules: []string{"couchdb"},
			targets: slices.Concat(
				stockListenerTargets("beam.smp", "/opt/couchdb/bin/../erts-14.2/bin/beam.smp -K true -A 16 -- -root /opt/couchdb/bin/.. -progname couchdb -- -home /opt/couchdb", "5984", "9100"),
				stockListenerTargets("epmd", "/opt/couchdb/bin/../erts-14.2/bin/epmd -daemon", "4369"),
			),
			wantJobs: map[string][]string{"5984": {"couchdb/local"}},
		},
		"network listener elasticsearch": {
			file:     "net_listeners.conf",
			modules:  []string{"elasticsearch"},
			targets:  stockListenerTargets("java", "/usr/share/elasticsearch/jdk/bin/java -Des.path.home=/usr/share/elasticsearch -cp /usr/share/elasticsearch/lib/* org.elasticsearch.bootstrap.Elasticsearch", "9200", "9300"),
			wantJobs: map[string][]string{"9200": {"elasticsearch/local"}},
		},
		"network listener opensearch": {
			file:    "net_listeners.conf",
			modules: []string{"elasticsearch"},
			targets: slices.Concat(
				stockListenerTargets("java", "/usr/share/opensearch/jdk/bin/java -Dopensearch.path.home=/usr/share/opensearch -cp /usr/share/opensearch/lib/* org.opensearch.bootstrap.OpenSearch", "9200", "9300", "9600"),
				stockListenerTargets("java", "/usr/share/opensearch/jdk/bin/java -cp /usr/share/opensearch/performance-analyzer-rca/lib/* org.opensearch.performanceanalyzer.PerformanceAnalyzerApp", "9650"),
			),
			wantJobs: map[string][]string{"9200": {"elasticsearch/local"}},
		},
		"network listener maxscale": {
			file:    "net_listeners.conf",
			modules: []string{"maxscale"},
			// 4006 and 4008 are the listeners of the default configuration.
			targets:  stockListenerTargets("maxscale", "/usr/bin/maxscale", "4006", "4008", "8989"),
			wantJobs: map[string][]string{"8989": {"maxscale/local"}},
		},
		"network listener memcached": {
			file:     "net_listeners.conf",
			modules:  []string{"memcached"},
			targets:  stockListenerTargets("memcached", "/usr/bin/memcached -m 64 -p 11211 -u memcache", "11211"),
			wantJobs: map[string][]string{"11211": {"memcached/local"}},
		},
		"network listener memcached on another port": {
			file:     "net_listeners.conf",
			modules:  []string{"memcached"},
			targets:  stockListenerTargets("memcached", "/usr/bin/memcached -m 64 -p 11212 -u memcache", "11212"),
			wantJobs: map[string][]string{"11212": {"memcached/local"}},
		},
		"network listener mysql": {
			file:    "net_listeners.conf",
			modules: []string{"mysql"},
			// MySQL 8 serves the X Protocol on 33060 by default.
			targets:  stockListenerTargets("mysqld", "/usr/sbin/mysqld", "3306", "33060"),
			wantJobs: map[string][]string{"3306": {"mysql/local", "mysql/local"}},
		},
		"network listener mysql on another port": {
			file:    "net_listeners.conf",
			modules: []string{"mysql"},
			// 33061 is the group replication port by convention, 33062 the administrative connection port.
			targets:  stockListenerTargets("mysqld", "/usr/sbin/mysqld --port=3307", "3307", "33060", "33061", "33062"),
			wantJobs: map[string][]string{"3307": {"mysql/local", "mysql/local"}},
		},
		"network listener mariadb on another port": {
			file:     "net_listeners.conf",
			modules:  []string{"mysql"},
			targets:  stockListenerTargets("mariadbd", "/usr/sbin/mariadbd --port=3307", "3307"),
			wantJobs: map[string][]string{"3307": {"mysql/local", "mysql/local"}},
		},
		"network listener openldap": {
			file:     "net_listeners.conf",
			modules:  []string{"openldap"},
			targets:  stockListenerTargets("slapd", "/usr/sbin/slapd -h ldap:/// ldaps:/// ldapi:///", "389", "636"),
			wantJobs: map[string][]string{"389": {"openldap/local"}},
		},
		"network listener openldap on another port": {
			file:     "net_listeners.conf",
			modules:  []string{"openldap"},
			targets:  stockListenerTargets("slapd", "/usr/sbin/slapd -h ldap://:3890/ ldaps:///", "3890", "636"),
			wantJobs: map[string][]string{"3890": {"openldap/local"}},
		},
		"network listener proxysql": {
			file:     "net_listeners.conf",
			modules:  []string{"proxysql"},
			targets:  stockListenerTargets("proxysql", "/usr/bin/proxysql -c /etc/proxysql.cnf", "6032", "6033"),
			wantJobs: map[string][]string{"6032": {"proxysql/local"}},
		},
		"network listener rabbitmq": {
			file:    "net_listeners.conf",
			modules: []string{"rabbitmq"},
			targets: stockListenerTargets("beam.smp", "/usr/lib/erlang/erts-15.2/bin/beam.smp -W w -- -root /usr/lib/erlang -progname erl -- -home /var/lib/rabbitmq -- -noshell -noinput -s rabbit boot",
				"4369", "5671", "5672", "15671", "15672", "15691", "15692", "25672"),
			wantJobs: map[string][]string{"15672": {"rabbitmq/local"}},
		},
		"network listener redis": {
			file:    "net_listeners.conf",
			modules: []string{"redis"},
			// 16379 is the cluster bus of a node in cluster mode.
			targets:  stockListenerTargets("redis-server", "/usr/bin/redis-server 127.0.0.1:6379 [cluster]", "6379", "16379"),
			wantJobs: map[string][]string{"6379": {"redis/local"}},
		},
		"network listener redis on another port": {
			file:     "net_listeners.conf",
			modules:  []string{"redis"},
			targets:  stockListenerTargets("redis-server", "/usr/bin/redis-server 127.0.0.1:6380", "6380"),
			wantJobs: map[string][]string{"6380": {"redis/local"}},
		},
		"network listener redis sentinel": {
			file:     "net_listeners.conf",
			modules:  []string{"redis"},
			targets:  stockListenerTargets("redis-server", "/usr/bin/redis-server *:26379 [sentinel]", "26379"),
			wantJobs: map[string][]string{},
		},
		"network listener zookeeper": {
			file:    "net_listeners.conf",
			modules: []string{"zookeeper"},
			targets: slices.Concat(
				stockListenerTargets("java", "/usr/bin/java -cp /apache-zookeeper-3.9.3-bin/lib/zookeeper-3.9.3.jar:/conf org.apache.zookeeper.server.quorum.QuorumPeerMain /conf/zoo.cfg", "2181", "2888", "3888", "8080"),
				// Kafka 3.x has the ZooKeeper jars on its command line.
				stockListenerTargets("java", "/usr/bin/java -cp /opt/kafka/libs/kafka_2.13-3.9.0.jar:/opt/kafka/libs/zookeeper-3.8.4.jar kafka.Kafka /opt/kafka/config/server.properties", "9092", "9093"),
			),
			wantJobs: map[string][]string{"2181": {"zookeeper/local"}},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			bs, err := os.ReadFile(filepath.Join("../../../../go.d/config/go.d/sd", test.file))
			require.NoError(t, err)

			var cfg Config
			require.NoError(t, yaml.Unmarshal(bs, &cfg))

			// All rules of the file, as the pipeline runs them.
			svr, err := newServiceEngine(cfg.Services)
			require.NoError(t, err)

			got := make(map[string][]string)
			for _, tgt := range test.targets {
				port := stockTargetPort(tgt)
				for _, job := range svr.compose(tgt) {
					if slices.Contains(test.modules, job.Module()) {
						got[port] = append(got[port], job.Module()+"/"+job.Name())
					}
				}
			}

			assert.Equal(t, test.wantJobs, got)
		})
	}
}

type itemTarget struct {
	model.Base
	Item any
	tuid string
}

func (t itemTarget) TUID() string {
	if t.tuid != "" {
		return t.tuid
	}
	return "item"
}

func (t itemTarget) Hash() uint64 { return 1 }

// dockerStockTarget has the fields of a docker discoverer target, so every rule
// of the stock docker.conf can run against it.
type dockerStockTarget struct {
	model.Base

	ID            string
	Name          string
	Image         string
	Command       string
	Labels        map[string]any
	PrivatePort   string
	PublicPort    string
	PublicPortIP  string
	PortProtocol  string
	NetworkMode   string
	NetworkDriver string
	IPAddress     string
	Address       string
}

func (t *dockerStockTarget) TUID() string { return t.Name + "_" + t.PrivatePort }
func (t *dockerStockTarget) Hash() uint64 { return 1 }

// netListenersStockTarget has the fields of a net_listeners discoverer target,
// so every rule of the stock net_listeners.conf can run against it.
type netListenersStockTarget struct {
	model.Base

	Protocol  string
	IPAddress string
	Port      string
	Comm      string
	Cmdline   string
	Address   string
}

func (t *netListenersStockTarget) TUID() string { return t.Comm + "_" + t.Port }
func (t *netListenersStockTarget) Hash() uint64 { return 1 }

// stockContainerTargets returns the targets of one container on a bridge network,
// one for each port, as the docker discoverer builds them.
func stockContainerTargets(name, image, command string, ports ...string) []model.Target {
	var targets []model.Target
	for _, port := range ports {
		targets = append(targets, &dockerStockTarget{
			Name:         name,
			Image:        image,
			Command:      command,
			PrivatePort:  port,
			PortProtocol: "tcp",
			NetworkMode:  "bridge",
			IPAddress:    "172.17.0.2",
			Address:      "172.17.0.2:" + port,
		})
	}
	return targets
}

// stockListenerTargets returns the targets of one process, one for each TCP port
// it listens on, as the net_listeners discoverer builds them.
func stockListenerTargets(comm, cmdline string, ports ...string) []model.Target {
	var targets []model.Target
	for _, port := range ports {
		targets = append(targets, &netListenersStockTarget{
			Protocol:  "TCP",
			IPAddress: "127.0.0.1",
			Port:      port,
			Comm:      comm,
			Cmdline:   cmdline,
			Address:   "127.0.0.1:" + port,
		})
	}
	return targets
}

func stockTargetPort(tgt model.Target) string {
	switch tgt := tgt.(type) {
	case *dockerStockTarget:
		return tgt.PrivatePort
	case *netListenersStockTarget:
		return tgt.Port
	default:
		panic(fmt.Sprintf("unexpected target type %T", tgt))
	}
}
