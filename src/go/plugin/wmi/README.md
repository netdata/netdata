# Remote Windows WMI plugin

`wmi.plugin` monitors Windows hosts without installing anything on them. It runs on a Netdata Agent (the poller) and
reads CPU, memory, process, uptime, Remote Desktop session, clock offset, time synchronization, network, TCP, UDP, disk
and SMB file server metrics from each configured host over WMI, using DCOM or WinRM HTTPS. Each host appears in Netdata
as its own virtual node. Authentication defaults to NTLMv2. DCOM jobs can use Kerberos. Set `ping: true` on a job to
collect ICMP round-trip time and packet loss.

What it collects, how to prepare the Windows hosts, every option and the known errors are on the Windows (WMI)
integration page, generated from [`collector/windows/metadata.yaml`](collector/windows/metadata.yaml).

## Build

Linux and Windows builds include the plugin by default. On Linux, native packages ship it as `netdata-plugin-wmi`,
which the `netdata` package recommends, and static installers, Docker images and `netdata-installer.sh` builds contain
it. The Windows installer (MSI) contains `wmi.plugin.exe` and its stock configuration. On macOS and FreeBSD it is built
only on request: pass `--enable-plugin-wmi` to `netdata-installer.sh`, or configure CMake with `-DENABLE_PLUGIN_WMI=ON`.
`--disable-plugin-wmi` and `-DENABLE_PLUGIN_WMI=OFF` leave it out.

Installed plugins on Linux are `root:netdata` with mode `0750` and the `CAP_NET_RAW` file capability, which ping needs;
there is no setuid fallback. The Docker image makes the plugin setuid root instead, so it still starts when the
container runtime drops `NET_RAW` (ping is then disabled). On Windows the plugin runs as the Netdata service account,
LocalSystem, which may open raw ICMP sockets.

To build a standalone executable from `src/go` (no C compiler needed):

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o wmi.plugin ./cmd/wmiplugin
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o wmi.plugin.exe ./cmd/wmiplugin
```

A standalone Linux or macOS build cannot read `tls_ca` until it finds the `nd-run` helper; see "Configured credential
and TLS files" in [helper-packages.md](../go.d/docs/helper-packages.md). A Windows build reads it directly.
Jobs with `ping: true` need permission to open raw ICMP sockets. On Linux, run `sudo setcap cap_net_raw+ep wmi.plugin`.
On macOS, run the plugin as root. On Windows, run it as an administrator.

## Run one job in the foreground

Run the plugin as the Netdata service account, with the Agent's configuration and environment, so secret references
such as `${env:WMI_PASSWORD}` resolve the same way:

```sh
/usr/libexec/netdata/plugins.d/wmi.plugin -d -m windows -j fileserver
```

The debug output shows the job's checks and collections, and the charts it sends for the host's virtual node.

When the Agent runs the plugin, its log lines go to the Agent's collector log. On Windows that is the
`Netdata/Collectors` event log channel:

```powershell
Get-WinEvent -LogName Netdata/Collectors -MaxEvents 200 | Where-Object Message -Match 'wmi.plugin' | Select-Object TimeCreated, Message
```

## Node identity

A job without `vnode` derives its node's GUID from the host's SMBIOS system UUID (`Win32_ComputerSystemProduct.UUID`):
the SHA-1 name-based UUID, in the DNS namespace, of `wmi:` plus the UUID in lowercase canonical form. A host whose
firmware reports no usable UUID (empty, all zeros, all F's or a known firmware placeholder) gets `wmi:` plus its
canonical `host` (a lowercase DNS name without the trailing dot, or an unmapped IP address) instead. The startup check
reads the UUID and fixes the GUID for the life of the job; every collection reads it again as its first query and fails,
publishing nothing, while the host reports another identity (`collector/windows/host_scope.go`). The plugin never logs
the UUID. To see a host's UUID:

```powershell
Get-CimInstance Win32_ComputerSystemProduct | Select-Object UUID
```

## Kerberos

Kerberos jobs (`auth: kerberos`, DCOM only) read no `krb5.conf`: the realm comes from the `username` domain and the
domain controllers from `kdc` or the domain's DNS SRV records. Each job requests a service ticket for `host/<host>` with
AES encryption over TCP 88, keeps it in memory and reuses it until it nears expiry or a session fails after reaching the
host (`internal/wmiquery/kerberos.go`). gokrb5 tries the configured or DNS-listed KDCs in random order and moves on from
one that does not accept the connection within `kdcDialTimeout` (2 seconds). The poller does not follow referrals to
other realms, because gokrb5 would look their KDCs up in DNS without the collection deadline. go-msrpc still loads a
credentials cache named by the `KRB5_CCACHE` environment variable, when the Netdata service has one; leave that variable
unset for the plugin, because a cache it cannot parse makes every Kerberos session fail. The unit tests run these
exchanges against an in-process KDC and authenticate the ticket with go-msrpc's own Kerberos acceptor, so they need no
domain; a live check needs an Active Directory domain with the host as a member.

## Clock offset

`wmi.clock_offset` compares the host's clock, which the System query reads as `Timestamp_Object` in FILETIME units,
with the poller's clock at the middle of that query (`clockOffsetAt` in `collector/windows/system.go`). The host read
its clock while the query ran, so the result is off by at most half the query's duration. A System query that takes
longer than `maxClockQueryTime` (one second), such as the first one after the host unloaded its performance counter
provider, gives no offset.

## Find a counter set's WMI class

A performance counter set's WMI class name cannot be guessed from the counter set's name. Classic counter sets are named
after their service and object (`Win32_PerfRawData_PerfNet_Server` for the Server object), manifest-based ones after
their provider: often `Counters` (`Win32_PerfRawData_Counters_SMBServerShares` for SMB Server Shares), but not always
(`Win32_PerfRawData_MicrosoftWindowsW32TimePerf_WindowsTimeService` for Windows Time Service). A query for a name that
does not exist fails with `StatusInvalidClass`, exactly as for a counter set the host does not have, and the plugin
then queries that metric group only once an hour. List the classes on the host before concluding that one is missing:

```powershell
Get-CimClass -ClassName Win32_PerfRawData_* | Where-Object CimClassName -Match 'SMB' | Select-Object CimClassName
```

The class definition also tells how to read each counter: its `CounterType` qualifier separates point values
(`PERF_COUNTER_RAWCOUNT`, 65536, and `PERF_COUNTER_LARGE_RAWCOUNT`, 65792) from counts that Netdata charts as rates
(such as `PERF_COUNTER_BULK_COUNT`, 272696576):

```powershell
(Get-CimClass -ClassName Win32_PerfRawData_MicrosoftWindowsW32TimePerf_WindowsTimeService).CimClassProperties |
    Select-Object Name, CimType, @{ Name = 'CounterType'; Expression = { $_.Qualifiers['CounterType'].Value } }
```
