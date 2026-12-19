# Ownership units

This document is the maintainer contract for the ownership unit of a job that several Agents share for high
availability. The collection ownership protocol and the provider that grants ownership are described in
[`pkg/ownership/ARCHITECTURE.md`](../../../pkg/ownership/ARCHITECTURE.md).

An ownership unit is the thing one Agent of a group collects at a time. Its identifier MUST be equal on every Agent
that has the same configuration, and MUST be known from configuration alone, before the job starts.

## The `ha` option

The option is a mapping. It is accepted on a job, as a module default in a job configuration file, and on a configured
vnode definition, with one grammar everywhere (`Option`, `ParseOption`).

| Key | Value | Meaning |
|---|---|---|
| `enabled` | `yes` or `no` | Share the job. An explicit `no` wins over `name`. |
| `name` | 1 to 128 bytes of `a-z`, `0-9`, `.`, `_`, `-` | Name the unit manually. Implies `enabled: yes`. |
| `group` | a group name (`ownership.ValidateGroupName`) | The group the unit belongs to; empty means the provider's only group. |

- A mapping MUST set `enabled` or `name`. An empty mapping, `group` alone, unknown keys and a scalar such as `ha: yes`
  are errors; the scalar error shows the mapping form.
- A job that reports into a configured vnode (`vnode: <name>`) MUST NOT set `ha`: the vnode definition decides for all
  of its jobs, so jobs that write one node are one unit however they are marked.
- A module default reaches the jobs of its own file that set no `ha` and reference no vnode. Jobs created through
  DynCfg and jobs from service discovery do not inherit it (`confgroup.Default.HA`).
- DynCfg `get` returns the job's effective `ha` (its own, or the module default it inherited) with the collector's own
  fields: no collector configuration carries it, and a form that saves what `get` returned keeps sharing the job. A
  collector configuration that has an `ha` key of its own is returned unchanged. `joboutput.CarriedKeys` lists the
  keys `get` carries this way, so a rule test of configuration forms can tell which form properties need no collector
  field.
- Jobs from service discovery are shared by an `ha` that the pipeline's configuration template renders into each job.
  A pipeline has no `ha` of its own and runs on every member, so every member that discovers a target has its job:
  the job collects on the member that collects its unit and waits in `standby` on the others. A takeover starts the
  job that already exists and does not wait for a scan. The unit resolves from each member's rendered configuration,
  so the template MUST render the same identifying values on every member, such as the job name for a job that
  falls back to rule 4.

A job with a unit collects only while this Agent's member of the group collects the unit; otherwise it waits in
`standby`. The job manager's [ownership gate](../../agent/jobmgr/ARCHITECTURE.md#the-ownership-gate) owns that
behavior: collectors do nothing for it.

## Resolution

`Resolve` returns the unit of a shared job; the first rule that applies wins:

1. `manual:<name>`: the option sets `name`.
2. `node:<guid>`: the job reports into a configured vnode (its GUID), or the collector declares the node it creates.
3. `target:<plugin>:<module>:<hash>`: the collector declares a target input.
4. `job:<plugin>:<module>:<job>`: otherwise. A job name too long for the identifier limit is an error asking for
   `ha.name`.

- The plugin name comes from the executable name with `.exe` and `.plugin` trimmed (`pkg/executable`), so Linux and
  Windows Agents produce the same identifier.
- Every identifier MUST pass `ownership.ValidUnitID`. The unit also carries a label (plugin, module, job) for
  operators. Neither is confidential ([`pkg/ownership`](../../../pkg/ownership/ARCHITECTURE.md)). Resolution copies
  no address, endpoint, credential or secret reference into either in clear: they hold names as written (plugin,
  module, job, a manual unit name), a node GUID (a configured vnode's, or the one a collector declares) or a target
  hash. A name is the operator's choice, so a job or unit named after a host shows that host.
- The unit carries `Node`, the canonical GUID of the node the job writes when configuration names it: its configured
  vnode's GUID, or the node its collector declares. A job without a vnode whose own `ha` sets a `name` still asks the
  collector, only to name the node: a declaration error then leaves the node unknown and does not fail the job. The
  job manager's
  [node rule](../../agent/jobmgr/ARCHITECTURE.md#the-node-rule) checks it, and the gate reports it to the provider as
  the unit's `NodeID`.
- A node a job learns only when it collects (a node its collector creates without declaring it, or a host scope) is
  not on the unit: the node rule does not check it and the provider is not told it.
- The unit is fixed when the job is constructed (`joboutput.ConstructedJob.OwnershipUnit`). Resolution errors fail
  construction as invalid configuration with a public message.

## Target identity

Collectors opt in with `collectorapi.TargetIdentifier`. The job manager calls it on a fresh instance from the module's
creator, which holds only the collector's defaults, and passes a decoder (`ConfigDecoder`):

- The collector decodes into a struct that names only its identifying fields, pre-filled from its defaults. Keys the
  struct does not name are never decoded, so no other field, typed or holding a reference, can fail a shared job. An
  omitted key keeps its default, so an omitted default and the same value written out are one identity.
- Secret references are not resolved: a reference is hashed as written. Agents that share a job MUST share its
  configuration text, not only what it resolves to. A typed identifying value, such as a port, SHOULD decode into a
  string so that a reference decodes too.
- A reference stands for one value. It runs from `${` to the next `}` and holds a `:`, as the secret resolver reads
  it; the resolver leaves a span without `:`, such as `${a}`, as text, and so do the helpers. A collector that reads a
  URL or DSN itself MUST find every delimiter outside references, and MUST keep each reference as written, neither
  unescaping it nor validating or normalizing a value that holds one. Otherwise a password written as a file, store or
  command reference, whose text holds `/`, `#`, `&`, `;`, `=`, a quote or a space, moves where a part ends or fails
  the parse. The helpers: `ParseURL` (user information, path, query and fragment), `ParseQuery` (a query, instead of
  `URL.Query`), `IndexAnyOutsideReferences`, `SplitOutsideReferences` and `HasReference`.
- Where a key can name the server, a key that holds a reference may resolve to it, so the DSN declares nothing: the
  keyword and query settings of `pgdsn`, `mssql` and `oracledb`, and the options of a `mongodb+srv` URI
  (`srvServiceName`). Where no key can, such as an HTTP query or MySQL parameters, such a key is ignored.
- Nothing is derived from a value that is not literal: a collector that normalizes a host, or derives a node GUID from
  it, does so only when `LiteralHost` says the host is an IP address or a host name as written; anything else, such as
  a secret reference, is kept as written. A name it lowercases, such as a database service or instance name, is kept
  as written when it holds a reference (`HasReference`). A reference does not fail the job, so the shape check is not
  a validation.
- The configuration goes through YAML text once. A job file and the same job submitted as JSON through DynCfg decode
  alike, and a number is compared by value: a port written `161`, `0xA1`, `161.0` or JSON `161` is `161`. A quoted
  `'161'` is `161` too, although the collector itself rejects a quoted port.
- A decoder error, or a collector error without a public message, fails construction with a value-free message,
  except for a job with a manual name, whose declaration only names the node (see [Resolution](#resolution)).
- The method MUST NOT do I/O, read files or use credentials. Its result MUST depend only on configuration.
- The input identifies the monitored target only: an address, a port, an endpoint. Credentials, protocol options,
  timing and display settings MUST NOT be part of it, so changing them keeps the unit.
- The zero value declares nothing and the job falls back to its name.
- The input is a compatibility contract between Agent versions. Changing a collector's keys or canonical spelling
  moves its units; golden tests pin each implementer.
- A target that is local to each Agent (localhost, a loopback or unspecified address, a Unix socket, a file) is a
  different service on every member while its identity is equal everywhere, so one member would collect it and the
  others would silently not. The declaration returns `ErrLocalTarget`, whose message asks for `ha.name`, and the
  shared job fails. With `ha.name` set the error is ignored, so a user who reaches one service through a local
  address on every member names the unit.

### Endpoint helpers

Most collectors name one endpoint, as a URL or a `host:port` address. `URLTarget` and `AddressTarget` declare it as
the input `host` and `port`:

- The host is canonical: an unmapped IP address, or a lowercase host name without the trailing dot.
- The port is the explicit one, else the default: for a URL, http 80, https 443 and the schemes the collector adds or
  replaces; for an address, the collector's default port. No default leaves the port empty.
- An address may carry the `tcp://` or `udp://` prefix the go.d socket helper accepts.
- A URL's scheme, user information, path, query and fragment are left out: they do not name another server, and user
  information and queries can hold credentials. Jobs that reach different targets through one endpoint, such as
  exporter probes selected by a query, share a unit and so move together.
- User information never fails a URL with a scheme (`ParseURL`), so a password written as a secret reference, such as
  `http://netdata:${env+urienc:PASSWORD}@host:9001/`, keeps the host and port as the target. Nor does a `%`, `?` or
  `#` inside a reference in the path, query or fragment.
- A value that does not parse, or whose host is not literal (`LiteralHost`) or whose port is not a number, such as a
  secret reference, declares nothing: the job falls back to its name.
- A local host, an empty host with a port (`http://:8080`, `:8080`), a `unix` or `file` URL, or a socket path address
  (`/path`, `unix:...`) returns `ErrLocalTarget`, also when its port is a secret reference. Local hosts are
  `localhost` and `*.localhost`, the loopback names common distributions put in `/etc/hosts` (such as
  `localhost.localdomain` and `ip6-localhost`), and loopback and unspecified addresses. A per-host private address,
  such as a container bridge address, looks equal on every member but is not detected: such a job needs `ha.name`.

A URL and an address that name one endpoint declare one target, so a collector that accepts both keeps its unit when
the user switches.

A collector whose endpoint is the top-level `url` key declares with `TargetFromURLKey`, passing its default URL, and
one whose endpoint is the top-level `address` key with `TargetFromAddressKey`, passing its default address. Each
decodes only that key.

The target hash is SHA-256 over `netdata-ownership-target-v1`, a NUL byte, then each input key in byte order followed
by its value, each preceded by its length as an unsigned varint. The first 16 bytes are kept as lowercase hex.
The hash is unkeyed so that every Agent computes it alone. It keeps the input out of view, not secret: a guess of the
input, such as an IPv4 address and port, can be confirmed against it. The same holds for an SNMP node GUID derived
from the hostname.

- Tests use `ownershipunittest`: `FromYAML` and `FromJSON` run the declaration with the job manager's decoder, and
  `AssertDecodedKeys` checks that every decoded key is a key of the collector's configuration, so a renamed option
  cannot leave the identity on its default.
- A collector built on an endpoint helper calls `AssertURLTarget` or `AssertAddressTarget` with its key, default port,
  default endpoint and credential keys. The suite checks job file and DynCfg sources, credentials, user information,
  path and query not changing the target, host and port changing it, the default port, an omitted key declaring the
  default endpoint, host spellings, local targets, a secret reference, the decoded and credential keys, and pins the
  unit identifier the base endpoint resolves to (`Endpoint.Unit`). The plugin and module in that identifier are taken
  as written: the suite does not check them against the registered module name.

| Collector | Declares |
|---|---|
| go.d `snmp` | the node it creates (`create_vnode` without a `vnode` name; a legacy inline `vnode` object counts as `local_vnode`): `local_vnode.guid`, else the hostname-derived GUID when the hostname is literal (`LiteralHost`); otherwise, or when that GUID is not a UUID as written (a reference), `address` (hostname, trimmed) and `port` as written. A job with a referenced GUID or hostname names its node only once it starts. |
| wmi `windows` | `endpoint`: an IP address or host name (`LiteralHost`), normalized like the generated node's fallback identity; anything else, such as a secret reference, as written |
| go.d collectors with a `url` endpoint (each `target_identity.go` calls `TargetFromURLKey`) | `host` and `port` of the URL; `openldap` adds the `ldap` and `ldaps` default ports and refuses `ldapi` (a Unix socket) as local |
| go.d collectors with an `address` endpoint (each `target_identity.go` calls `TargetFromAddressKey`) | `host` and `port` of the address |
| go.d `redis`, `pika` | `host` and `port` of the redis URL in `address` (default port 6379, as `redis.ParseURL`); `unix` and a URL without a host are local |
| go.d `docker` | `host` and `port` of the Docker host URL in `address` (`tcp`, `http` or `https`, default port 80: the client sends plain HTTP); `unix` and `npipe` are local; other schemes declare nothing |
| go.d `freeradius` | `host` from `address` and `port` from `port` |
| go.d `portcheck` | `host` alone (empty `port`): the checked ports are what a job collects |
| go.d `mysql`, `proxysql` | `network` and `address` of the DSN without its parameters (`mysqldsn.Target`); nothing for `my.cnf`, an empty DSN or a DSN that does not parse; a Unix socket or a local host is local |
| go.d `postgres`, `pgbouncer` | `host` and `port` of a URL or keyword DSN (`pgdsn.Target`, default port 5432); no host or a socket directory is local; nothing for several hosts, `hostaddr` or `service`, nor when the DSN leaves the host or port to a set `PGHOST`, `PGPORT` or `PGSERVICE` |
| go.d `mssql` | `host`, `port` (1433 without an instance) and, without a port (a port of 0 counts as none), `instance` (lowercased) of a `sqlserver://` URL or ADO DSN; `.`, `(local)` and `lpc` are local, and so is a local host in a `sqlserver://` URL whatever its port, such as a secret reference; nothing for ODBC, named pipes or quoted values outside references |
| go.d `oracledb` | `host`, `port` (default 1521) and `sid` (as written) or, without a SID, `service` (lowercased) of the `oracle://` DSN; a `UNIX SOCKET` is local, even with `connStr`; nothing for `connStr` or a server list; a DSN that does not parse, such as one whose port is a secret reference, is local for a local host and otherwise declares nothing |
| go.d `mongodb` | `host` and `port` of one host (default 27017), `hosts` (the sorted seed list) or `srv` (the `mongodb+srv` name, with `srv_service` for an `srvServiceName` other than `mongodb`) |
| go.d `cato_networks`, `meraki` | `host` and `port` of the API URL and `account_id` or `organization_id` |
| go.d `whoisquery` | `domain`: the source, lowercased without a trailing dot |
| go.d `x509check` | `host` and `port` of the source URL; `file` is local |
| go.d `phpfpm` | `socket` (local), else the `address`, else the `url` |
| ibm.d `websphere_pmi`, `websphere_mp` | `host` and `port` of the URL the collector scrapes (`websphere_mp`: an absolute `metrics_endpoint` replaces `url`) |
| ibm.d `websphere_jmx` | `host` and `port` of the naming service in `jmx_url`'s `/jndi/` part (rmi default 1099), else of the service URL |
| ibm.d `mq` | `host` and `port` of the listener |
| ibm.d `db2` | `host`, `port` and `database` from the DSN keywords; nothing without `HOSTNAME` (a catalogued alias) or without `PORT` (the client's configuration supplies it) |
| ibm.d `as400` | `host` and `port` (default 8471) from the DSN's `SYSTEM` and `PORT`, else `hostname` and `port` |
| ipmi | `host` and `port` (default 623) for the `lan` and `lanplus` drivers; `open` is local |
| dem `lighthouse` | `host` and `port` of the audited URL |

## Forms and integration pages

A collector offers the option to operators only when it can collect from a target on another host. A collector that
only watches the Agent's own host does not offer it, although the job manager accepts `ha` on every job.

- Job form: `form_job.json` is the one source of the section (`JobForm`). Every offering collector's
  `config_schema.json` carries an exact copy: the `ha` property right after `vnode` on its tab (last on the first tab
  without `vnode`), its `uiSchema` entry, and, when the form has `vnode`, the root `allOf` rule that refuses `ha` next
  to a set `vnode`. ibm.d's `docgen` copies it into the generated forms. A wording change is made in `form_job.json`
  and copied to every form; `TestConfigSchemasOfferHAAlike` in the go.d collector package fails on a copy that
  differs or sits elsewhere.
- A collector that declares a target identity MUST offer the section: each plugin's `TestTargetIdentifiersOfferHA`
  calls `ownershipunittest.AssertTargetIdentifiersOfferHA` with the registry the plugin runs.
- Integration page: each offering collector's `metadata.yaml` has an `ha` option row with the form's description and
  a one-sentence `detailed_description` saying how a job is identified (ibm.d: `ha_identity` in `module.yaml`). The
  setup template renders the shared explanation of the option above that sentence. `TestConfigSchemasDocumentHA`
  keeps the rows and the forms in step.

Offering collectors that declare no target identity, so a job is identified by its name:

| Collector | Why |
|---|---|
| go.d `azure_monitor`, `cloudwatch`, `dns_query`, `dockerhub`, `ping`, `s3check` | A job holds a list of targets. An input built from the list would split the unit whenever one member's list differs, and the job is what the user copies between members. |
| go.d `sql` | The DSN grammar depends on `driver`; there is no parser without loading driver code. |
| scripts.d `nagios`, dem `journey` | The target is inside free-form arguments or a browser script. |
