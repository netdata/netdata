# SNMP Profile Format

## Overview

An **SNMP profile** defines _how a specific class of devices is monitored through SNMP_.

:::info

SNMP profiles are reusable and declarative — you never need to modify the collector source code to support new devices.

:::

It tells the Netdata SNMP collector:

- which **OIDs** to query
- how to **interpret** the returned values
- how to **transform** them into **metrics**, **dimensions**, **tags**, and **metadata**
- which rows are **regular metrics** and which rows are **SNMP topology** observations

Profiles make it possible to describe _entire device families_ (switches, routers, UPSes, firewalls, printers, etc.) declaratively — so you don’t need to hard-code logic in Go or manually define metrics for each device.

Each profile is a single YAML file that can be reused, extended, and combined.

### How Profiles Work

When Netdata connects to an SNMP device, the collector:

1. Reads the device’s **sysObjectID** and **sysDescr**.
2. Evaluates all available profiles.
3. Applies all profiles whose [selectors](#1-selector) match (multiple profiles can apply simultaneously).
4. Uses the combined configuration to:
    - Collect [scalar metrics](#scalar-metrics-single-values) (single values like uptime or temperature).
    - Collect [table metrics](#table-metrics-multiple-rows) (multi-row values like per-interface traffic).
    - Build [virtual metrics](#virtual-metrics) (derived totals, fallbacks, or aggregates).
    - Gather [metadata](#3-metadata) and [tags](#5-metric_tags) for labeling and grouping.

**Profile Lifecycle**

```text
┌──────────────────────┐
│ SNMP Device          │ → provides sysObjectID/sysDescr
└──────────┬───────────┘
           ↓
┌──────────────────────┐
│ selector             │ → matches device profile
├──────────────────────┤
│ extends              │ → inherits base profiles
├──────────────────────┤
│ metadata             │ → device info (vendor, model, etc.)
├──────────────────────┤
│ metrics              │ → OIDs to collect
├──────────────────────┤
│ topology             │ → OIDs to collect for SNMP topology
├──────────────────────┤
│ metric_tags          │ → dynamic tags for all metrics
├──────────────────────┤
│ static_tags          │ → fixed tags for all metrics
├──────────────────────┤
│ virtual_metrics      │ → calculated or aggregated metrics
└──────────┬───────────┘
           ↓
┌──────────────────────┐
│ Netdata charts & UI  │ → visualized in dashboard
└──────────────────────┘
```

### Example: Complete SNMP Profile

```yaml
# example-device.yaml

# selects which devices this profile applies to.
selector:
  - sysobjectid:
      include: ['^1\.3\.6\.1\.4\.1\.9(\.[0-9]+)*$']  # Cisco enterprise subtree
    sysdescr:
      include: ["IOS"]

# imports common base metrics
extends:
  - _system-base.yaml
  - _std-if-mib.yaml

# defines device-level labels (virtual node)
metadata:
  device:
    fields:
      vendor:
        value: "Cisco"
      model:
        symbol:
          OID: 1.3.6.1.2.1.47.1.1.1.1.2.1
          name: entPhysicalModelName

#  specifies which OIDs to collect
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
        chart_meta:
          description: Interface inbound traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
        scale_factor: 8
    metric_tags:
      - tag: interface
        symbol:
          OID: 1.3.6.1.2.1.31.1.1.1.1
          name: ifName

# add dynamic tags to all metrics
metric_tags:
  - tag: fs_sys_version
    symbol:
      OID: 1.3.6.1.4.1.9.2.1.73.0
      name: fsSysVersion

# add fixed tags to all metrics
static_tags:
  - tag: region
    value: "us-east-1"
  - tag: environment
    value: "production"

# computes combined metrics
virtual_metrics:
  - name: ifTotalTraffic
    sources:
      - { metric: _ifHCInOctets,  table: ifXTable, as: in }
      - { metric: _ifHCOutOctets, table: ifXTable, as: out }
    chart_meta:
      description: Total traffic across all interfaces
      family: 'Network/Total/Traffic'
      unit: "bit/s"
```

## Profile Structure

Each SNMP profile is a YAML file that defines **how Netdata collects, interprets, and labels SNMP metrics** from a device.

Profiles are modular — you can extend others, define metadata, and specify what to collect.

```yaml
selector: <device matching pattern>
extends: <base profiles to include>
metadata: <device information>
metrics: <what to collect>
topology: <what to collect for topology>
bgp: <what to collect for typed BGP monitoring>
licensing: <what to collect for typed licensing>
metric_tags: <global tags>
static_tags: <static tags>
virtual_metrics: <calculated metrics>
```

| Section                                   | Purpose                                                                            |
|-------------------------------------------|------------------------------------------------------------------------------------|
| [**selector**](#1-selector)               | Defines which devices the profile applies to.                                      |
| [**extends**](#2-extends)                 | Inherits and merges other base profiles.                                           |
| [**metadata**](#3-metadata)               | Collects device-level information (host labels).                                   |
| [**metrics**](#4-metrics)                 | Defines which OIDs to collect and how to chart them.                               |
| [**topology**](#41-topology)              | Defines SNMP topology rows and their topology kind.                                |
| [**bgp**](#bgp-rows)                      | Defines typed BGP device, peer, and peer-family rows.                              |
| [**licensing**](#licensing-rows)          | Defines typed license rows.                                                        |
| [**metric_tags**](#5-metric_tags)         | Defines global dynamic tags shared by all metrics from a device.                   |
| [**static_tags**](#6-static_tags)         | Defines fixed tags applied to all metrics.                                         |
| [**virtual_metrics**](#7-virtual_metrics) | Defines calculated or aggregated metrics based on others.                          |

Profile metric tags must be objects, such as `{tag: interface, index: 1}`.
Top-level `metric_tags` read scalar OIDs: they require `symbol.OID` and cannot
use `table`, `index`, `index_transform`, `index_decode`, or `index_from`. Legacy tag-level OIDs are normalized
before these checks.
Datadog string references such as `metric_tags: [ifName]` are unsupported and
fail YAML decoding. The Datadog metric `options` object (`placement`,
`metric_suffix`) is ignored; it does not extract flags or change metric names.
Unknown struct fields continue to be ignored by the profile loader, including
fields on profiles, metrics, symbols, and metadata field definitions. Map entries
such as metadata resource names and field names are validated and can be rejected.

### 1. selector

You use the selector to:

- Target specific **device families** (e.g., Cisco, Juniper, HP)
- Match devices supporting specific **MIBs**
- Exclude unwanted devices

During discovery, Netdata applies every profile whose selector matches the device.

Use plain numeric OIDs in `sysobjectid.include` and `sysobjectid.exclude` for exact matches.
For example, `include: [1.3.6.1.4.1.3808.1.1.3, 1.3.6.1.4.1.3808.1.1.6]` selects only the two CyberPower PDU IDs.
An exact include match lets profile metadata override fallback device values. Configured vnode labels still take precedence.

Netdata treats other entries as Go regular expressions and searches anywhere in the OID.
When matching a subtree, anchor the expression and escape each literal dot so that `9` cannot also match `90`.

```yaml
selector:
  - sysobjectid:
      include: ['^1\.3\.6\.1\.4\.1\.9(\.[0-9]+)*$']  # Cisco enterprise subtree
      exclude: ["1.3.6.1.4.1.9.9.666"]  # optional excludes
    sysdescr:
      include: ["IOS"]                  # substring (case-insensitive)
      exclude: ["emulator", "lab"]      # optional excludes
```

**How it works**:

- Each selector rule is a set of conditions (`sysobjectid`, `sysdescr`, etc.).
- For a rule to match, **all its conditions must pass**.
- A profile is applied if **at least one rule** in the `selector` list matches the device.
- If both `sysobjectid` and `sysdescr` are defined within the same rule, **both must succeed**.

**Supported conditions**:

| Key                   | What It Checks                       | Match Criteria (Pass)                            | Fails When...                   |
|-----------------------|--------------------------------------|--------------------------------------------------|---------------------------------|
| `sysobjectid.include` | Device `sysObjectID`                 | Matches **at least one** pattern in the list.    | No items match.                 |
| `sysobjectid.exclude` | Device `sysObjectID`                 | Matches **none** of the listed patterns.         | Any item matches.               |
| `sysdescr.include`    | Device `sysDescr` (case-insensitive) | Contains **at least one** substring in the list. | No listed substrings are found. |
| `sysdescr.exclude`    | Device `sysDescr` (case-insensitive) | Contains **none** of the listed substrings.      | Any listed substring is found.  |

### 2. extends

Use `extends` to inherit metrics, tags, and metadata from another profile instead of duplicating common metrics — perfect for vendor-specific variations of a base MIB.

Most real profiles extend a few shared building blocks and then add device-specific definitions.

```yaml
extends:
  - _system-base.yaml        # System basics (uptime, contact, location)
  - _std-if-mib.yaml         # Network interfaces (IF-MIB)
  - _std-ip-mib.yaml         # IP statistics
```

The final profile is the **merged result** of all inherited profiles plus the content in the current file.

**How inheritance works**:

1. **Order matters** — profiles are loaded in the order listed.
2. **Metrics are merged** — all metrics from all referenced profiles are included.
3. **Later overrides earlier** — if the same field is defined multiple times, the last one wins.

Metric override identity depends on metric type:

- **Scalar metrics** use `symbol.name + symbol.OID`. This preserves same-name scalar fallback definitions that try alternative OIDs.
- **Table metrics** use logical table identity (`table.name` when set, otherwise `table.OID`) + `symbol.name`. If two inherited profiles define the same table metric name, the later profile wins even when the table or symbol OID differs. If the same logical table name is inherited with a different table OID, the later table definition replaces the earlier table definition; symbols from the earlier table OID are not merged into the later table. Different metric names can still read from the same column OID when separate transformations are needed.

**Common base profiles**

| Profile             | Provides                                  | Typical Use        |
|---------------------|-------------------------------------------|--------------------|
| `_system-base.yaml` | Basic system info (uptime, name, contact) | All devices        |
| `_std-if-mib.yaml`  | Interface statistics (IF-MIB)             | Network devices    |
| `_std-ip-mib.yaml`  | IP-level statistics (IP-MIB)              | Routers, switches  |
| `_std-tcp-mib.yaml` | TCP statistics                            | Servers, firewalls |
| `_std-udp-mib.yaml` | UDP statistics                            | Servers, firewalls |
| `_std-ups-mib.yaml` | Power and UPS metrics                     | UPS devices        |

### 3. metadata

Each metadata field requires a static `value`, a `symbol`, or a non-empty `symbols` list.
Every configured symbol requires both `OID` and `name`, even when a static value is also present.
Ordinary device metadata permits static values alongside symbols; `sysobjectid_metadata` requires choosing one of those forms.

The `metadata` section defines **device-level information** (not metric tags).

It populates the device’s **host labels** in Netdata (the “virtual node” labels shown on the device page).
Normal SNMP metric polling caches these values between polls and refreshes them when system information changes.

It always follows the structure `metadata → device → fields`, where each field defines a single label.

The optional top-level `sysobjectid_metadata` list defines device-specific metadata using
entries with `sysobjectid` and `metadata` fields. Matching entries are collected even when
`metadata.device` is absent, including when consumer scoping removes ordinary metadata.

The Datadog `metadata.interface` resource is unsupported and fails profile
validation. Legacy `id_tags` are ignored; use metric tags for per-row labels.


Each field can be:

- **Static** — `value:` is a fixed string.
- **Dynamic** — the value is read from one or more SNMP OIDs using either:
    - `symbol` — a single OID to read from.
    - `symbols` — an ordered list of OIDs to try, **first non-empty wins**.

```yaml
metadata:
  device:
    fields:
      vendor:
        value: "Cisco"   # static label

      model:
        symbols: # dynamic label with fallback
          - OID: 1.3.6.1.4.1.9.3.6.3.0
            name: ciscoModelA
          - OID: 1.3.6.1.2.1.47.1.1.1.1.13.1
            name: entPhysicalModelName
```

**How it works**:

- `vendor` is set statically to `"Cisco"`.
- `model` is collected dynamically. The collector tries the listed OIDs **in order** and uses the **first** one that returns a non-empty value.
- These values appear as **device (virtual node) host labels** in the Netdata UI.
- They are **not per-metric tags** and are applied to the device itself, not individual charts.
- Metadata fields are available to both regular metrics and topology by default.
  Use `consumers: [metrics]` or `consumers: [topology]` only when a field is
  intentionally limited to one view.

:::tip

See [**Tag Transformation**](#tag-transformation) for supported transformations and syntax examples.

:::

### 4. metrics

The `metrics` section defines **what data to collect** from the device — which OIDs to query, how to interpret them, and how to display them as charts in Netdata.

**Metrics can be**:

- **Scalars** — single values that apply to the entire device (for example, uptime).
- **Tables** — repeating rows of related values (for example, interfaces, disks, sensors).

:::note

A metric is **either scalar** (single value) or **table-based** (multiple rows).
Never mix both in the same metric entry.

:::

The collector automatically uses **SNMP GET** for scalars and **SNMP BULKWALK** for tables.

```yaml
metrics:
  - MIB: HOST-RESOURCES-MIB
    symbol:
      OID: 1.3.6.1.2.1.1.3.0
      name: systemUptime
      scale_factor: 0.01  # Value is in hundredths of a second
      chart_meta:
        description: Time since the system was last rebooted or powered on
        family: 'System/Uptime'
        unit: "s"

  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.31.1.1
      name: ifXTable
    symbols:
      - OID: 1.3.6.1.2.1.31.1.1.1.6
        name: ifHCInOctets
        chart_meta:
          description: Traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
        scale_factor: 8  # Octets → bits
    metric_tags:
      - tag: interface
        symbol:
          OID: 1.3.6.1.2.1.31.1.1.1.1
          name: ifName
```

**How it works**:

- Each entry defines a metric or table of metrics to collect via SNMP.
- Scalars use a single `symbol`, while tables define a `table` and one or more `symbols`.
- Metrics can include transformations (`extract_value`, `scale_factor`, etc.) and chart metadata.
- Table metrics can include tags (`metric_tags`) to identify rows by interface, disk, or other attributes.

:::tip

See also

- [Collecting Metrics](#collecting-metrics)  — explains SNMP OIDs, scalars, and tables.
- [Scalar Metrics](#scalar-metrics-single-values) — detailed syntax for single-value metrics.
- [Table Metrics](#table-metrics-multiple-rows)— how tables and row indexes work.
- [Adding Tags to Metrics](#adding-tags-to-metrics) — tag types and how to label table rows.
- [Tag Transformations](#tag-transformation) — extract, match, or map tag values.
- [Value Transformations](#value-transformation) — manipulate or scale collected values.
- [Virtual Metrics](#virtual-metrics) — build new metrics from existing ones.

:::

#### Underscore-prefixed metrics

Metric names that start with an underscore (e.g., `_ifHCInOctets`) are **private**: they’re collected but **not** propagated to the SNMP collector output. Use them as internal building blocks (typically as inputs for [virtual_metrics](#7-virtual_metrics)) so the final metric set remains clean. After virtual metrics are computed, the collector drops underscored metrics from the exported set, while preserving them in the internal hidden metric set for collector-level consumers.

```yaml
# IF-MIB::ifXTable
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.31.1.1
      name: ifXTable
    symbols:
      - { OID: 1.3.6.1.2.1.31.1.1.1.6,  name: _ifHCInOctets,  scale_factor: 8 }
      - { OID: 1.3.6.1.2.1.31.1.1.1.10, name: _ifHCOutOctets, scale_factor: 8 }

virtual_metrics:
  - name: ifTraffic
    per_row: true
    group_by: ["interface"]
    sources:
      - { metric: _ifHCInOctets,  table: ifXTable, as: in }
      - { metric: _ifHCOutOctets, table: ifXTable, as: out }
```

### 4.1 topology

The `topology` section defines SNMP rows consumed by the SNMP topology collector.
Topology rows are collected through the same scalar and table mechanics as
regular metrics, but they are not exported as charts. Instead, each row is routed
to a topology handler through its closed `kind` value.

Use top-level `topology:` when the row describes a topology actor, link, VLAN,
bridge, FDB, ARP, LLDP, CDP, STP, VTP, or interface-mapping observation.

```yaml
topology:
  - kind: lldp_rem
    MIB: LLDP-MIB
    table:
      OID: 1.0.8802.1.1.2.1.4.1
      name: lldpRemTable
    symbols:
      - OID: 1.0.8802.1.1.2.1.4.1.1.6
        name: lldp_rem
    metric_tags:
      - tag: lldp_loc_port_num
        index: 2
      - tag: lldp_rem_index
        index: 3
      - tag: lldp_rem_sys_name
        symbol:
          OID: 1.0.8802.1.1.2.1.4.1.1.9
          name: lldpRemSysName
```

**Rules**:

- `kind` is required and must be one of the closed topology kinds below.
- Topology row symbol names must not start with `_`.
- For table rows, each configured row symbol is a structural presence anchor.
  When its PDU exists, the collector emits the tagged topology observation with
  an internal neutral value of `0`; it does not convert the PDU value to a
  number. Choose a readable column that is present for every usable row. This
  allows OctetString columns such as an ARP physical address to anchor a row.
  Scalar topology symbols retain their ordinary value semantics.
- Topology rows do not use chart/export-only fields such as `chart_meta`,
  `metric_type`, `mapping`, `transform`, `scale_factor`, or `format` on the row value symbol.
- Table topology row symbols also reject `extract_value`, `match_pattern`, and
  `match_value` because structural presence mode intentionally ignores the
  anchor PDU value. These transformations remain valid for scalar topology
  symbols and for `metric_tags`.
- `metric_tags` inside a topology row work like table metric tags and identify
  or enrich the topology row.
- A cross-table tag whose target table has no row producer creates an internal
  dependency-only collection route. For topology rows, that route is walked
  only after its owning row produces at least one anchor PDU. A target table
  with its own symbol-bearing row remains an independent eager producer.
- When a topology row has exactly one readable anchor symbol and its `table.OID`
  is the symbol column plus a fixed structural index prefix, simple same-index
  cross-table dependencies inherit that prefix. For example, an anchor root
  `<column>.1` constrains dependency column walks to `<dependency-column>.1`.
  Dependencies using `lookup_symbol`, `index_transform`, `index_from`, multiple anchors, or
  conflicting scopes use their ordinary common-prefix route instead. This
  structural prefix propagation is topology-only; ordinary metric-table
  dependencies retain their existing common-prefix collection roots.
- `systemUptime` stays under `metrics:` for regular SNMP collection. It is not a
  topology kind and should not be declared under `topology:`.

Valid topology kinds:

```text
lldp_loc_port
lldp_loc_man_addr
lldp_rem
lldp_rem_man_addr
cdp_cache
if_name
if_status
if_duplex
ip_if_index
bridge_port_if_index
fdb_entry
qbridge_fdb_entry
qbridge_vlan_entry
stp_port
vtp_vlan
arp_entry
arp_legacy_entry
ospf_neighbor
```

Topology mixins can be inherited through `extends` just like metric mixins. When
two inherited topology rows collide, the identity is `kind + table identity +
symbol name`, matching regular table metric merge behavior.

#### Stock topology composition

Stock profiles compose topology capabilities independently:

- `_std-topology-ip-mib.yaml` provides IPv4 address, interface-index, and
  netmask facts used for L3 subnet topology. `generic-device.yaml` and
  `generic-ups.yaml` extend it as their baseline. The legacy `ipAddrTable`
  address is derived from the row index. RFC 4293 `ipAddressTable` IPv4 rows
  anchor on the readable `ipAddressIfIndex` column with the exact IPv4
  type-and-four-octet-length index prefix, then derive the raw address suffix
  from the index. The topology consumer accepts only exactly four decimal
  octets in `0..255`. Their type, prefix pointer, address status, and row status
  dependency columns share that scope and remain dormant when the anchor is
  empty; a malformed descendant can activate them but cannot emit topology.
  Both sources resolve into one legacy-preferred per-IP fact; a valid modern
  prefix fills only a missing legacy mask on the same ifIndex.
- `_std-topology-interface-mib.yaml` provides interface identity and status.
- `_std-topology-bridge-base-mib.yaml`, `_std-topology-fdb-mib.yaml`,
  `_std-topology-q-bridge-mib.yaml`, `_std-topology-stp-mib.yaml`, and
  `_std-topology-arp-mib.yaml` are attached only to profiles or topology role
  selectors whose device role and available MIB rows justify those walks.

Profile matching is additive: every matching selector contributes its inherited
capabilities. A job with no usable `sysObjectID` resolves only the profiles
listed in `manual_profiles`. To retain the standard IPv4 topology baseline in
that case, include `generic-device` explicitly alongside the device profile:

```yaml
manual_profiles:
  - vendor-profile
  - generic-device
```

#### Scalar symbol fallbacks

You can express “try this OID, otherwise try that OID” by declaring **multiple scalar metrics with the same**
`symbol.name`, each pointing to a different OID. At runtime the collector **GETs** all declared scalar OIDs, processes them
in declaration order, and **emits only the first successfully processed metric**. Missing or unusable earlier OIDs fall
through to the next declaration.

```yaml
metrics:
  - MIB: HOST-RESOURCES-MIB
    symbol:
      OID: 1.3.6.1.2.1.25.1.1.0
      name: systemUptime
      scale_factor: 0.01
      chart_meta:
        description: Time since the system was last rebooted or powered on.
        family: 'System/Uptime'
        unit: "s"

  - MIB: HOST-RESOURCES-MIB
    symbol:
      OID: 1.3.6.1.2.1.1.3.0
      name: systemUptime
      scale_factor: 0.01
      chart_meta:
        description: Time since the system was last rebooted or powered on.
        family: 'System/Uptime'
        unit: "s"
```

### 5. metric_tags

Table chart IDs use the full metric name plus every non-underscore
tag name and value, including explicitly empty values. The collector sorts tag names
and encodes the tuple with length-prefixed components, then combines its full SHA256
hash with a bounded readable metric-name prefix. This preserves distinct identities
when labels contain separators or characters that chart IDs normalize. Display tags
that start with an underscore are excluded from identity; all labels remain available,
and metric contexts are unchanged. All table chart IDs migrate to this representation;
equal identity tuples still aggregate into one chart instance.

Internal sample-map keys also include framed dimension subkeys so they are unique
across the collector job. These internal keys are separate from Netdata's
chart-scoped dimension IDs: `DIMENSION` and `SET` use the dimension name whenever
it is set. This change preserves that name-based output contract.

Custom metric names, mapping labels and transform-generated dimension names must
be suitable for the quoted plugins.d protocol fields. This change does not add
general dimension-name validation or escaping; unusual custom names containing
line breaks, apostrophes or a dangling backslash retain that limitation.

Acquisition preserves the exact semantic tag and typed identity values. The chart
renderer sanitizes labels for the plugin wire only after IDs have been built. Two
names that look the same after display sanitation still have separate chart IDs
and samples. Temporary `rm:` tags are removed before export.

The `metric_tags` section defines **global dynamic tags** — cached device-scoped values applied to **every metric** in
the profile. Normal SNMP metric polling refreshes these values when system information changes.

Each cached tag value is shared by all metrics in the profile.

**Typical uses**:

- Attach device-wide metadata such as serial number, firmware version, or model.
- Enable grouping and filtering by hardware, OS, or vendor attributes.
- Complement per-metric tags (for example, per-interface or per-sensor tags in tables).

```yaml
metric_tags:
  - tag: fs_sys_serial
    symbol:
      OID: 1.3.6.1.4.1.12356.106.1.1.1.0
      name: fsSysSerial
  - tag: fs_sys_version
    symbol:
      OID: 1.3.6.1.4.1.12356.106.4.1.1.0
      name: fsSysVersion
```

**How it works**:

- Each tag is collected at device scope. Normal SNMP metric polling refreshes cached values when system information
  changes.
- The resulting tag values are attached to **all metrics** collected by the profile.
- Tags can be transformed (for example, reformatted or mapped) using the same rules as per-metric tags.
- Top-level `metric_tags` are available to both regular metrics and topology by
  default. In topology they become device/profile labels, not per-row dispatch
  keys. Use `consumers: [metrics]` or `consumers: [topology]` only when a tag is
  intentionally limited to one view.

:::tip

See [**Tag Transformation**](#tag-transformation) for supported transformations and syntax examples.

:::

#### Underscore-prefixed tags

Tag names that start with an underscore (e.g., `_if_type`) are **emitted as labels** but are **ignored for chart-ID composition** by the SNMP collector that consumes these metrics. Use underscore tags to keep display-only values out of chart identity when another tag already guarantees uniqueness (for example, `interface`). (You still get the underscore-tag value as a chart label.)

Table chart labels follow the tags returned by collection, including changes and removals, without changing the chart
or its dimensions when the identifying tags stay the same. Cached table tags retain their configured refresh interval.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.31.1.1
      name: ifXTable
    symbols:
      - OID: 1.3.6.1.2.1.31.1.1.1.6
        name: ifHCInOctets
        chart_meta:
          description: Traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
        scale_factor: 8
    metric_tags:
      - tag: interface
        symbol: { OID: 1.3.6.1.2.1.31.1.1.1.1, name: ifName }
      - tag: _if_type
        table: ifTable
        symbol: { OID: 1.3.6.1.2.1.2.2.1.3, name: ifType }
        mapping:
          1: "other"
          6: "ethernet"
          24: "loopback"
          131: "tunnel"
          161: "lag"
```

#### Tag fallback (first non-empty wins)

If you declare the **same tag name** multiple times, tags are evaluated **in order** and the **first non-empty** value is kept. This lets you fall back from a preferred column to an alternative. (Internally, the tag adder only sets a tag if it isn’t already set or is empty.)

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.31.1.1
      name: ifXTable
    symbols:
      - OID: 1.3.6.1.2.1.31.1.1.1.6
        name: ifHCInOctets
        chart_meta:
          description: Traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
        scale_factor: 8  # Octets → bits
    metric_tags:
      - tag: interface
        symbol: { OID: 1.3.6.1.2.1.31.1.1.1.1, name: ifName } # preferred
      - tag: interface
        table: ifTable
        symbol: { OID: 1.3.6.1.2.1.2.2.1.2, name: ifDescr } # fallback
```

### 6. static_tags

The `static_tags` section defines **fixed key–value pairs** that are attached to every metric collected by the profile.

They don’t depend on SNMP data and remain constant for all devices using the profile.

**Typical uses**:

- Add environment or deployment identifiers (for example, `environment`, `region`, or `service`).
- Simplify filtering, grouping, and alerting across metrics from multiple devices.
- Provide consistent context (for example, datacenter or team ownership).

```yaml
static_tags:
  - tag: environment
    value: production
  - tag: region
    value: us-east-1
  - tag: service
    value: network
```

**How it works**:

- Each tag is added to **all metrics** collected by the profile.
- Static tags are merged with any dynamic tags defined in `metric_tags`.
- Device-specific or dynamic tags always take precedence if they overlap.

### 7. virtual_metrics

The `virtual_metrics` section defines **calculated metrics** built from other metrics already collected by the profile.

They don’t query SNMP directly — instead, they reuse existing metric values to produce totals, sums, or fallbacks.

:::tip

See [**Virtual Metrics**](#virtual-metrics) for the complete reference, configuration options, and advanced examples.

:::

**Typical uses**:

- Combine related counters (for example, `in` + `out` traffic or errors).
- Create fallbacks (prefer 64-bit counters, fall back to 32-bit if missing).
- Aggregate or group metrics per tag (for example, total per interface or per type).

```yaml
  - name: ifTotalTraffic
    sources:
      - { metric: ifHCInOctets,  table: ifXTable, as: in }
      - { metric: ifHCOutOctets, table: ifXTable, as: out }
    chart_meta:
      description: Total traffic across all interfaces
      family: 'Network/Total/Traffic'
      unit: "bit/s"
```

**How it works**:

- Defines a new virtual metric named `ifTotalTraffic`.
- Uses existing metrics (`ifHCInOctets`, `ifHCOutOctets`) as sources.
- The `as` field names the resulting dimensions (`in`, `out`).
- The resulting chart behaves like a regular metric — visible in dashboards, alertable, and included in exports.

## Collecting Metrics

This section explains how SNMP data is structured and how it maps to metrics in a Netdata profile.

### Understanding SNMP Data

SNMP data is organized as a **hierarchical tree** of numeric identifiers called **OIDs** (**Object Identifiers**).

Each OID uniquely identifies a value on a device — similar to a file path in a filesystem.

```text
1.3.6.1.2.1.1.3.0
│ │ │ │ │ │ │ └── Instance (0 = scalar)
│ │ │ │ │ │ └──── Object (3 = sysUpTime)
│ │ │ │ │ └────── Branch: system (MIB-2)
│ │ │ └────────── MIB-2 root
└─ SNMP global prefix
```

- **MIBs** (Management Information Bases) are named collections of related OIDs.

  Examples: `IF-MIB` (interfaces), `IP-MIB` (IP statistics), `HOST-RESOURCES-MIB` (system info).
- Each OID maps to a **typed value**, such as `Counter64`, `Gauge32`, `Integer`, or `TimeTicks`.
- Some OIDs represent **single values** (scalars), while others represent **tables** of related values (rows).

### Scalar Metrics (Single Values)

Scalar metrics represent a **single value for the entire device**.

Their OIDs always end with `.0`, which denotes the **instance number** for a scalar object. The collector GETs the
OID exactly as written and does not append `.0`, so a scalar OID without its instance suffix returns no data.

```yaml
metrics:
  - MIB: HOST-RESOURCES-MIB
    symbol:
      OID: 1.3.6.1.2.1.1.3.0
      name: systemUptime
      scale_factor: 0.01  # Value is in hundredths of a second
      chart_meta:
        description: Time since the system was last rebooted or powered on.
        family: 'System/Uptime'
        unit: "s"
```

**What this does**:

- Collects the `sysUpTime` value once per device.
- The `.0` at the end indicates there is only **one instance** of this value.
- Common scalar metrics: device uptime, total memory, or overall temperature.

### Table Metrics (Multiple Rows)

Table metrics represent **lists of related values**, such as one entry per network interface, disk, or CPU.

Each row in a table is identified by an **index** appended to the base OID — for example:

```text
ifHCInOctets.1 = 1024
ifHCInOctets.2 = 2048
```

- `.1`, `.2`, … are `row indexes` that identify the instance (e.g., interface #1, interface #2).
- Each column (symbol) in the table has its own OID pattern but shares the same row indexes.
- The collector walks only `table.OID`. Every symbol and same-table tag OID MUST be a column under it
  (`<entry>.<column>`; `table.OID` may name the table or its entry). A same-table OID outside `table.OID` is never
  collected; the profile still loads, with a warning naming the row and OID. Read another table through a cross-table
  tag (`table:`).

Table metrics need at least one resolved tag to be emitted; without tags, they are skipped. Use non-empty identifying
tags to distinguish rows, such as an interface name or a tag derived from the row index. The SNMP row index is not
added to the emitted series identity automatically.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.31.1.1
      name: ifXTable
    symbols:
      - OID: 1.3.6.1.2.1.31.1.1.1.6
        name: ifHCInOctets
        chart_meta:
          description: Traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
        scale_factor: 8  # Octets → bits
    metric_tags:
      - tag: interface
        symbol:
          OID: 1.3.6.1.2.1.31.1.1.1.1
          name: ifName
```

**How Table Metrics Expand into Rows**

```text
SNMP Table: ifTable
───────────────────────────────────────────────
Index | ifName | ifHCInOctets
───────────────────────────────────────────────
1     | eth0   | 1024
2     | eth1   | 2048
───────────────────────────────────────────────

metric_tags:
  - tag: interface
    symbol:
      OID: 1.3.6.1.2.1.31.1.1.1.1   # ifName

Resulting metrics:
───────────────────────────────────────────────
ifHCInOctets{interface="eth0"} = 1024
ifHCInOctets{interface="eth1"} = 2048
───────────────────────────────────────────────
```

**How it works**:

1. The collector reads both columns (`ifHCInOctets` and `ifName`) from the same table.
2. It aligns rows using their shared SNMP index (`1`, `2`, …).
3. Each metric is emitted with its corresponding tag from the same row.

**What this does**:

- Collects traffic (`ifHCInOctets`) from each interface.
- Tags each row with its name (`ifName`) from the same index.
- Produces metrics like:
    ```text
    ifHCInOctets{interface="eth0"} = 1024
    ifHCInOctets{interface="eth1"} = 2048
     ```

### Metric Types

Each SNMP value has a data type that determines **how Netdata interprets and displays it**.

The collector automatically detects the appropriate **metric type** (e.g., `gauge` or `rate`), but you can override it manually.

**Automatic Type Detection**

| SNMP Type                | Default Netdata Type | Typical Use                          |
|--------------------------|----------------------|--------------------------------------|
| `Counter32`, `Counter64` | `rate`               | Network traffic, packet counters     |
| `Gauge32`, `Integer`     | `gauge`              | Temperatures, usage levels, statuses |
| `TimeTicks`              | `gauge`              | Uptime, time-based values            |

**Overriding the Metric Type**

You can explicitly set a metric’s type using the `metric_type` field inside a symbol definition.

The legacy metric-row `metric_type` also remains supported. For scalar rows it
supplies the symbol's default type; for table rows it supplies the default for
each column. An explicit `symbol.metric_type` or `symbols[].metric_type` takes
precedence. With neither override, Netdata derives the type from the SNMP PDU.
Prefer setting the type on each symbol in new profiles.

The retired `constant_value_one` field is ignored. Metric symbols still require an OID;
this field neither generates a constant metric nor suppresses an OID-backed metric.


```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
        metric_type: gauge  # Override default 'rate'
```

**What this does**:

- Forces `ifInOctets` to be treated as a **gauge** (instantaneous value) instead of a rate.
- Normally, `Counter` types are automatically converted to per-second rates.

### Chart Metadata

Each metric or virtual metric can include an optional `chart_meta` block that defines how it appears in Netdata charts.

This metadata **does not affect data collection** — it only controls how the chart is **named** and **grouped**  in the Netdata dashboard.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
        chart_meta:
          description: Inbound network traffic
          family: 'Network/Interface/Traffic/In'
          unit: "bit/s"
```

| Field         | Type   | Required | Description                                                                                       |
|---------------|--------|----------|---------------------------------------------------------------------------------------------------|
| `description` | string | no       | Human-readable description shown in dashboards and alerts.                                        |
| `family`      | string | no       | Chart grouping path (slashes `/` define hierarchy). Helps organize charts by system or subsystem. |
| `unit`        | string | no       | Display unit, e.g. `"bit/s"`, `"%"`, `"{status}"`, `"Cel"`.                                       |
| `type`        | string | no       | Optional chart style override: `line`, `area`, or `stacked`. Defaults depend on metric type.      |

## Adding Tags to Metrics

Tags add **context and identity** to SNMP metrics.

They let you distinguish between instances (for example, which interface, disk, or IP) and allow filtering and grouping in the Netdata UI.

**The collector**:

- Attaches tags to each metric as labels.
- Uses tags to differentiate rows when building charts.
- Requires at least one tag for every **table metric** (to identify each row).

**Key Concepts**:

| Concept                                         | Description                                                                                                                                   |
|-------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------|
| **Table metrics must have tags**                | Each table row must be uniquely identified by at least one tag (for example, interface name or index). Without tags, only one row is emitted. |
| **Scalar metrics don’t need tags for identity** | Scalars represent one value for the entire device, so tags are not part of their normal public identity contract.                             |
| **Static tags**                                 | Fixed values that never change (for example, datacenter, environment).                                                                        |
| **Dynamic tags**                                | Extracted from SNMP data — from table columns, related tables, or row indexes.                                                                |
| **Global tags**                                 | Defined in the profile’s top-level `metric_tags` section and applied to all metrics.                                                          |

**Tag Types and Available Transformations**:

| Tag Type            | Description                                                     | Supported Transformations                                                     |
|---------------------|-----------------------------------------------------------------|-------------------------------------------------------------------------------|
| **Static**          | Fixed tags with constant values.                                | None (value is fixed).                                                        |
| **Same-Table**      | Values from columns in the same table as the metric.            | `mapping`, `extract_value`, `match_pattern` + `match_value`, `match` + `tags` |
| **Cross-Table**     | Values from another table.                                      | `mapping`, `extract_value`, `match_pattern` + `match_value`, `match` + `tags` |
| **Index-Based**     | Values derived from the OID index of each row.                  | `mapping` (optional)                                                          |
| **Index Transform** | Adjusts multi-part indexes so cross-table tags align correctly. | — (structural, not a transformation)                                          |

**Summary**:

- Each **table metric** must define at least one **tag source** (`metric_tags`) to distinguish rows.
- Tags can come from **the same table**, **another table**, or the **row index** itself.
- Scalar metrics do not use tags for identity. Internal bundled profiles may
  attach sidecar scalar values to hidden carrier metrics, but that is not a
  stable public authoring contract.
- Tag transformations (`mapping`, `extract_value`, `match_pattern`, `match + tags`) can modify or extract parts of raw values.
- **Static tags** apply globally and are not transformed.
- **Index transformations** are a special mechanism used only for aligning multi-part indexes between tables.
- Avoid reusing built-in device label names such as `sysName`, `address`,
  `vendor`, `model`, and `device_type` for row tags. Those keys are reserved
  for collector-provided device metadata labels.

**How the Collector Matches Values and Tags**:

```text
SNMP Table (ifTable)
───────────────────────────────────────────────
Index | ifDescr        | ifInOctets
───────────────────────────────────────────────
1     | eth0           | 1024
2     | eth1           | 2048
───────────────────────────────────────────────

metric_tags:
  - tag: interface
    symbol:
      OID: 1.3.6.1.2.1.2.2.1.2   # ifDescr

Resulting metrics:
───────────────────────────────────────────────
ifInOctets{interface="eth0"} = 1024
ifInOctets{interface="eth1"} = 2048
───────────────────────────────────────────────
```

How it works:

1. The collector walks the table and collects both columns: `ifInOctets` (value) and `ifDescr` (tag source).
2. It aligns them by their shared SNMP index (`1`, `2`, …).
3. Each metric row is tagged with the corresponding column value from the same index.

**Cross-Table Example**:

```text
SNMP Tables: ifTable + ifXTable
───────────────────────────────────────────────
ifTable.ifInOctets.1  = 1024
ifTable.ifInOctets.2  = 2048

ifXTable.ifName.1     = "eth0"
ifXTable.ifName.2     = "eth1"
───────────────────────────────────────────────

metric_tags:
  - tag: interface
    table: ifXTable
    symbol:
      OID: 1.3.6.1.2.1.31.1.1.1.1   # ifName

Result:
───────────────────────────────────────────────
ifInOctets{interface="eth0"} = 1024
ifInOctets{interface="eth1"} = 2048
───────────────────────────────────────────────
```

How it works:

- The collector collects metrics from `ifTable` but fetches tag values from `ifXTable`.
- It matches rows from both tables using their shared index (`.1`, `.2`, …).
- The `interface` tag is populated from `ifXTable.ifName` for each matching row

### Static

Static tags define **fixed key–value pairs** that are attached to metrics without being collected from SNMP.

They are useful for identifying **environment**, **location**, or other context that applies to all collected data.

#### Profile-level Static Tags

Profile-level static tags apply to **all metrics** defined in the profile.

```yaml
# Global static tags (applied to all metrics)
static_tags:
  - tag: datacenter
    value: "DC1"
  - tag: environment
    value: "production"
```

**What this does**:

- These tags are injected into every metric reported by the profile.

**Typical use cases**:

- Identify the datacenter, region, or cluster where the device belongs.
- Mark metrics from staging or production environments.
- Add organization-wide context that doesn’t depend on SNMP data.

#### Metric-level Static Tags

Metric-level static tags apply to **specific metrics only**.

```yaml
# Metric-specific static tags
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
    static_tags:
      - tag: "source"
        value: "snmp"
      - tag: "interface_type"
        value: "physical"
```

**What this does**:

- Adds the tags `source=snmp` and `interface_type=physical` only to the `ifInOctets` metric.
- Does not affect other metrics in the same profile.

> Metric-level static tags are technically supported but rarely needed.
> In most cases, prefer profile-level `static_tags` for consistency and simplicity.

### Same-Table

Same-table tags extract values from **columns in the same SNMP table** as the metric.

They are the most common way to label per-row metrics with identifiers like interface names or indexes.

**The collector**:

- Retrieves both the metric value and the tag column from the same table row.
- Automatically aligns rows by their shared index.
- Adds the tag to every metric collected from that row.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
    metric_tags:
      - tag: interface
        symbol:
          OID: 1.3.6.1.2.1.2.2.1.2
          name: ifDescr
```

**What this does**:

- Collects `ifInOctets` (input bytes) for each row in `ifTable`.
- Reads the `ifDescr` column from the same table to label each row.
- Produces metrics like:
    ```text
    ifInOctets{interface="eth0"} = 1000
    ifInOctets{interface="eth1"} = 2000
    ```

### Cross-Table

Cross-table tags let you **use data from another SNMP table** as a tag source.

**The collector**:

- Reads tag values from the specified `table:` instead of the current one.
- Matches rows between tables by their **index**.
- When index structures differ, an optional `index_transform` can modify the current table’s index to align it with the target.
- When a column value supplies the next row key, `index_from` follows one or more such columns in order.
- When the target table is keyed differently, an optional `lookup_symbol` can match a transformed index value against a column in the target table and then read tags from the matched row.

#### Same Index

Two tables are said to have the **same index** when their row identifiers (OID suffixes after the base OID) are identical — meaning they describe the same entity.

In practice, this means that the row number (index) in one table corresponds directly to the same row in another.

For example:

```text
ifTable.ifInOctets.2  = 123456
ifXTable.ifName.2     = "xe-0/0/1"
```

Both OIDs end with `.2`, so they refer to the same interface.

This allows you to use `ifName` (from `ifXTable`) as a tag for metrics collected from `ifTable`.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
    metric_tags:
      - tag: interface
        table: ifXTable
        symbol:
          OID: 1.3.6.1.2.1.31.1.1.1.1
          name: ifName
```

**What this does**:

- Collects `ifInOctets` from `ifTable`.
- Finds the row with the same index in `ifXTable` (e.g., `.2`).
- Uses `ifName` as the `interface` tag.
- Produces metrics like:
    ```text
    ifInOctets{interface="xe-0/0/1"} = 123456
    ```

#### With Index Transformation

Some tables describe related data but use **different index structures** — meaning their OID suffixes don’t line up directly.

For example, in `ipIfStatsTable` the index contains **two parts**:

```text
ipIfStatsTable.ipIfStatsHCInOctets.2.1 = 38560
ipIfStatsTable.ipIfStatsHCInOctets.2.2 = 44408
```

Here:

- The first component (`2`) is the **IP version** (e.g., 2 = IPv4, 3 = IPv6).
- The second component (`1`, `2`, `3`, …) is the **interface index**.
- `ifXTable`, on the other hand, uses only the interface index (`1`, `2`, `3`, …).

Because the indexes differ, they can’t be matched directly.

To fix this, use `index_transform` to **select only the relevant part of the index** so it matches the target table’s format.

```yaml
metrics:
  - MIB: IP-MIB
    table:
      OID: 1.3.6.1.2.1.4.31.3
      name: ipIfStatsTable
    symbols:
      - OID: 1.3.6.1.2.1.4.31.3.1.6
        name: ipIfStatsHCInOctets
        chart_meta:
          description: Total inbound IP octets (including errors)
          family: 'Network/Interface/IP/Traffic/Total/In'
          unit: "bit/s"
        scale_factor: 8
    metric_tags:
      - tag: _interface
        table: ifXTable
        symbol:
          OID: 1.3.6.1.2.1.31.1.1.1.1
          name: ifName
        index_transform:
          - start: 1
            end: 1
```

**What this does**:

- Collects IP traffic metrics from `ipIfStatsTable`.
- Keeps only the **second index element** (`start: 1`, `end: 1`) from `2.1` → becomes `1`.
- Looks up that interface index in `ifXTable` to find the corresponding `ifName`.
- Produces:
    ```yaml
    ipIfStatsHCInOctets{_interface="xe-0/0/1"} = 38560
    ```

##### How `index_transform` Works

`index_transform` tells the collector which parts of the current table’s index to keep when matching rows across tables.

| Concept            | Example                                                                                       |
|--------------------|-----------------------------------------------------------------------------------------------|
| **Original index** | `2.1` (from `ipIfStatsTable`) → `[ipVersion, ifIndex]`                                        |
| **Target index**   | `1` (from `ifXTable`)                                                                         |
| **Transform**      | `index_transform: [ { start: 1, end: 1 } ]`                                                   |
| **Result**         | The collector keeps only the **second element** (`ifIndex = 1`), which now matches `ifXTable` |

**In short**:

- `start` and `end` positions are **zero-based** (0 = first index element).
- Each range defines which parts of the index to keep.
- You can list multiple ranges to combine non-contiguous parts.
- `drop_right` can be used instead of `end` when you need to keep a variable-length prefix of the index and trim a fixed number of trailing elements.
- The goal is to make the current table’s index **match** the target table’s index so tags align correctly.

Example with `drop_right`:

```yaml
metric_tags:
  - tag: peer_index
    table: peerTable
    symbol:
      OID: 1.2.3.4.5
      name: peerRemoteAs
    index_transform:
      - start: 0
        drop_right: 2
```

If the current row index is `1.192.0.2.1.1.128`, the transform keeps `1.192.0.2.1` and drops the trailing AFI / SAFI pair.

#### With Value Lookup (`lookup_symbol`)

Some vendor MIBs split related data across tables that do **not** share the same row index.

For example:

- a prefix-counter table may be indexed by `peerIndex.afi.safi`
- the peer table may be indexed by `routingInstance.localAddr.remoteAddr`
- but the peer table still contains a `peerIndex` column

In that case, `index_transform` alone is not enough:

- it can extract the current row's `peerIndex`
- but it cannot guess which peer-table row owns that `peerIndex`

Use `lookup_symbol` to tell the collector:

1. Extract a lookup value from the current row index
2. Find the row in the target table whose `lookup_symbol` column matches that value
3. Read the requested `symbol` from that matched row

```yaml
metrics:
  - MIB: BGP4-V2-MIB-JUNIPER
    table:
      OID: 1.3.6.1.4.1.2636.5.1.1.2.6.2
      name: jnxBgpM2PrefixCountersTable
    symbols:
      - OID: 1.3.6.1.4.1.2636.5.1.1.2.6.2.1.8
        name: bgpPeerPrefixesAccepted
    metric_tags:
      - tag: neighbor
        table: jnxBgpM2PeerTable
        symbol:
          OID: 1.3.6.1.4.1.2636.5.1.1.2.1.1.1.11
          name: jnxBgpM2PeerRemoteAddr
        lookup_symbol:
          OID: 1.3.6.1.4.1.2636.5.1.1.2.1.1.1.14
          name: jnxBgpM2PeerIndex
        index_transform:
          - start: 0
            end: 0
```

**What this does**:

- Collects accepted-prefix counters from the Juniper prefix table
- Takes the first index element from the current row (`peerIndex`)
- Scans `jnxBgpM2PeerTable.jnxBgpM2PeerIndex` for a matching value
- Reads `jnxBgpM2PeerRemoteAddr` from the matched peer-table row
- Produces metrics like:
    ```text
    bgpPeerPrefixesAccepted{neighbor="192.0.2.1"} = 1234
    ```

**Important behavior**:

- `lookup_symbol` is used for **cross-table tags** and typed BGP value fields
- it works together with `index_transform`, not instead of it
- if no row matches, the tag lookup fails for that row
- if one row matches, the collector reads the requested tag from that row
- if multiple rows match, the lookup succeeds only when all matched rows resolve to the same final tag value; conflicting values fail the lookup

#### Chained Value Keys (`index_from`)

Use `index_from` when a row contains a key for another table, possibly through several intermediate tables.
It is available on table `metric_tags` in `metrics`, `topology`, `licensing`, and `bgp` rows.

Resolution proceeds in order:

1. Apply the tag's `index_transform`, if present, to the original row index once.
2. For each `index_from` entry, read its `symbol` at the current key in its named `table`.
3. Convert/format that PDU, take the first `extract_value` capture if configured, apply
   `match_pattern`/`match_value`, and apply exact `mapping`. The result becomes the next key.
4. Use the final key with the tag's existing `table` and `symbol`. If `lookup_symbol` is also present,
   match that key against the lookup column before reading the final symbol.

Every entry requires `table`, `symbol.OID`, and `symbol.name`. A nonempty chain also requires the final table and
symbol, and cannot be combined with `index`. Scalar/global tags and typed BGP value fields do not accept `index_from`.
An empty list preserves ordinary tag behavior.
Chained lookup columns do not establish source rows, even when they refer back to the source table at another index.

Hop symbols accept `format`, `extract_value`, `match_pattern` with a nonempty `match_value`, and exact `mapping`.
They do not accept metric types, scale factors, chart metadata, numeric transforms, or bitmask mappings.
Extraction requires a capture group; a missing or empty capture, pattern mismatch, conversion failure, missing
instance, or empty result stops the chain and omits that tag. It never falls back to the original index.
This strict extraction applies to `index_from`; existing `lookup_symbol` extraction behavior is unchanged.

For example, a Cisco PoE row has a `(group, port)` index, not an ifIndex. The readable
`cpeExtPsePortEntPhyIndex` column provides its physical entity index. Appending `.0` selects the default logical
scope in ENTITY-MIB; the next hop accepts only an `ifIndex` RowPointer and extracts its index. The paired tags below
then read `ifName` and `ifAlias` without changing the PoE chart's group/port identity:

```yaml
metric_tags:
  - tag: _interface
    table: ifXTable
    MIB: IF-MIB
    symbol:
      OID: 1.3.6.1.2.1.31.1.1.1.1
      name: ifName
    index_from:
      - table: cpeExtPsePortTable
        symbol:
          OID: 1.3.6.1.4.1.9.9.402.1.2.1.11
          name: cpeExtPsePortEntPhyIndex
          match_pattern: '^([1-9][0-9]*)$'
          match_value: '$1.0'
      - table: entAliasMappingTable
        symbol:
          OID: 1.3.6.1.2.1.47.1.3.2.1.2
          name: entAliasMappingIdentifier
          extract_value: '^\.?1\.3\.6\.1\.2\.1\.2\.2\.1\.1\.([1-9][0-9]*)$'
  - tag: _if_alias
    table: ifXTable
    MIB: IF-MIB
    symbol:
      OID: 1.3.6.1.2.1.31.1.1.1.18
      name: ifAlias
    index_from:
      - table: cpeExtPsePortTable
        symbol:
          OID: 1.3.6.1.4.1.9.9.402.1.2.1.11
          name: cpeExtPsePortEntPhyIndex
          match_pattern: '^([1-9][0-9]*)$'
          match_value: '$1.0'
      - table: entAliasMappingTable
        symbol:
          OID: 1.3.6.1.2.1.47.1.3.2.1.2
          name: entAliasMappingIdentifier
          extract_value: '^\.?1\.3\.6\.1\.2\.1\.2\.2\.1\.1\.([1-9][0-9]*)$'
```

The collector acquires each required table through its existing shared routes and tag cache, then resolves each
hop from the collected columns. A chain does not make a network request per row. Synthetic dependency routes use
the common OID prefix of their referenced columns; a declared table producer retains its own scope. Fixed source
index prefixes are not propagated through value-derived keys. Cached tags keep their configured refresh interval;
a refreshed missing chain removes the corresponding labels from surviving table charts.
A failed required dependency walk suppresses the affected licensing or BGP row set; a successfully
walked table with a missing instance only omits that tag. BGP tables used exclusively for optional
descriptors follow the availability rules in [BGP Rows](#bgp-rows).

### Index-Based

Index-based tags extract values directly from the **OID index** of the SNMP table rather than from a column.

This is useful when a table encodes identifiers (like method, code, or port number) as part of the OID itself instead of storing them in separate columns.

**The collector**:

- Splits the table’s row index into numbered parts (1-based).
- For each `index:` rule, assigns a tag using the specified position in the index.
- Converts numeric index components to strings automatically.
- Attaches all resulting tags to the metric collected from that row.
- Can also derive tags from the full row index using `index_transform` plus `symbol.format`, `symbol.extract_value`, `symbol.match_pattern`, or `mapping`, even when there is no column OID for that tag.

```yaml
metrics:
  - MIB: SIP-COMMON-MIB
    table:
      name: sipCommonStatusCodeTable
      OID: 1.3.6.1.2.1.149.1.5.1
    symbols:
      - OID: 1.3.6.1.2.1.149.1.5.1.1.3
        name: sipCommonStatusCodeIns
        chart_meta:
          family: 'Network/VoIP/SIP/Response/StatusCode/In'
          description: Total number of response messages received with the specified status code
          unit: "{response}/s"
    metric_tags:
      - index: 1
        tag: applIndex
      - index: 2
        tag: sipCommonStatusCodeMethod
      - index: 3
        tag: sipCommonStatusCodeValue
```

**What this does**:

- Extracts the first three components of each row’s OID index and uses them as tags.
- For example, if the full OID is:
    ```text
    1.3.6.1.2.1.149.1.5.1.1.3.1.6.200
    ```
  The collector interprets:
    ```ini
    applIndex=1
    sipCommonStatusCodeMethod=6
    sipCommonStatusCodeValue=200
    ```
- Produces metrics like:
    ```text
    sipCommonStatusCodeIns{applIndex="1", sipCommonStatusCodeMethod="6", sipCommonStatusCodeValue="200"} = 42
    ```

Derived tag example from a transformed index:

```yaml
metric_tags:
  - tag: neighbor
    symbol:
      name: peerRemoteAddrIndex
      format: ip_address
    index_transform:
      - start: 1
        drop_right: 2
```

If the current row index is `1.192.0.2.1.1.128`, the collector:

- keeps the peer-address part only: `192.0.2.1`
- formats it as an IP address
- emits `neighbor="192.0.2.1"`

#### Compound Index Decoding (`index_decode`)

Use `index_decode` on a table metric tag when component boundaries depend on encoded
string lengths. Declare the **complete INDEX layout**, including components that this tag
does not select. `component` selects a logical component starting at **1**; it does not
count raw OID arcs.

Supported component types are:

- `integer`: one unsigned 32-bit OID arc; no `length` is allowed.
- `octet_string`: a length arc followed by that many octets, each in `0..255`.
  A zero-length variable string is valid. A positive `length: N` instead declares exactly
  N octets without a length prefix, as required by a fixed-width MIB INDEX component.

For the Juniper firewall INDEX `[filter-name, counter-name, counter-type]`, both names
are length-prefixed strings. Select the counter name using:

```yaml
metric_tags:
  - tag: counter_name
    symbol:
      name: jnxFWCounterName
      format: octet_string
    index_decode:
      components:
        - {type: octet_string}
        - {type: octet_string}
        - {type: integer}
      component: 2
```

The suffix `3.70.79.79.3.98.97.114.2` yields `counter_name="bar"`. A tag selecting
component 1 yields `FOO`; component 3 yields `2`. Keep all identity axes required by the
MIB: for example, a virtual-chassis port name also needs its member identifier.

Isilon quota domain IDs use one fixed 48-octet component:

```yaml
metric_tags:
  - tag: quota_domain_id
    symbol: {name: quotaDomainID, format: octet_string}
    index_decode:
      components: [{type: octet_string, length: 48}]
      component: 1
```

Decoding selects dotted decimal octets; `symbol.format: octet_string` explicitly converts
them to text bytes, preserving spaces, UTF-8 bytes and empty strings. `format: string`
retains the dotted decimal representation, preserving its existing behavior. Other final
formats such as `ip_address`, `hex`, and `mac_address` remain separate from layout decoding.

The complete suffix must fit the layout exactly. Truncated components, trailing arcs,
invalid lengths, nondecimal or overflowing arcs, and octets above 255 reject the row,
including errors in unselected components. Any later processing error for an `index_decode`
tag, such as an invalid final IP format or failed extraction, also rejects the whole row.
Rejected identity rows do not enter the tag cache and are removed on cached refresh;
healthy neighboring rows continue to collect. Ordinary, BGP and licensing table
processing retains only an error count and one representative error per table;
repeated warnings use the existing collection-cycle limiters.

`index_decode` is mutually exclusive with `index`, `index_transform`, `index_from`,
`table`, column OIDs, and `lookup_symbol`. It is supported by ordinary
table metric tags and typed-row `metric_tags`, including BGP, licensing and topology rows.
Scalar and global tags cannot use it. Typed BGP and licensing **value fields** retain
their existing index selectors; this extension applies to their row tags.

### Field Accessibility

SNMP profile symbols must only read objects that the source MIB exposes as
readable columns. Before adding or changing a `symbol.OID`, check the source
MIB object's `MAX-ACCESS` (SMIv2) or `ACCESS` (SMIv1).

Rules:

- `read-only`, `read-write`, and `read-create` objects can be read as
  `symbol.OID` values.
- `not-accessible`, `accessible-for-notify`, and `write-only` objects are not polling sources.
  Notification-only access permits a value in notifications, not a GET or WALK column.
- A `not-accessible` object that is part of a table `INDEX` can be derived from
  the row OID index using `index`, `index_transform`, or `index_decode`.
- A selector-scoped device or topology-role profile may override a generic row to read a
  `not-accessible` object only when a checked fixture or repeatable device
  capture proves that the device returns the object as a column and omits the
  standards-readable row anchor. Keep the exception in the narrowest matching
  profile, document it, and pin both profile resolution and fixture-backed
  collection.
- Keep SNMP index slicing in the profile YAML; keep format conversion in
  `symbol.format`.

The index extraction mechanisms use different counting bases:

- `index: N` is **1-based**: `index: 1` selects the first index component,
  `index: 2` the second, and so on. Use this to pick a single component.
- `index_decode.component` is **1-based** over logical MIB components, after decoding their widths.
- `index_transform: [{start: M, end: K}]` is **0-based** over the row index
  parts. `start: 0` is the first component. `end` is inclusive. Setting
  `end: 0` together with `start: N > 0` slices to the tail (`start: N` to the
  last index part) - useful for length-prefixed `OCTET STRING` index columns
  whose width depends on a sibling index component (e.g.
  `LLDP-MIB::lldpLocManAddr`, `IP-MIB::ipNetToPhysicalNetAddress`).

So `index: 1` and `index_transform: [{start: 0, end: 0}]` both extract the
first index component.

Typed BGP value fields also support `index_from_end: N`, where `N` is
1-based from the right side of the row index. Use it only when the target
INDEX component is a trailing component after a variable-length field, such as
AFI/SAFI after an `InetAddress` peer address.

Use exactly one row-index selector per typed BGP value: `index`,
`index_from_end`, or `index_transform`. Profile validation rejects typed BGP
values that set more than one of these selectors.

For typed BGP and licensing values, OID aliases resolve in this order:
`symbol.OID`, then `from`, then legacy `OID`. Collection, table-boundary validation,
and scalar inheritance identity use that same source. Prefer one source form per
value; new profiles should use `symbol` objects or `from`.

For typed BGP values, a non-empty `symbol.mapping` takes precedence over a value-level
`mapping`. Validation checks the same effective mapping used during collection, including
the canonical peer-state and AFI/SAFI values. Prefer one mapping location to avoid ambiguity.

Typed BGP cross-table value fields can also use `lookup_symbol` with
`table:` and `index_transform:`. This is needed when a BGP peer-family table is
indexed by a compact peer ID, but peer identity fields such as neighbor and
remote AS live in a peer table keyed by a different composite index. The
collector extracts the lookup value from the current row index, finds the row
in the referenced table whose `lookup_symbol` column has that value, and then
reads the requested typed value symbol from the matched row.

Examples:

- `Q-BRIDGE-MIB::dot1qTpFdbAddress` is `not-accessible` and is part of the
  `dot1qTpFdbEntry` index. Derive it from the row index and use
  `format: mac_address`.
- `IP-MIB::ipNetToPhysicalIfIndex`,
  `IP-MIB::ipNetToPhysicalNetAddressType`, and
  `IP-MIB::ipNetToPhysicalNetAddress` are `not-accessible` index components.
  Derive them from the row index. The physical MAC value,
  `ipNetToPhysicalPhysAddress`, is readable and can stay as a column symbol.
- `IP-MIB::ipAddressAddr` is a `not-accessible` `ipAddressTable` index
  component. For IPv4, constrain the readable `ipAddressIfIndex` anchor to the
  type-and-length prefix `1.4` and keep the transformed suffix raw. The
  consumer MUST require exactly four decimal octets in `0..255`; the walk root
  alone cannot reject extra suffix components.
  `ipAddressType`, `ipAddressPrefix`, `ipAddressStatus`, and
  `ipAddressRowStatus` are readable tag sources.
- `LLDP-MIB::lldpLocManAddrSubtype` and `LLDP-MIB::lldpLocManAddr` are
  `not-accessible` index components. Anchor the row on a readable column such as
  `lldpLocManAddrLen`, then derive subtype and address from the row index. Use
  `format: hex` for the address bytes so non-IP management-address subtypes are
  preserved; topology normalization converts IP-compatible bytes later.
- `LLDP-MIB::lldpRemManAddrSubtype` and `LLDP-MIB::lldpRemManAddr` are also
  `not-accessible` index components. Anchor the generic row on readable
  `lldpRemManAddrIfSubtype`; derive subtype with `index: 4`, retain the declared
  address length with `index: 5`, and derive address bytes with
  `index_transform: [{start: 5}]` plus `format: hex`. The topology consumer
  rejects a row when the declared length is outside the MIB's `1..31` range or
  does not match the encoded byte count.

Audit recipe:

```bash
rg -n -C 4 'OBJECT-TYPE|MAX-ACCESS[[:space:]]+(not-accessible|accessible-for-notify)|ACCESS[[:space:]]+(not-accessible|write-only)' path/to/MIB
rg -n 'name:[[:space:]]*(dot1qTpFdbAddress|ipAddressAddr|ipNetToPhysicalIfIndex|ipNetToPhysicalNetAddressType|ipNetToPhysicalNetAddress|lldpLocManAddrSubtype|lldpLocManAddr|lldpRemManAddrSubtype|lldpRemManAddr)\b' src/go/plugin/go.d/config/go.d/snmp.profiles
```

Any polling profile hit for a non-pollable object is valid only when the tag is
index-derived without a `symbol.OID`, or when it satisfies the proof-gated,
selector-scoped device exception above.

#### Stock Polling Source Guard

The source guard checks every effective consumer after profile inheritance. A
capture-proven device exception must retain its exact selector on every concrete
consumer, including consumers that inherit the source; a generic profile must
never broaden that exception to other devices.

`TestStockProfiles_PollingAccessibility` runs with the normal profile tests and needs no
installed MIB corpus. It checks actual acquisition sources, including legacy OID/from
aliases, YAML anchors, typed fields and lookup columns; abstract table roots are excluded.
Its exact source facts and pinned source-file hashes live in
`ddsnmp/testdata/profile-mib-access.json`. Existing unresolved sources are recorded by
profile, field role, declared module and OID; that baseline does not authorize a new source.
Nearest ancestors are not evidence that a column is readable.

From `src/go`, verify the manifest against the MIB corpus revision recorded in that file:

```bash
NETDATA_SNMP_MIB_DIRS=<pinned-mibs> go test -count=1 ./plugin/go.d/collector/snmp/ddsnmp \
  -run 'TestStockProfiles_(PollingAccessibility|AccessManifestAgainstMIBs)'
```

To add exact source evidence, use the same pinned corpus and add `NETDATA_SNMP_MIB_REFRESH=1`
to the command. Inspect the manifest diff and rerun without refresh. Refresh does not grow
the unresolved baseline and rejects changed hashes for existing pinned source files;
resolve missing objects or review an explicit baseline change instead of allowing unknown inputs.
The guard resolves objects and parent rows in their declared modules, including modules
that share numeric OIDs.

Only the three exact RB750Gr3 source roles covered by the selector, deviation comment and
checked capture projection are exempted. `TestProfileAccessibility_RB750CaptureEvidence`
checks that projection. There is no vendor-wide or OID-only exemption; generic profiles
must derive inaccessible INDEX values from the row suffix.

## Tag Transformation

Tag transformations let you **modify or extract parts of SNMP values** to produce clear, human-readable tags.

Metadata symbols and SNMP-value metric tags support formatting, extraction, replacement,
and mapping. Global, same-table, and cross-table metric tags also support `match` + `tags`
to emit multiple labels. Metadata fields do not support that multi-tag form.

**Available Tag Transformations**:

| Transformation                   | Purpose                                         | Example Input → Output                                           |
|----------------------------------|-------------------------------------------------|------------------------------------------------------------------|
| `format`                         | Convert the raw SNMP value before tag parsing.  | `0x18fd74331a9c → "18fd74331a9c"`                                |
| `mapping`                        | Replace numeric/string codes with names.        | `1 → "ethernet"`, `161 → "lag"`                                  |
| `extract_value`                  | Extract a substring via regex (first group).    | `"RouterOS CCR2004-16G-2S+" → "CCR2004-16G-2S+"`                 |
| `match_pattern` + `match_value`  | Replace the value using regex groups or static. | `"Palo Alto Networks VM-Series firewall" → "VM-Series firewall"` |
| `match` + `tags` (multiple tags) | Create **several** tags from one value.         | `"xe-0/0/1" → if_family=xe, fpc=0, pic=0, port=1`                |

**Combination & Behavior**:

| Rule                        | Description                                                                                                                                   |
|-----------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------|
| **Where**                   | Metadata transformations belong inside `symbol` or `symbols[]`. For metric tags, regex extraction/replacement and format belong inside `symbol`; mapping and `match` + `tags` belong on the tag. |
| **Order of application**    | `format` → `extract_value` → `match_pattern` + `match_value` → `mapping` → `match` + `tags` (metric tags only). Every configured step runs on the preceding result. |
| **No match behavior**       | • `extract_value`: keeps the original value.<br/>• `match_pattern`: skips the value (tag not emitted).<br/>• `match` + `tags`: emits no tags. |
| **Metadata fallback**        | For metadata `symbols`, an extraction mismatch tries the next symbol; the last symbol retains the original value on an extraction miss. The first non-empty result wins. |
| **Mapping key consistency** | Keys in a `mapping` must all be the same type — all numeric or all string.                                                                    |
| **Mapping modes**           | Tags and metadata support only exact-match mapping. Use `mapping.items`; `mapping.mode` is optional and defaults to exact.                    |
| **Safety**                  | Keep regexes simple and, when possible, **anchor them** (e.g. `^pattern$`) to prevent unwanted matches.                                       |

For example, extracting `1` from `value=1` and mapping `1` to `up` emits `up`.
Combining transformations now applies the entire sequence; older releases selected only
one operation for SNMP-value metric tags. Extraction without a match retains the input;
replacement or final multi-tag matching without a match emits no tag.

Raw index tags keep a different order: index selection → extraction → replacement →
`symbol.format` → mapping. Their regex misses reject the tag because index parsing failed.
They do not support the multi-tag `match` + `tags` form.

**Quick Syntax Recap**:

- `mapping`
    ```yaml
    mapping:
      items:
        6: "ethernet"
        161: "lag"
    ```
- `extract_value`
    ```yaml
     extract_value: 'RouterOS ([A-Za-z0-9-+]+)'   # first capture group is used
     ```

- `match_pattern` + `match_value`
    ```yaml
    match_pattern: 'Palo Alto Networks\s+(PA-\d+ series firewall|VM-Series firewall)'
    match_value: '$1'   # or a static value like 'Router' when matched
    ```
- `match` + `tags` (multiple tags)
    ```yaml
    match: '^([A-Za-z]+)[-_]?(\d+)\/(\d+)\/(\d+)$'
    tags:
      if_family: $1
      fpc: $2
      pic: $3
      port: $4
    ```

- `format`
    ```yaml
    symbol:
      OID: 1.3.6.1.2.1.17.1.1.0
      name: dot1dBaseBridgeAddress
      format: hex
    ```

### Format

Use `format` when the raw SNMP value must be converted before tag or metadata processing.

**The collector**:

- Applies `format` when converting the raw SNMP value to a string.
- Then applies the configured tag or metadata transformations to that formatted string.
- Supports the same `format` values accepted by `symbol` definitions elsewhere in the profile.

**Where it can be used**:

- `metadata.device.fields.<field>.symbol`
- `metadata.device.fields.<field>.symbols[]`
- `metric_tags[].symbol`

**Currently used by this profile set**:

- `format: octet_string` for text encoded as dotted decimal index octets; see
  [Compound Index Decoding](#compound-index-decoding-index_decode).
- `format: string` retains dotted decimal index text; it does not decode octets.
- `format: hex` for octet-string values such as:
  - MAC addresses
  - binary management-address values
  - capability bitmaps

**Example**:

```yaml
metadata:
  device:
    fields:
      bridge_base_address:
        symbol:
          OID: 1.3.6.1.2.1.17.1.1.0
          name: dot1dBaseBridgeAddress
          format: hex
```

### Mapping

Use `mapping` to replace raw tag values with **human-readable text labels**.

`mapping.mode` is optional here and defaults to exact. `bitmask` mode is not supported for tags or metadata.

**The collector**:

- Looks up the raw value in the mapping table.
- Replaces it with the corresponding string.
- If the value is not found in the mapping, the **original value** is **kept**.
- Keys can be numeric or string, but must be consistent in type.
- Mapping is applied to tag values from `metadata` or `metric_tags`.

```yaml
metrics:
  - MIB: IF-MIB
    table:
      OID: 1.3.6.1.2.1.2.2
      name: ifTable
    symbols:
      - OID: 1.3.6.1.2.1.2.2.1.10
        name: ifInOctets
    metric_tags:
      - tag: if_type
        symbol:
          OID: 1.3.6.1.2.1.2.2.1.3
          name: ifType
        mapping:
          items:
            1: "other"
            6: "ethernet"
            24: "loopback"
            131: "tunnel"
            161: "lag"
```

**What this does**:

- Replaces numeric interface type codes (1, 6, 24, 131, 161) with readable names (`other`, `ethernet`, `loopback`, `tunnel`, `lag`).
- If a device reports an unknown type, the original numeric value is used.
- Works identically for `metadata` fields and `metric_tags`.
- Legacy flat-map syntax remains supported for backward compatibility:
  `mapping: { 6: "ethernet", 161: "lag" }`

### Extract Value

Use `extract_value` to capture a part of a string using a **regular expression**.

**The collector**:

- Applies the pattern to the raw value.
- Replaces the value with the **first capture group** `( … )`.
- Keeps the **original value** if no match is found.
- Searches anywhere in the string unless you anchor the pattern with `^` or `$`.
- Uses the **first non-empty** result when multiple `symbols` are defined.

```yaml
metadata:
  device:
    fields:
      model:
        symbols:
          # Example: 'RouterOS CCR2004-16G-2S+' → 'CCR2004-16G-2S+'
          - OID: 1.3.6.1.2.1.1.1.0
            name: sysDescr
            extract_value: 'RouterOS ([A-Za-z0-9-+]+)'
          # Example: 'CSS326-24G-2S+ SwOS v2.13' → 'CSS326-24G-2S+'
          - OID: 1.3.6.1.2.1.1.1.0
            name: sysDescr
            extract_value: '([A-Za-z0-9-+]+) SwOS'
```

### Match Pattern

Use `match_pattern` and `match_value` together to build a tag value using multiple **regex capture groups**.

**The collector**:

- Tests the value against the regular expression in `match_pattern`.
- If it **matches**, replaces the value with `match_value`.
- Within `match_value`, you can reference **capture groups** using `$1`, `$2`, `$3`, etc.
- If the value **does not match**, it is skipped (ignored).
- Works both for reformatting captured text and for assigning a static replacement when matched.

**Example 1 — Reformat using capture groups**:

```yaml
metadata:
  device:
    fields:
      product_name:
        symbol:
          OID: 1.3.6.1.2.1.1.1.0
          name: sysDescr
          match_pattern: 'Palo Alto Networks\s+(PA-\d+ series firewall|WildFire Appliance|VM-Series firewall)'
          match_value: "$1"
          # Examples:
          #  - Palo Alto Networks VM-Series firewall  →  VM-Series firewall
          #  - Palo Alto Networks PA-3200 series firewall  →  PA-3200 series firewall
          #  - Palo Alto Networks WildFire Appliance  →  WildFire Appliance
```

**Example 2 — Assign static value on match**:

```yaml
metadata:
  device:
    fields:
      type:
        symbols:
          - OID: 1.3.6.1.2.1.1.1.0
            name: sysDescr
            # RouterOS devices
            match_pattern: 'RouterOS (CCR.*)'
            match_value: 'Router'
```

### Match (Multiple Tags)

Use `match` and `tags` to create **multiple tags** from a single SNMP value using a **regular expression** with capture groups.

**The collector**:

- Applies the regex in match to the raw value.
- If it `matches`, creates all tags listed under `tags`, substituting `$1`, `$2`, `$3`, etc. from the capture groups.
- If it **doesn’t match**, none of those tags are added.
- Tags that resolve to an **empty capture** are not added.

**Example 1 — Split OS name and model from sysDescr (metadata)**:

```yaml
metadata:
  device:
    fields:
      type:
        symbols:
          - OID: 1.3.6.1.2.1.1.1.0
            name: sysDescr
            match: '^(\S+)\s+(.*)$'
            tags:
              os_name: $1    # e.g. 'RouterOS'
              model: $2      # e.g. 'CCR2004-16G-2S+'
```

> Input like `RouterOS CCR2004-16G-2S+` becomes: `os_name=RouterOS`, `model=CCR2004-16G-2S+`.

**Example 2 — Derive multiple labels from interface names (metric_tags)**:

```yaml
metric_tags:
  - symbol:
      OID: 1.3.6.1.2.1.2.2.1.2
      name: ifDescr
    match: '^([A-Za-z]+)[-_]?(\d+)\/(\d+)\/(\d+)$'
    tags:
      if_family: $1   # e.g. 'xe' or 'ge' or 'GigabitEthernet' → 'GigabitEthernet'
      fpc: $2         # '0'
      pic: $3         # '0'
      port: $4        # '1'
```

- Handles common patterns like `xe-0/0/1`, `ge-0/0/0`, or `GigabitEthernet1/0/24`.
- Output tags might be: `if_family=xe`, `fpc=0`, `pic=0`, `port=1`.

## Value Transformation

Value transformations let you **decode, process, or normalize raw SNMP symbol values** before they are stored and charted.

For metrics, they are applied **per symbol (per OID)** during SNMP data
collection and are **not applied to virtual metrics**.

`format` is the exception to the "metric values only" rule: it is symbol
decoding, so it also applies when the same symbol is used for metric tags or
device metadata. After decoding, metric tags and device metadata follow their
own supported transformation rules.

These transformations are typically used to:

- Extract numeric substrings from mixed strings.
- Scale or convert units (bytes → bits, megabits → bits).
- Map discrete states (1 = up, 2 = down, etc.) into named dimensions.

**Available Value Transformations**:

| Transformation                  | Purpose                                                                                | Example Input → Output              |
|---------------------------------|----------------------------------------------------------------------------------------|-------------------------------------|
| `mapping`                       | Convert numeric or string codes into state dimensions.                                 | `1 → up`, `2 → down`, `3 → testing` |
| `extract_value`                 | Extract a numeric substring via regex.                                                 | `"23.8 °C" → "23"`                  |
| `format`                        | Decode raw SNMP data into a value shape before other processing.                       | DateAndTime bytes → unix timestamp  |
| `scale_factor`                  | Multiply values by a constant to adjust units.                                         | `5 (MBps) × 8 → 40 (Mbps)`          |
| `match_pattern` + `match_value` | Replace string metric values using regex groups or static text before numeric parsing. | `"state=2" → "2"`                   |

**Combination & Behavior**:

| Rule                      | Description                                                                                                                                                                                                                                                                                                                                              |
|---------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| **Where**                 | Metric value transformations are used inside `metrics[*].symbol` or `metrics[*].symbols[]`; `format` also applies when symbols are used for metric tags or device metadata. |
| **Order of application**  | For string-decoded metric values: 1️⃣ `format` (if present) → 2️⃣ `extract_value` (if present) → 3️⃣ `match_pattern` + `match_value` (if present) → 4️⃣ `mapping` → 5️⃣ numeric parsing → 6️⃣ `scale_factor`. Ordinary numeric PDUs skip the string-only `extract_value` and `match_pattern` steps and use numeric parsing → `mapping` → `scale_factor`. |
| **Scale factor position** | `scale_factor` is always applied **last**, after all other metric value transformations. It cannot be combined with `mapping.mode: bitmask`.                                                                                                                                                                                                             |
| **String base parsing**   | String-like values are parsed as base-10 by default. If `format: hex` is set, extracted values are parsed as base-16.                                                                                                                                                                                                                                    |
| **Data type handling**    | Metric values are integers, including multi-value dimensions: float PDUs and scaled results are truncated toward zero (`scale_factor: 0.01` turns `119` into `1`).                                                                                                                                                                                       |
| **Error handling**        | `extract_value` keeps the original value when it does not match; `match_pattern` fails the metric value when it does not match; no-value `format` sentinels are treated as missing.                                                                                                                                                                      |
| **Applicability**         | Metric value transformations affect metric values only; `format` also decodes tag and metadata symbol values.                                                                                                                                                                                                                                            |
| **Mapping syntax**        | `mapping.items` defines the lookup table. `mapping.mode` is optional and defaults to exact. Legacy flat-map syntax remains supported for backward compatibility.                                                                                                                                                                                         |
| **Mapping behavior**      | Exact mode preserves the legacy exact-match/remap behavior. `bitmask` mode is metric-value only: every mapped bit becomes a dimension, the raw numeric value is preserved, key `0` matches only raw value `0`, and unknown bits are ignored.                                                                                                             |

**Quick Syntax Recap**:

- `mapping`
    ```yaml
    mapping:
      items:
        1: up
        2: down
        3: testing
    ```

- `mapping` (bitmask mode)
    ```yaml
    mapping:
      mode: bitmask
      items:
        1: internalError
        128: processorPresent
        1024: processorThrottled
    ```

- `extract_value`
    ```yaml
    extract_value: '(\d+)'   # First capture group is used
    ```

- `format: hex`
    ```yaml
    format: hex
    extract_value: '^([0-9a-f]{2})'   # First byte of an OCTET STRING
    ```

- `format: snmp_dateandtime`
    ```yaml
    format: snmp_dateandtime   # SNMPv2-TC DateAndTime OCTET STRING -> unix timestamp
    ```

- `format: text_date`
    ```yaml
    format: text_date   # Textual dates such as "2026-12-31" -> unix timestamp
    ```

- `scale_factor`
    ```yaml
    scale_factor: 8   # Octets → bits
    ```

### Mapping

Use `mapping` to convert raw metric values into **state dimensions** or **decoded bitmask dimensions**.

`mapping.mode` defaults to exact. Use `mapping.mode: bitmask` when the raw metric value is a flag field where multiple bits may be set at the same time.

In exact mode, the emitted dimension names come from the **string side** of the mapping:

- Numeric key -> string value (`1: up`) emits dimensions named after the mapped string values (`up`, `down`, ...).
- String key -> numeric value (`OK: 0`) first normalizes the value to the numeric target, then emits dimensions named after the original string keys (`OK`, `WARNING`, ...).
- Numeric key -> numeric value is treated as value normalization only and does not emit multi-value dimensions.

**The collector**:

- Evaluates the value against `mapping.items`.
- In exact mode, creates dimensions using the mapping's string labels, following the rules above.
- Sets that dimension to `1` if the current value matches the key, or `0` otherwise.
- In bitmask mode, sets every mapped dimension whose bit is active to `1`, and inactive mapped bits to `0`.
- If the value doesn’t match any exact key, all exact-mode dimensions are `0`.
- `mapping.mode: bitmask` works only for **metric values**, not for tags or metadata.
- `mapping.mode: bitmask` keys must be `0` or a single power-of-two bit from `1` through `9223372036854775808` (bits 0–63).
- Bitmask values support unsigned 64-bit numeric, decimal-string, and hexadecimal inputs. The internal raw `int64` value retains the same bits, so a value with bit 63 set has a negative raw representation; decoded dimensions remain `0` or `1`.
- `scale_factor` cannot be combined with `mapping.mode: bitmask`.
- If multiple bit keys map to the same dimension, that dimension is active when any mapped bit is active.

```yaml
metrics:
  - OID: 1.3.6.1.2.1.2.2.1.7
    name: ifAdminStatus
    chart_meta:
      description: Current administrative state of the interface
      family: 'Network/Interface/Status/Admin'
      unit: "{status}"
    mapping:
      items:
        1: up
        2: down
        3: testing
```

**What this does**:

- Converts SNMP integer values (1, 2, 3) into a **multi-value metric** with dimensions `up`, `down`, and `testing`.
- The dimension corresponding to the current value reports `1`; all others report `0`.
- Legacy flat-map syntax remains supported and is equivalent to exact mode.
- For string -> numeric exact mappings, the emitted dimensions use the original string keys instead of the normalized numeric values.

Bitmask example:

```yaml
metrics:
  - table:
      OID: 1.3.6.1.4.1.674.10892.1.1100.32
      name: processorDeviceStatusTable
    symbols:
      - OID: 1.3.6.1.4.1.674.10892.1.1100.32.1.6
        name: processorDeviceStatusReading
        mapping:
          mode: bitmask
          items:
            1: internalError
            2: thermalTrip
            32: configurationError
            128: processorPresent
            256: processorDisabled
            512: terminatorPresent
            1024: processorThrottled
```

**What this does**:

- Treats the raw value as a bitmask where multiple bits can be active at once.
- Emits a multi-value metric with one dimension per mapped bit.
- Requires each declared key to represent either `0` or exactly one bit.
- Preserves the raw numeric metric value alongside the decoded dimensions.
- Ignores active bits that are not declared in `mapping.items`.

### Extract Value

Use `extract_value` to extract a **numeric or string portion** from the raw SNMP value using a **regular expression**.

This is often used when a metric is encoded as a string that contains numeric data (e.g. `"23.8 °C"`).

**The collector**:

- Applies the regular expression to the raw SNMP value.
- Uses the **first capture group** `( … )` as the new metric value.
- If the pattern doesn’t match, the original value is kept.
- Works for any metric type (string or numeric).
- When multiple `symbols` are defined, the first non-empty result is used.

```yaml
metrics:
  - MIB: CORIANT-GROOVE-MIB
    table:
      OID: 1.3.6.1.4.1.42229.1.2.3.1.1
      name: shelfTable
    symbols:
      - OID: 1.3.6.1.4.1.42229.1.2.3.1.1.1.3
        name: coriant.groove.shelfInletTemperature
        # Example: "23.8 °C" → "23"
        extract_value: '(\d+)'
        chart_meta:
          description: Shelf inlet temperature
          family: 'Hardware/Shelf/Temperature/Inlet'
          unit: "Cel"
```

**What this does**:

- Applies the regex `(\d+)` to the string `"23.8 °C"`.
- Extracts only the numeric part `"23"` and uses it as the metric value.
- If the value doesn’t match, the original string is retained.
- Ideal for string metrics that embed numbers, units, or labels.
- If `format: hex` is also set, the extracted value is interpreted as hexadecimal before being stored as a metric.

### Format

Use `format` to decode raw SNMP values as a symbol is converted into its
textual or numeric representation.

For metric values, `format` runs before the rest of the value-processing
pipeline. For metric tags and device metadata, `format` runs before their own
supported extraction, match, and mapping rules. `scale_factor` remains
metric-value-only. Ordinary numeric PDUs do not pass through string-only
processing such as `extract_value` or `match_pattern` unless an explicit
string-decoding `format` routes them through the string processor first.

If a format yields no value (for example, `text_date` encounters a vendor
sentinel such as `0`, `4294967295`, `never`, or `n/a`), the result is treated
as missing. For metrics, no metric value is produced from that symbol. For
metric tags and device metadata, no tag or metadata value is produced from that
symbol.

Supported formats:

- `hex`: decodes OCTET STRING bytes to lowercase hexadecimal text.
- `ip_address`: decodes IP address values.
- `mac_address`: decodes MAC address values.
- `snmp_dateandtime`: decodes SNMPv2-TC `DateAndTime` OCTET STRING values
  into unix timestamps. The 11-octet form uses its embedded UTC offset. The
  8-octet form has no timezone fields, so the collector interprets it as UTC
  because the device timezone is unavailable.
- `text_date`: parses common textual date strings and epoch strings into
  unix timestamps. Vendor no-value sentinels such as `0`, `4294967295`,
  `never`, and `n/a` are treated as missing values.
- `uint32`: interprets integer values as unsigned 32-bit values.

```yaml
metrics:
  - MIB: EXAMPLE-MIB
    symbol:
      OID: 1.3.6.1.4.1.99999.1.1.0
      name: example.expiry_timestamp
      format: snmp_dateandtime
```

The decoded value becomes the metric value seen by later processing steps,
such as `extract_value`, `mapping`, `scale_factor`, or `transform`.

### Scale Factor

Use `scale_factor` to **multiply collected metric values** by a constant.

This transformation is typically used to convert between units (for example, bytes to bits).

**The collector**:

- Multiplies the raw SNMP value by the specified factor.
- Applies to integer and floating-point SNMP values. The result is stored as an integer, truncated toward zero
  (`scale_factor: 0.1` turns `225` into `22`).
- Works for **metric values only** (not for tags or metadata).
- Applies **after all other transformations** on the same metric (such as `extract_value`).

```yaml
metrics:
  - MIB: IP-MIB
    table:
      OID: 1.3.6.1.2.1.4.31.1
      name: ipSystemStatsTable
    symbols:
      - OID: 1.3.6.1.2.1.4.31.1.1.6
        name: ipSystemStatsHCInOctets
        chart_meta:
          description: Octets received in input IP datagrams
          family: 'Network/IP/Traffic/Total/In'
          unit: "bit/s"
        scale_factor: 8   # Octets → bits

  - MIB: IF-MIB
    symbol:
      OID: 1.3.6.1.2.1.31.1.1.1.15
      name: ifHighSpeed
      chart_meta:
        description: Estimate of the interface's current bandwidth
        family: 'Network/Interface/Speed'
        unit: "bit/s"
      scale_factor: 1000000   # Megabits → bits
```

**What this does**:

- Multiplies octet counters by `8`, reporting traffic in **bits per second** instead of bytes.
- Converts `ifHighSpeed` from **megabits** to **bits**.
- Ensures scaling happens **after** other transformations, such as value extraction or regex processing.

## Virtual Metrics

- Virtual metrics are **calculated metrics** built from other metrics in your profile (or inherited ones).
- They don’t query SNMP; they **reuse existing metric values** to create totals, fallbacks, or per-row aggregations.
- Once computed, they behave like normal metrics: charted, tagged, and alertable.
- Virtual metrics are part of the regular metrics view. A virtual metric cannot
  depend on both regular metric rows and topology rows.

Common use cases:

- **Fallbacks**: prefer 64-bit counters, fall back to 32-bit if missing.
- **Sums/Combines**: add related metrics (e.g., in + out traffic).
- **Per-row totals**: aggregate multiple columns into one per-interface metric.

### Structure

```yaml
virtual_metrics:
  - name: <string>

    # Option 1 — Direct sources (no fallback)
    sources:
      - { metric: <metricName>, table: <tableName>, as: <dimensionName> }

    # Option 2 — Alternatives (with fallback sets)
    alternatives:
      - sources: # Try this first (preferred)
          - { metric: <metricNameA>, table: <tableName>, as: <dimensionName> }
          - { metric: <metricNameB>, table: <tableName>, as: <dimensionName> }
      - sources: # Fallback if the first set is missing
          - { metric: <fallbackMetricA>, table: <tableName>, as: <dimensionName> }
          - { metric: <fallbackMetricB>, table: <tableName>, as: <dimensionName> }

    per_row: <true|false>
    group_by: [<labels>]
    emit_tags:
      - { tag: <outputTag>, from: <sourceTag> }
    chart_meta:
      description: ...
      family: ...
      unit: ...
```

**Sources vs. Alternatives**:

- `sources:` defines the **primary or default** input set — used when there is only one way to compute the metric.
- `alternatives:` defines **ordered fallback sets**, each containing its own `sources:` block.

The collector evaluates alternatives **in order** and uses the **first** set that successfully produces data.

### Config reference

| Item               | Field          | Type                 | Required | Default | Applies to               | Description                                                                                                                                                                                                     |
|--------------------|----------------|----------------------|----------|---------|--------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| **Virtual Metric** | `name`         | string               | yes      | —       | all                      | Unique within the profile. Used as metric/chart base name.                                                                                                                                                      |
|                    | `sources`      | array\<Source\>      | no*      | —       | totals, per_row, grouped | Direct source set. Ignored if `alternatives` exist (alternatives take precedence).                                                                                                                              |
|                    | `alternatives` | array\<Alternative\> | no*      | —       | totals, per_row, grouped | Ordered fallback sets. The first alternative whose sources produce data is used.                                                                                                                                |
|                    | `per_row`      | bool                 | no       | false   | per-row/grouped          | When `true`, emits one output per input row; sources become dimensions; row tags attach.                                                                                                                        |
|                    | `group_by`     | array\<string\>      | no       | —       | per-row/grouped          | Label(s) used as row-key hints (in order). With `per_row:true`, missing/empty hints fall back to a stable key built from all non-underscore tags. With `per_row:false`, this acts like PromQL’s `sum by (...)`. |
|                    | `emit_tags`    | array\<EmitTag\>     | no       | —       | per-row/grouped          | Renames or selects which source tags are emitted on the resulting virtual metric. Useful when grouping by private tags such as `_neighbor` but exporting standard tags such as `neighbor`.                      |
|                    | `chart_meta`   | object               | no       | —       | all                      | Presentation metadata (`description`, `family`, `unit`, `type`).                                                                                                                                                |
| **Source**         | `metric`       | string               | yes      | —       | —                        | Name of an existing metric (scalar or table column metric).                                                                                                                                                     |
|                    | `table`        | string               | no*      | —       | —                        | Table name for the originating metric. Required for table-derived grouped/per-row virtual metrics. Scalar sources may omit it.                                                                                  |
|                    | `as`           | string               | no       | —       | —                        | Optional dimension name within a composite (e.g., `in`, `out`). Single-source virtual metrics do not need it.                                                                                                   |
|                    | `dim`          | string               | no       | —       | —                        | Selects one dimension from a MultiValue source metric (for example `start` or `established`) before aggregation. Useful when composing virtual metrics from mapped status charts.                               |
| **EmitTag**        | `tag`          | string               | yes      | —       | —                        | Output tag name to emit on the virtual metric.                                                                                                                                                                  |
|                    | `from`         | string               | yes      | —       | —                        | Existing source-tag name to copy from the grouped source rows.                                                                                                                                                  |
| **Alternative**    | `sources`      | array\<Source\>      | yes      | —       | —                        | All sources in an alternative are evaluated together. If none produce data, the collector tries the next alternative. Per-row/group rules apply within the winning alternative.                                 |

> At least one of `sources` or `alternatives` **must be defined**.

#### Rules & Constraints

| Rule                              | Description                                                                                                                                                                                                      |
|-----------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| **Precedence**                    | If both `sources` and `alternatives` exist, `alternatives` take precedence.                                                                                                                                      |
| **Same-table requirement**        | When `per_row` or `group_by` is used, all sources must originate from the same table. For alternatives, this rule applies within each alternative set.                                                           |
| **per_row: true**                 | One output per input row; multiple sources become chart dimensions (`as`); row tags attach automatically.                                                                                                        |
| **group_by (with per_row:true)**  | Acts as row-key hints (in order). Missing or empty hints fall back to a stable key built from all non-underscore tags.                                                                                           |
| **group_by (with per_row:false)** | Aggregates rows by the listed labels, similar to PromQL’s `sum by (...)`.                                                                                                                                        |
| **emit_tags**                     | If omitted, `per_row:true` emits the winning row tags as-is. Grouped non-`per_row` metrics emit the `group_by` labels by default. When set, only the listed tags are emitted, using the `from` source-tag names. |
| **Alternative evaluation**        | Alternatives are checked in order. The first whose sources produce data becomes the “winner”; others are ignored.                                                                                                |
| **Parent metadata**               | The virtual metric emits charts using its own `name` and `chart_meta`, even when data comes from an alternative.                                                                                                 |
| **Dimensions**                    | Each `as` value defines a dimension in the resulting chart (e.g., `in`, `out`, `total`).                                                                                                                         |
| **Selected source dimension**     | When `dim` is set on a source, the collector reads only that MultiValue dimension from the source metric and ignores the rest.                                                                                   |
| **Totals vs per-row**             | Omitting both `per_row` and `group_by` produces a single total chart across all rows (device-wide view).                                                                                                         |

### Examples

#### Per-row aggregation from one table (in + out traffic)

```yaml
virtual_metrics:
  - name: ifTotalTraffic
    sources:
      - { metric: _ifHCInOctets,  table: ifXTable, as: in }
      - { metric: _ifHCOutOctets, table: ifXTable, as: out }
    per_row: true
    group_by: ["interface"]
    chart_meta:
      description: Traffic per interface
      family: 'Network/Interface/Traffic'
      unit: "bit/s"
```

**What this does**:

- Creates **one output per input row** in `ifXTable`.
- Each chart represents one interface with two dimensions: `in` and `out`.
- `group_by: ["interface"]` provides key hints to keep per-interface charts stable.
- If a hint is missing or empty, a stable key built from all non-underscore tags is used instead.
- **Constraint**: `per_row` or `group_by` requires all sources to come from the same table.

#### Total aggregation (sum across all interfaces)

```yaml
virtual_metrics:
  - name: ifTotalTraffic
    sources:
      - { metric: _ifHCInOctets,  table: ifXTable, as: in }
      - { metric: _ifHCOutOctets, table: ifXTable, as: out }
    chart_meta:
      description: Total traffic across all interfaces
      family: 'Network/Total/Traffic'
      unit: "bit/s"
```

**What this does**:

- Aggregates data from **all rows** in `ifXTable` into a **single chart**.
- Produces two dimensions (`in`, `out`) representing the total interface traffic for the entire device.
- No `per_row` or `group_by` fields → a single total chart (device-wide view).

#### Grouped aggregation (sum by label)

```yaml
virtual_metrics:
  - name: ifTypeTraffic
    sources:
      - { metric: _ifHCInOctets,  table: ifXTable, as: in }
      - { metric: _ifHCOutOctets, table: ifXTable, as: out }
    per_row: false
    group_by: ["ifType"]
    chart_meta:
      description: Traffic aggregated by interface type
      family: 'Network/InterfaceType/Traffic'
      unit: "bit/s"
```

#### Per-row availability from mapped status charts

```yaml
virtual_metrics:
  - name: bgpPeerAvailability
    per_row: true
    sources:
      - { metric: bgpPeerAdminStatus, table: bgpPeerTable, as: admin_enabled, dim: start }
      - { metric: bgpPeerState, table: bgpPeerTable, as: established, dim: established }
    chart_meta:
      description: BGP peer administrative and established availability
      family: 'Network/Routing/BGP/Peer/Availability'
      unit: "{status}"
```

**What this does**:

- Reuses mapped one-hot status charts instead of adding duplicate raw-code metrics.
- Reads only the `start` dimension from `bgpPeerAdminStatus`.
- Reads only the `established` dimension from `bgpPeerState`.
- Emits one per-peer chart row with stable dimensions `admin_enabled` and `established`.

#### Per-row grouping by private tags, but emitting normalized tags

```yaml
virtual_metrics:
  - name: bgpPeerAvailability
    per_row: true
    group_by: ["_neighbor", "_address_family", "_subsequent_address_family"]
    emit_tags:
      - { tag: neighbor, from: _neighbor }
      - { tag: address_family, from: _address_family }
      - { tag: subsequent_address_family, from: _subsequent_address_family }
    sources:
      - { metric: hwBgpPeerAdminStatus, table: hwBgpPeerRouteTable, as: admin_enabled, dim: start }
      - { metric: hwBgpPeerState, table: hwBgpPeerRouteTable, as: established, dim: established }
    chart_meta:
      description: BGP peer availability
      family: 'Network/Routing/BGP/Peer/Availability'
      unit: "{status}"
```

**What this does**:

- Groups rows using private helper tags that are not meant to appear in the final chart labels.
- Emits standard operator-facing tags on the virtual metric (`neighbor`, `address_family`, `subsequent_address_family`).
- Avoids collapsing multiple AFI/SAFI rows for the same peer into one output row.

**What this does**:

- Performs **PromQL-like “sum by (ifType)” aggregation**.
- Combines all rows sharing the same `ifType` label into grouped totals.
- Result: one chart with `in` and `out` dimensions aggregated by interface type.
- **Constraint**: all sources must come from the same table.

#### Alternatives (total; prefer 64-bit, fallback to 32-bit)

```yaml
virtual_metrics:
  - name: ifTotalPacketsUcast
    alternatives:
      - sources:
          - { metric: _ifHCInUcastPkts,  table: ifXTable, as: in }
          - { metric: _ifHCOutUcastPkts, table: ifXTable, as: out }
      - sources:
          - { metric: _ifInUcastPkts,  table: ifTable, as: in }
          - { metric: _ifOutUcastPkts, table: ifTable, as: out }
    chart_meta:
      description: Total unicast packets across all interfaces (in/out)
      family: 'Network/Total/Packet/Unicast'
      unit: "{packet}/s"
```

**What this does**:

- Defines two **alternatives**, each as a list of sources.
- At runtime, the collector **evaluates alternatives in order and uses the first one where all source metrics exist and contain data** (HC first).
- Once a winner is found, **later alternatives are ignored**.
- The parent emits metrics using **its own** `name` and `chart_meta`, sourcing values from the selected child.
- If both `sources` and `alternatives` are present, `alternatives` take precedence.

#### Composite (multi-source total: unicast/multicast/broadcast

```yaml
virtual_metrics:
  - name: ifTotalPacketsByKind
    sources:
      - { metric: _ifHCInUcastPkts,      table: ifXTable, as: in_ucast }
      - { metric: _ifHCOutUcastPkts,     table: ifXTable, as: out_ucast }
      - { metric: _ifHCInMulticastPkts,  table: ifXTable, as: in_mcast }
      - { metric: _ifHCOutMulticastPkts, table: ifXTable, as: out_mcast }
      - { metric: _ifHCInBroadcastPkts,  table: ifXTable, as: in_bcast }
      - { metric: _ifHCOutBroadcastPkts, table: ifXTable, as: out_bcast }
    chart_meta:
      description: Total packets across all interfaces by kind (in/out)
      family: 'Network/Total/Packet/ByKind'
      unit: "{packet}/s"
```

What this does

- Builds a **single total chart** combining multiple related packet counters.
- Each `as` becomes a **dimension** (`in_ucast`, `out_ucast`, `in_mcast`, …).
- No `per_row`/`group_by` → totals aggregated across all interfaces.

## BGP rows

The SNMP collector ships a shared BGP pipeline that turns vendor-specific BGP
MIB rows into typed device, peer, and peer-family rows. Profiles describe this
telemetry in a top-level `bgp:` section. The collector emits typed BGP rows from
that section; underscore-prefixed helper tags and `virtual_metrics:` aliases
are legacy migration mechanisms, not the preferred BGP transport.

### Authoring contract

BGP row `kind` values are closed:

- `device` — device-level BGP summaries with no peer identity.
- `peer` — peer-level rows identified by `neighbor` and `remote_as`, or by
  `process_id`, `routing_instance`, and `neighbor` when the source has no provable AS.
- `peer_family` — address-family rows identified by `neighbor`, `remote_as`,
  `address_family`, and `subsequent_address_family`. The same explicit process
  and routing-instance identity may replace an unavailable `remote_as`.

Peer-state mappings must use the six RFC 4271 state names: `idle`, `connect`,
`active`, `opensent`, `openconfirm`, and `established`. A complete source must
map all six states. If a source MIB is intentionally partial, set
`partial: true` and use `partial_states: [...]` to record which canonical
states the source can represent.

When a peer or peer-family row does not provide a routing instance, the public
chart/function label defaults to `default`. Profiles may still set
`identity.routing_instance` explicitly when a vendor MIB exposes VRF or routing
instance identity.

`identity.process_id` preserves a BGP process independently of the routing instance.
It uses the ordinary BGP value selectors. Its chart label is omitted and its
Functions column is blank when unspecified. Explicit process `0` is retained. A configured process identity
must resolve successfully; it must never fall back to an identity that merges processes.
Without `remote_as`, both process and routing instance must be explicitly present.
Do not join a process-scoped row to process-less metadata unless the MIB specifies
that association. An equal numeric index or address alone does not prove ownership.

Device rows support `device_counts.peers`, `device_counts.ibgp_peers`,
`device_counts.ebgp_peers`, and per-state counters under
`device_counts.states`. Peer and peer-family rows support typed groups such as
`admin`, `state`, `connection`, `traffic`, `transitions`, `timers`,
`last_error`, `last_notifications`, `reasons`, `graceful_restart`, `routes`,
and `route_limits`.

For table-backed BGP value fields, readable columns use `symbol:`. `not-accessible` index
objects must be derived from the row index with `index`, `index_from_end`, or
`index_transform`. Values from related tables use the first-class `table:`
field on the BGP value, optionally with `lookup_symbol:` when the current row
must join to another table by value. BGP row `metric_tags` use the ordinary tag
selectors `index`, `index_transform`, or `index_decode` for row-index identity.

Example device-level counts:

```yaml
bgp:
  - id: vendor-bgp-device-counts
    MIB: VENDOR-BGP-MIB
    kind: device
    device_counts:
      peers:
        symbol: { OID: 1.3.6.1.4.1.99999.1, name: vendor.bgpPeerSessionNum }
      ibgp_peers:
        symbol: { OID: 1.3.6.1.4.1.99999.2, name: vendor.iBgpPeerSessionNum }
      ebgp_peers:
        symbol: { OID: 1.3.6.1.4.1.99999.3, name: vendor.eBgpPeerSessionNum }
```

Example peer-family row:

```yaml
bgp:
  - id: vendor-bgp-peer-family
    MIB: VENDOR-BGP-MIB
    kind: peer_family
    table:
      OID: 1.3.6.1.4.1.99999.10
      name: vendorBgpPeerTable
    identity:
      routing_instance: { value: default }
      neighbor:
        symbol: { OID: 1.3.6.1.4.1.99999.10.1.4, name: vendorBgpPeerRemoteAddr, format: ip_address }
      remote_as:
        symbol: { OID: 1.3.6.1.4.1.99999.10.1.5, name: vendorBgpPeerRemoteAs, format: uint32 }
      address_family:
        index: 1
        mapping: { 1: ipv4, 2: ipv6, 25: l2vpn }
      subsequent_address_family:
        index: 2
        mapping: { 1: unicast, 128: vpn }
    state:
      symbol:
        OID: 1.3.6.1.4.1.99999.10.1.6
        name: vendorBgpPeerState
        mapping:
          1: idle
          2: connect
          3: active
          4: opensent
          5: openconfirm
          6: established
    traffic:
      updates:
        received:
          symbol: { OID: 1.3.6.1.4.1.99999.10.1.7, name: vendorBgpPeerInUpdates }
        sent:
          symbol: { OID: 1.3.6.1.4.1.99999.10.1.8, name: vendorBgpPeerOutUpdates }
```

BGP descriptor values are optional: a missing row or empty/noSuch result omits
that descriptor. A failed dependency-table WALK remains a collection failure,
including when the table supplies only descriptors.

Huawei statistics preserve the MIB's process/VPN/address tuple. AS, BGP version
and description remain absent because the other tables do not identify the process.
Family rows retain AS/version from their shared INDEX tables, but omit the
session-extension description: equality between its VPN ID and the family table's
peer-instance ID is not specified. Notification-only `hwBgpPeerDescription` and
`hwBgpPeerGRStatus` are not polling substitutes. Local-router GR role is not peer GR state.

## Licensing rows

The SNMP collector ships a **shared device-level licensing pipeline** that
turns vendor-specific licensing telemetry into six common contexts
(`snmp.license.remaining_time`, `snmp.license.authorization_remaining_time`,
`snmp.license.certificate_remaining_time`, `snmp.license.grace_remaining_time`,
`snmp.license.usage_percent`, `snmp.license.state`) plus an interactive
`snmp:licenses` drill-down function. Profiles describe licensing telemetry in
a top-level `licensing:` section. The collector emits typed license rows from
that section; regular `metrics:` rows are not used as a licensing transport.

### Authoring contract

For table licensing rows, every effective OID source must be inside `table.OID`,
whether it is written as `symbol.OID`, `from`, or legacy `OID`.

A licensing row describes one vendor license, entitlement, contract, or
license pool. A row may be table-backed or scalar-backed:

- A table-backed row declares `table:` and produces one typed license row per
  SNMP table row.
- A scalar-backed row omits `table:` and produces one typed license row for the
  scalar values named in the row.
- Scalar-backed rows that use only literal `value:` fields must declare an
  explicit stable `id:` because there is no signal OID to use as structural
  identity.

Each row has:

- `identity:` fields used by the drill-down: `id`, `name`, `feature`,
  `component`.
- `descriptors:` fields: `type`, `impact`, `perpetual`, `unlimited`.
- `state:` for a normalized state severity (`0` healthy, `1` degraded, `2`
  broken) plus the raw vendor value.
- `signals:` for timers and usage:
  - `expiry.timestamp` / `expiry.remaining`
  - `authorization.timestamp` / `authorization.remaining`
  - `certificate.timestamp` / `certificate.remaining`
  - `grace.timestamp` / `grace.remaining`
  - `usage.used`, `usage.capacity`, `usage.available`, `usage.percent`

Example table-backed row:

```yaml
licensing:
  - id: licensing_blades
    MIB: CHECKPOINT-MIB
    table:
      OID: 1.3.6.1.4.1.2620.1.6.18.1
      name: licensingTable
    identity:
      id: { symbol: { OID: 1.3.6.1.4.1.2620.1.6.18.1.1.2, name: licensingID } }
      name: { symbol: { OID: 1.3.6.1.4.1.2620.1.6.18.1.1.4, name: licensingBladeName } }
      component: { value: blade }
    descriptors:
      type: { value: subscription }
    state:
      symbol:
        OID: 1.3.6.1.4.1.2620.1.6.18.1.1.5
        name: licensingState
      mapping:
        valid: "0"
        "about-to-expire": "1"
        expired: "2"
    signals:
      expiry:
        timestamp:
          symbol:
            OID: 1.3.6.1.4.1.2620.1.6.18.1.1.6
            name: licensingExpirationDate
          sentinel: [timer_u32_max]
      usage:
        used: { symbol: { OID: 1.3.6.1.4.1.2620.1.6.18.1.1.10, name: licensingUsedQuota } }
        capacity: { symbol: { OID: 1.3.6.1.4.1.2620.1.6.18.1.1.9, name: licensingTotalQuota } }
```

Example scalar-backed row:

```yaml
licensing:
  - id: routeros_upgrade
    MIB: MIKROTIK-MIB
    identity:
      id: { value: routeros_upgrade }
      name: { value: RouterOS upgrade entitlement }
      component: { value: routeros }
    descriptors:
      type: { value: upgrade_entitlement }
    signals:
      expiry:
        timestamp:
          symbol:
            OID: 1.3.6.1.4.1.14988.1.1.4.2.0
            name: mtxrLicUpgrUntil
            format: snmp_dateandtime
          sentinel: [timer_pre_1971]
```

### Parsing vendor expiry dates

The value-processor format mechanism handles licensing expiry dates directly.
On each poll, the table collector re-fetches value columns even on table-cache
hits, so expiry values are decoded from the current poll's PDU instead of from
cached row metadata.

This does **not** disable the generic SNMP table cache for the surrounding
table. Same-table `metric_tags` can still come from cached row metadata on
cache hits. For live licensing state, prefer symbol-based severity and
timestamp values over same-table text tags whenever the device exposes both.
Three options are available:

- **No format** — for vendors that publish expiry as a plain integer unix
  epoch in `Gauge32` / `Counter32` / `Unsigned32`. The numeric value
  processor reads it directly. Check Point's `licensingExpirationDate` is one
  example.
- `format: snmp_dateandtime` — for SNMPv2-TC `DateAndTime` octet strings (8
  or 11 byte fixed binary). Used by vendors like Blue Coat ProxySG and Cisco
  `CISCO-LICENSE-MGMT-MIB`.
- `format: text_date` — for textual date strings (e.g., `2026-12-31`,
  `Mon Jan 2 2030`, epoch seconds/milliseconds embedded as text). Accepts
  the same layouts as the licensing pipeline's internal date parser. Used
  by Fortinet's `DisplayString` expiry columns.

The decoded unix timestamp is stored in the typed timer. The licensing
projection can drop known "no expiry" sentinels before the consumer sees them.
Supported sentinel policies are:

- `timer_zero_or_negative`
- `timer_u32_max`
- `timer_pre_1971`

### Identity and indexes

For table rows, the collector keeps structural identity from the profile,
table OID, and SNMP row index. Human-readable identity fields are for display
and grouping in the drill-down. For `not-accessible` index objects, derive the
identity from the row index:

```yaml
identity:
  id:
    index: 1
```
