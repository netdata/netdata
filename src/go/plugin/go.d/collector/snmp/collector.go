// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"

	"github.com/netdata/gosnmp"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp/ddsnmpcollector"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/diagnostics"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pinger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
)

//go:embed "config_schema.json"
var configSchema string

// Creator constructs registration with explicit SNMP-family dependencies.
func Creator(store *ddsnmp.DeviceStore, publisher *diagnostics.Publisher) collectorapi.Creator {
	if store == nil {
		panic("snmp Creator requires a non-nil device store")
	}
	return collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		Create:             func() collectorapi.CollectorV1 { c := New(store); c.diagnosticPublisher = publisher; return c },
		Config:             func() any { return &Config{} },
		JobConfigLifecycle: newSNMPJobConfigLifecycle(store, publisher),
		SharedFunctions:    snmpMethods,
		MethodHandler:      snmpFunctionHandler,
	}
}

func defaultConfig() Config {
	return Config{
		CreateVnode:              true,
		VnodeDeviceDownThreshold: 3,
		Community:                "public",
		Options: OptionsConfig{
			Port:           161,
			Retries:        1,
			Timeout:        5,
			Version:        gosnmp.Version2c.String(),
			MaxOIDs:        20,
			MaxRepetitions: 25,
		},
		User: UserConfig{
			SecurityLevel: "authPriv",
			AuthProto:     "sha512",
			PrivProto:     "aes192c",
		},
		Ping: PingConfig{
			Enabled: true,
			ProbeConfig: pinger.ProbeConfig{
				Privileged: true,
				Packets:    3,
				Interval:   confopt.Duration(time.Millisecond * 100),
				Network:    "ip",
			},
		},
	}
}

// New returns an SNMP collector using the provided SNMP-family device store.
func New(store *ddsnmp.DeviceStore) *Collector {
	if store == nil {
		panic("snmp New requires a non-nil device store")
	}
	c := &Collector{
		Config: defaultConfig(),
		normal: &normalDiagnostics{},
		now:    time.Now,

		charts:               &collectorapi.Charts{},
		seenScalarMetrics:    make(map[string]*metricChartState),
		tableMetricCharts:    make(map[string]*metricChartState),
		seenProfiles:         make(map[string]bool),
		deviceStore:          store,
		deviceLifecycleStore: store,

		ifaceCache: newIfaceCache(),
		licensing:  newLicensingIntegration(),

		newPinger: pinger.New,
		newDdSnmpColl: func(cfg ddsnmpcollector.Config) ddCollector {
			return ddsnmpcollector.New(cfg)
		},
	}

	c.newSnmpClient = func(cfg gosnmp.Config) (snmputils.Session, error) { return newSNMPSession(cfg, c.Logger) }

	c.funcRouter = newFuncRouter(c.ifaceCache)
	c.licensing.registerFunction(c.funcRouter)

	return c
}

type (
	Collector struct {
		collectorapi.Base
		normal              *normalDiagnostics
		diagnosticPublisher *diagnostics.Publisher
		normalWriter        *diagnostics.NormalWriter
		Config              `yaml:",inline" json:""`

		vnode           *vnodes.VirtualNode
		configuredVnode *vnodes.VirtualNode

		charts                   *collectorapi.Charts
		seenScalarMetrics        map[string]*metricChartState
		tableMetricCharts        map[string]*metricChartState
		seenProfiles             map[string]bool
		staleCharts              map[string]struct{} // charts of the state replaced by the last rebuild
		deviceStore              *ddsnmp.DeviceStore
		deviceLifecycleStore     deviceLifecycleStore
		deviceWriter             *ddsnmp.DeviceWriter
		deviceLifecycleMu        sync.Mutex
		deviceLifecycleOwner     string
		deviceLifecycleInfo      ddsnmp.DeviceLifecycleInfo
		deviceLifecycleStatus    ddsnmp.DeviceLifecycleStatus
		deviceCollectionFailures ddsnmp.CollectionFailures
		deviceLifecyclePending   *ddsnmp.DeviceConnectionInfo
		deviceLifecycleManaged   bool
		deviceLifecycleCommitted bool

		ifaceCache *ifaceCache // interface metrics cache for functions
		licensing  *licensingIntegration
		bgp        *bgpIntegration // BGP metric normalization and function state
		funcRouter *funcRouter     // function router for method handlers

		pingClient pinger.Client
		newPinger  func(pinger.Config, *logger.Logger) (pinger.Client, error)

		// snmpSession is the connection the collector owns; snmpClient is the
		// request path to it, wrapped while a normal-diagnostics attempt records.
		snmpSession   snmputils.Session
		snmpClient    snmputils.Client
		newSnmpClient func(gosnmp.Config) (snmputils.Session, error)

		ddSnmpColl    ddCollector
		newDdSnmpColl func(ddsnmpcollector.Config) ddCollector

		sysInfo                       *snmputils.SysInfo
		snmpProfiles                  []*ddsnmp.Profile
		initialized                   bool
		devicePublished               bool // the current device state has been published
		publishedProfileInputRevision uint64
		now                           func() time.Time
		nextSysInfoCheck              time.Time
		rebuildPending                bool

		adjMaxRepetitions uint32

		disableBulkWalk bool
	}
	ddCollector interface {
		Collect(ctx context.Context) ([]*ddsnmp.ProfileMetrics, error)
		CollectDeviceMetadata(ctx context.Context) (map[string]ddsnmp.MetaTag, error)
		PreparedDeviceMetadata() map[string]ddsnmp.MetaTag
		ProfileInputRevision() uint64
	}
	metricChartState struct {
		chart      *collectorapi.Chart
		dimensions map[string]bool
	}
)

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) (err error) {
	c.beginDeviceLifecycle()
	defer func() {
		if recovered := recover(); recovered != nil {
			c.recordDeviceLifecycle(
				ddsnmp.DeviceLifecyclePhaseInit,
				ddsnmp.DeviceLifecycleOutcomeFailed,
			)
			panic(recovered)
		}
		c.completeDeviceLifecycle(ddsnmp.DeviceLifecyclePhaseInit, err)
	}()

	if err := c.validateConfig(); err != nil {
		return lifecycleFailureError(
			fmt.Errorf("config validation failed: %v", err),
			err,
			"configuration",
			"invalid_configuration",
		)
	}

	if c.createsDeviceVnode() && c.VnodeDeviceDownThreshold < 1 {
		c.Warningf(
			"vnode_device_down_threshold is below 1, using the default %d so that the device vnode has a stale period",
			defaultConfig().VnodeDeviceDownThreshold,
		)
	}

	if _, err := c.configuredSNMPClient(); err != nil {
		return lifecycleFailureError(
			fmt.Errorf("failed to initialize SNMP client: %v", err),
			err,
			"client",
			"invalid_configuration",
		)
	}

	if c.PingOnly || c.Ping.Enabled {
		pr, err := c.initPinger()
		if err != nil {
			return lifecycleFailureError(fmt.Errorf("failed to initialize ping client: %v", err), err, "ping", "")
		}
		c.pingClient = pr
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) (err error) {
	c.beginNormalAttempt("check")
	defer func() { c.finishNormalAttempt(err, nil) }()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = snmputils.WithFailureDetail(fmt.Errorf("SNMP check interrupted"), snmputils.Failure{
				Reason: "panic",
			})
			c.recordDeviceLifecycle(
				ddsnmp.DeviceLifecyclePhaseCheck,
				ddsnmp.DeviceLifecycleOutcomeFailed,
			)
			panic(recovered)
		}
		c.completeDeviceLifecycle(ddsnmp.DeviceLifecyclePhaseCheck, err)
	}()

	if c.snmpSession == nil {
		session, err := c.initAndConnectSNMPClient(ctx)
		if err != nil {
			return lifecycleFailureError(
				fmt.Errorf("failed to init and connect SNMP client: %v", err),
				err,
				"connect",
				"",
			)
		}
		c.snmpSession, c.snmpClient = session, session
		c.wrapNormalClient()
	}

	if err := c.ensureDeviceProfile(ctx); err != nil {
		return err
	}

	if c.PingOnly && c.pingClient != nil {
		if _, err := c.pingClient.Probe(ctx, c.Hostname); err != nil && isPingUnrecoverableError(err) {
			return lifecycleFailureError(fmt.Errorf("ping check failed: %v", err), err, "ping", "")
		}
	}

	return nil
}

func (c *Collector) Charts() *collectorapi.Charts {
	return c.charts
}

func (c *Collector) Collect(ctx context.Context) map[string]int64 {
	c.beginNormalAttempt("collect")
	c.deviceLifecycleMu.Lock()
	c.deviceCollectionFailures = ddsnmp.CollectionFailures{}
	c.deviceLifecycleMu.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			c.recordDeviceLifecycle(ddsnmp.DeviceLifecyclePhaseCollect, ddsnmp.DeviceLifecycleOutcomeFailed)
			c.finishNormalAttempt(
				snmputils.WithFailureDetail(
					fmt.Errorf("SNMP collection interrupted"),
					snmputils.Failure{
						Reason: "panic",
					},
				),
				nil,
			)
			panic(recovered)
		}
	}()
	mx, err := c.collect(ctx)
	c.completeDeviceLifecycle(ddsnmp.DeviceLifecyclePhaseCollect, err)
	c.finishNormalAttempt(err, mx)
	if err != nil {
		c.Error(err)
	}

	if len(mx) == 0 {
		return nil
	}

	return mx
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	if c.deviceStore != nil {
		ownerKey, managed := c.deviceStoreCleanupKey()
		if !managed {
			c.deviceStore.Unregister(ownerKey)
		}
	}
	if c.snmpSession != nil {
		_ = c.snmpSession.Close()
	}
}

func (c *Collector) VirtualNode() *vnodes.VirtualNode {
	return c.vnode
}
