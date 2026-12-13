# Configured virtual nodes

This document is the maintainer contract for configured vnode acquisition and attachment.
Operator configuration is documented in [node identities](../../../../../docs/learn/node-identities.md).

Place in the documentation set: the collectors-go-design skill cites Ownership and Collector attachment as the
existing framework boundary for vnode design work. This maintainer document is not a Learn page.

## Ownership

- `Config` is authored configuration, including acquisition credentials. `VirtualNode` is public host metadata.
  Credentials MUST NOT enter public snapshots, host definitions, acquisition diagnostics or whole-record logs.
- `VNodeConfiguration` owns authored records, raw acquired metadata, resolved snapshots and GUID/hostname indexes.
  Configured overrides are applied to raw metadata on every update, so removing an override needs no acquisition.
  Each record has an incarnation that survives config, credential and metadata edits but changes after removal and
  re-creation. Snapshot copies preserve it separately from configuration and metadata revisions.
- DynCfg ADD, TEST and USERCONFIG validate the name received by the vnode handler without rewriting it. Names MUST pass
  `JobNameRuleAllowDots`: whitespace, ASCII control characters, colons, equals signs, quotes and backslashes are rejected.
  Other protocol-safe characters, including dots and non-space Unicode, remain allowed. USERCONFIG keeps its `test`
  fallback when no name is supplied and formats configuration without adopting it. Shared Function ingress decoding
  is a separate boundary.
  A rejected mutation MUST preserve the authored record, acquisition worker and dependent jobs.
- Each run owns independent acquisition workers. The go.d entrypoint injects the concrete SNMP adapter; generic
  composition MUST NOT import collectors. Plugins without the adapter omit the mode from their form and filter
  unsupported file definitions before set-wide uniqueness checks.
- Acquisition does not register a connection in SNMP's `DeviceStore`. Only a metrics job owns that connection.
  A named SNMP job combines its own connection, profiles and system observations with the configured vnode identity.

## Acquisition and publication

- The one-shot adapter returns raw metadata plus an optional enrichment error. Nil metadata means no usable identity.
  System identity requires a nonempty usable sysObjectID, sysName or sysDescr. Profile enrichment uses automatic
  matching and scalar metadata reads only; metric profile coverage is not a readiness condition.
- First usable metadata makes attachment possible, including partial system identity with failed enrichment.
  A failed refresh retains the entire last usable snapshot. Complete success replaces acquired metadata.
  Rejected metadata, including hostname collisions, produces a safe diagnostic after the fallback state commits.
- Workers perform network I/O outside graph, configuration and output locks. Results commit through existing vnode
  transaction lanes. A record-pointer comparison fences prepared mutations; an acquisition token fences old requests
  after credential changes or remove/re-add. Label/hostname overrides preserve the acquisition token.
- Retry and refresh intervals are internal fixed values (10 seconds and one hour). Each attempt has fresh transport
  and metadata-reader state. There is no persistent acquired cache; a new run must acquire identity again.
- Credential changes mark status accepted while pending, even when last-good metadata remains available. Completion
  reports running or failed. DynCfg test validates authored configuration without network access; get returns authored
  configuration. The result path never substitutes acquired metadata into authored credentials/configuration.
- File and DynCfg input discard inactive authentication fields before validation and storage in Go. The selected version
  and security level determine active credentials; those remain strictly validated. Acquisition comparison uses the
  same normalization, so changes to inactive fields cannot restart acquisition. Source files and the C DynCfg layer's
  saved original request are unchanged; replay is normalized again at the Go boundary.
- Removal cancels the vnode's worker; run shutdown cancels and joins all workers. Late results cannot publish into a
  retired run or incarnation.
- Acquisition updates the configured host authority but MUST NOT announce a host by itself. Ordinary job output
  publishes it under the existing [host ownership contract](../hostoutput/README.md#metadata-ownership).

## Collector attachment

V1 and V2 runtimes supply `collectorapi.ConfiguredVnodeConsumer` with an owned public snapshot before Init/Check and
synchronously before the next Collect when its revision changes. The callback MUST be cheap and MUST NOT perform
network I/O. It is separate from the collector's `VirtualNode()` generated-identity capability.

Candidates use a private snapshot during Init/Check. Before adoption, the candidate MUST still reference the same
committed vnode incarnation. Removal or re-creation invalidates the candidate, even if the replacement has identical
metadata and revisions. An interactive preflight rejects without replacing its incumbent; discovery retains enabled
intent and rebuilds through accepted activation. Ordinary edits remain valid: the installed runtime catches up through
the live lookup without restarting the job.

Missing or pending named vnodes leave enabled jobs Accepted. Successful vnode commits notify those jobs through the
existing dependency subscriptions, independently of `autodetection_retry`. Passive and disabled jobs stay inactive.
Removal is blocked by any graph config referencing the vnode, including waiting and disabled jobs, and is available
only for DynCfg-sourced records.

SNMP uses `vnode` for a string reference and `local_vnode` for job-owned generation settings. Legacy inline `vnode`
objects decode to `local_vnode`; configuration output uses this canonical shape for stable form editing. Supplying
both local object spellings is rejected as ambiguous. A string suppresses collector-generated vnodes even
when `create_vnode` is true. The collector publishes canonical identity into its job-owned DeviceStore registration;
the provider's credentials are never substituted. The configured vnode owns host labels; job labels remain chart labels.

## High availability

- A vnode definition MAY carry the `ha` option (grammar and resolution:
  [ownership units](../ownershipunit/README.md#the-ha-option)). It is authored configuration, not host metadata: it
  reaches `jobruntime.VnodeSnapshot.HA`, advances the record revision and leaves `MetadataRevision` unchanged.
- Every job that reports into a shared vnode is one unit, `node:<vnode GUID>` unless the option names it. A job that
  references a vnode MUST NOT set `ha` itself; the job is rejected as invalid configuration.
- A vnode whose `ha` is enabled (`enabled: yes`, or a `name` without `enabled: no`) MUST set a non-zero
  `stale_after`; `Config.Validate` rejects a missing or zero value (file load skips the vnode, DynCfg answers 400). It
  SHOULD be longer than the slowest `update_every` of its jobs, which the validation cannot check.
  - Reason: when ownership moves, the stale setting takes the node offline on the member that stopped collecting it.
    Without it that member keeps the node online with no data, and its sender can take the node back on the Parent
    whenever the collecting member is quiet for 30 seconds.
  - The SNMP collector always gives the device vnode it creates a stale period: a `vnode_device_down_threshold` below
    1 counts as its default.
- The DynCfg form (`config_schema.json`, both the SNMP and the static variant) offers the `ha` section and refuses
  `enabled` without a non-zero `stale_after`. It is stricter than the plugin in one case: a used section needs an
  explicit `enabled` (true or false), so the form refuses a `name` without `enabled` until one is set.
- A job's unit is fixed when the job is constructed. An edit that changes the vnode's sharing, unit or GUID while the
  vnode is shared before or after it rebuilds the jobs that use it, in every state: an installed job stops and
  activates again, a waiting job registers the new unit, a job in automatic retry is re-armed at once and still
  follows its retry rules (a job whose failed build never constructed it reads the edit at its next retry), and a
  job being built is neither installed nor kept waiting with the old one. Until its rebuild, an installed job keeps
  writing the vnode snapshot it last applied. Edits of a vnode that is shared on neither side keep the live path
  above: its jobs catch up without a restart.
- A standby member still acquires the identity of a shared SNMP-mode vnode: acquisition does not follow ownership.
  Each attempt reads the system group and the scalar metadata of the matched profiles, at run start, every hour,
  every 10 seconds while attempts fail, and when a vnode add or edit changes its mode or its `mode_snmp` settings.
  Nothing comes from its jobs: they wait in `standby` and send nothing to the device.
- Jobs of one node follow the job manager's
  [node rule](../../agent/jobmgr/ARCHITECTURE.md#the-node-rule). A vnode `update` or `add` that would make its jobs
  write the node of another job shared differently is rejected with `400` naming that job.

## Validation

- `config_test.go`, discovery vnode tests and composition acquisition tests cover authored/resolved separation,
  current override precedence, partial readiness, retention, mode-aware edits, uniqueness and generation fencing.
- `plugin/go.d/vnode/snmp_test.go` covers real UDP, missing v1 OIDs, enrichment failure and blocked-read cancellation.
- Composition's `snmp_vnode_integration_test.go` loads vnode YAML, constructs actual Apache and SNMP jobs, and checks
  shared identity, independent credentials, acquisition without metrics jobs and cold restarts with unavailable SNMP.
- V1 configured-consumer tests cover owned snapshots and revision updates; existing V1/V2 host publication suites
  remain the authority for output ordering, scope routing and configured-host precedence.
- Composition's `vnode_contract_test.go` covers exact handler names, process-wire round trips, preflight lifetime
  invalidation, discovery recovery, and static/SNMP dependency wakeups with retries disabled.
