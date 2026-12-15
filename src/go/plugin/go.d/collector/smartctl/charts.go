// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

const (
	prioDeviceSmartStatus = chartengine.Priority + iota
	prioDeviceAtaSmartErrorLogCount
	prioDevicePowerOnTime
	prioDeviceTemperature
	prioDevicePowerCycleCount
	prioDeviceScsiReadErrors
	_ // SCSI write
	_ // SCSI verify
	prioDeviceSmartAttributeDecoded
	prioDeviceSmartAttributeNormalized
	prioDevicePercentageUsedEndurance
)

// attachedDevice owns one device's chart templates and the readings of its
// last poll. Its charts are fixed when the device is attached.
type attachedDevice struct {
	id        deviceIdentity
	group     charttpl.Group
	metrics   deviceMetrics
	available bool // the last poll returned at least one reading
}

// Each device owns its templates. Only a successful rescan or a changed
// response identity can retire them, even if a disk sleeps for many cycles.
func (c *Collector) refreshTemplates() error {
	entries := make([]chartengine.TemplateEntry, 0, len(c.attachedDevices))
	for _, key := range slices.Sorted(maps.Keys(c.attachedDevices)) {
		d := c.attachedDevices[key]
		entries = append(entries, chartengine.TemplateEntry{
			ID:               d.id.chartIDPrefix,
			ContextNamespace: "smartctl",
			Groups:           []charttpl.Group{d.group},
		})
	}
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{Entries: entries})
	if err != nil {
		return fmt.Errorf("compile smartctl charts: %w", err)
	}
	c.templates = set
	c.templatesChanged = false
	return nil
}

// newAttachedDevice defines the charts and metrics for the readings the
// device reports in its first usable response, and for SSD endurance, which
// can become readable later.
func (c *Collector) newAttachedDevice(dev *smartDevice, id deviceIdentity) (*attachedDevice, error) {
	meter := deviceMeter(c.store, dev)
	d := &attachedDevice{id: id}
	// Select only device labels. MeasureSet also supplies a synthetic field label.
	d.group.ChartDefaults = &charttpl.ChartDefaults{
		LabelPromoted: []string{"device_name", "device_type", "model_name", "serial_number"},
	}
	// The engine indexes routes by metric name. Encode the device components
	// so paths and controller names are safe in selectors and cannot alias.
	metricPrefix := fmt.Sprintf("disk_%x_%x_", id.name, id.typ)
	d.bindDeviceMetrics(dev, meter, metricPrefix)
	if dev.deviceType() == "scsi" && dev.data.Get("scsi_error_counter_log").Exists() {
		d.bindSCSIErrors(meter, metricPrefix)
	}
	if attrs, ok := dev.ataSmartAttributeTable(); ok {
		if err := d.bindAttributes(attrs, meter, metricPrefix, c.Logger); err != nil {
			return nil, err
		}
	}
	d.metrics.reset()
	return d, nil
}

// addChart prefixes the chart ID and context. Charts never expire: replacing
// or removing the device's template entry retires them.
func (d *attachedDevice) addChart(chart charttpl.Chart) {
	if chart.ID == "" {
		chart.ID = chart.Context
	}
	chart.ID = d.id.chartIDPrefix + chart.ID
	chart.Context = "device_" + chart.Context
	chart.Lifecycle = &charttpl.Lifecycle{ExpireAfterCycles: new(0)}
	d.group.Charts = append(d.group.Charts, chart)
}

func (d *attachedDevice) bindDeviceMetrics(dev *smartDevice, meter metrix.SnapshotMeter, metricPrefix string) {
	if _, ok := dev.smartStatusPassed(); ok {
		metric := metricPrefix + "smart_status"
		d.group.Metrics = append(d.group.Metrics, metric+"_passed", metric+"_failed")
		d.metrics.status = newReadingPair(meter, metric, "passed", "failed")
		d.addChart(charttpl.Chart{
			Context:  "smart_status",
			Title:    "Device smart status",
			Family:   "smart status",
			Units:    "status",
			Priority: prioDeviceSmartStatus,
			Dimensions: []charttpl.Dimension{
				{Selector: metric + "_passed", Name: "passed"},
				{Selector: metric + "_failed", Name: "failed"},
			},
		})
	}

	addGauge := func(read func(*smartDevice) (int64, bool), dimension string, chart charttpl.Chart) {
		metric := metricPrefix + chart.Context
		d.group.Metrics = append(d.group.Metrics, metric+"_value")
		d.metrics.gauges = append(d.metrics.gauges, deviceGauge{
			name: metric,
			read: read,
		})
		chart.Dimensions = []charttpl.Dimension{{Selector: metric + "_value", Name: dimension}}
		d.addChart(chart)
	}
	if _, ok := dev.ataSmartErrorLogCount(); ok {
		addGauge((*smartDevice).ataSmartErrorLogCount, "error_log", charttpl.Chart{
			Context:  "ata_smart_error_log_count",
			Title:    "Device ATA smart error log count",
			Family:   "smart error log",
			Units:    "logs",
			Priority: prioDeviceAtaSmartErrorLogCount,
		})
	}
	if _, ok := dev.powerOnTime(); ok {
		addGauge((*smartDevice).powerOnTime, "power_on_time", charttpl.Chart{
			Context:  "power_on_time",
			Title:    "Device power on time",
			Family:   "power on time",
			Units:    "seconds",
			Priority: prioDevicePowerOnTime,
		})
	}
	if _, ok := dev.temperature(); ok {
		addGauge((*smartDevice).temperature, "temperature", charttpl.Chart{
			Context:  "temperature",
			Title:    "Device temperature",
			Family:   "temperature",
			Units:    "Celsius",
			Priority: prioDeviceTemperature,
		})
	}
	if _, ok := dev.powerCycleCount(); ok {
		addGauge((*smartDevice).powerCycleCount, "power", charttpl.Chart{
			ID:       "power_cycle_count",
			Context:  "power_cycles_count",
			Title:    "Device power cycles",
			Family:   "power cycles",
			Units:    "cycles",
			Priority: prioDevicePowerCycleCount,
		})
	}
	// The optional SSD log can become readable later. Its chart materializes
	// with the first reading without changing the device's other templates.
	addGauge((*smartDevice).percentageUsedEndurance, "used", charttpl.Chart{
		Context:  "percentage_used_endurance",
		Title:    "SSD Endurance Used",
		Family:   "endurance",
		Units:    "percentage",
		Priority: prioDevicePercentageUsedEndurance,
	})
}

func (d *attachedDevice) bindSCSIErrors(meter metrix.SnapshotMeter, metricPrefix string) {
	for i, op := range []string{"read", "write", "verify"} {
		metric := metricPrefix + op
		corrected, uncorrected := metric+"_corrected", metric+"_uncorrected"
		d.group.Metrics = append(d.group.Metrics, corrected, uncorrected)
		d.metrics.scsiErrors = append(d.metrics.scsiErrors, scsiErrorCounter{
			op:          op,
			readingPair: newReadingPair(meter, metric, "corrected", "uncorrected"),
		})
		// SCSI rows can omit either total. Keep gaps in the snapshot and
		// let the Agent calculate rates from the available cumulative values.
		d.addChart(charttpl.Chart{
			Algorithm: "incremental",
			Context:   op + "_errors_rate",
			Title:     "Device " + op + " errors",
			Family:    "scsi errors",
			Units:     "errors/s",
			Priority:  prioDeviceScsiReadErrors + i,
			Dimensions: []charttpl.Dimension{
				{Selector: corrected, Name: "corrected"},
				{Selector: uncorrected, Name: "uncorrected"},
			},
		})
	}
}

func (d *attachedDevice) bindAttributes(attrs []*smartAttribute, meter metrix.SnapshotMeter, metricPrefix string, log *logger.Logger) error {
	identities := newSmartAttributeIdentities(attrs)
	d.metrics.attrs = make(map[string]*readingPair, len(identities))
	contexts := make(map[string]bool)
	for _, attr := range attrs {
		if !isSmartAttrChartable(attr) {
			continue
		}
		attrID := attr.id()
		identity := identities[attrID]
		if identity.name != identity.baseName {
			log.Limit("smartctl:attribute-collision", 1, time.Hour).Warningf(
				"device %q type %q: SMART attributes normalize to %q, using attribute IDs to disambiguate",
				d.id.name, d.id.typ, identity.baseName)
		}
		context := "smart_attr_" + identity.name
		// A decoded name can equal another attribute's name plus "_normalized".
		if contexts[context] || contexts[context+"_normalized"] {
			return fmt.Errorf("duplicate SMART attribute chart %q", context)
		}
		contexts[context], contexts[context+"_normalized"] = true, true
		metric := metricPrefix + fmt.Sprintf("attr_%x", attrID)
		d.metrics.attrs[attrID] = newReadingPair(meter, metric, "decoded", "normalized")
		d.group.Metrics = append(d.group.Metrics, metric+"_decoded", metric+"_normalized")
		family := "attr " + identity.name
		d.addChart(charttpl.Chart{
			Context:    context,
			Title:      "Device smart attribute " + attr.name(),
			Family:     family,
			Units:      attributeUnit(attr.name()),
			Priority:   prioDeviceSmartAttributeDecoded,
			Dimensions: []charttpl.Dimension{{Selector: metric + "_decoded", Name: identity.name}},
		})
		d.addChart(charttpl.Chart{
			Context:    context + "_normalized",
			Title:      "Device smart attribute normalized " + attr.name(),
			Family:     family,
			Units:      "value",
			Priority:   prioDeviceSmartAttributeNormalized,
			Dimensions: []charttpl.Dimension{{Selector: metric + "_normalized", Name: identity.name}},
		})
	}
	return nil
}

var smartAttributeUnits = map[string]string{
	"Airflow_Temperature_Cel": "Celsius",
	"Case_Temperature":        "Celsius",
	"Drive_Temperature":       "Celsius",
	"Temperature_Case":        "Celsius",
	"Temperature_Celsius":     "Celsius",
	"Temperature_Internal":    "Celsius",
	"Power_On_Hours":          "hours",
	"Spin_Up_Time":            "milliseconds",
	"Media_Wearout_Indicator": "percent",
	"Percent_Life_Remaining":  "percent",
	"Percent_Lifetime_Remain": "percent",
	"Total_LBAs_Read":         "sectors",
	"Total_LBAs_Written":      "sectors",
	"Offline_Uncorrectable":   "sectors",
	"Pending_Sector_Count":    "sectors",
	"Reallocated_Sector_Ct":   "sectors",
	"Current_Pending_Sector":  "sectors",
	"Reported_Uncorrect":      "errors",
	"Command_Timeout":         "events",
}

func attributeUnit(attrName string) string {
	if unit, ok := smartAttributeUnits[attrName]; ok {
		return unit
	}

	// TODO: convert to bytes during data collection? (examples: NAND_Writes_32MiB, Flash_Writes_GiB)
	if strings.HasSuffix(attrName, "MiB") || strings.HasSuffix(attrName, "GiB") {
		if strings.Contains(attrName, "Writes") {
			return "writes"
		}
		if strings.Contains(attrName, "Reads") {
			return "reads"
		}
	}

	if strings.Contains(attrName, "Error") {
		return "errors"
	}

	for _, s := range []string{"_Count", "_Cnt", "_Ct"} {
		if strings.HasSuffix(attrName, s) {
			return "events"
		}
	}

	return "value"
}
