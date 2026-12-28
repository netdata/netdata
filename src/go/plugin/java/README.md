# Java application monitoring

`java.plugin` monitors HTTP requests and HikariCP pools in supported Java applications.
This experimental plugin is available only in source builds.
Review the [build instructions](../../../../packaging/java/README.md) and
[supported applications and setup](collector/java/metadata.yaml) before enabling it.
The integration page is not published while only source builds include the plugin. To publish it, add
`src/go/plugin/java/collector` to `integrations/_common.py` and `integrations/gen_docs_integrations.py`.
Passive JVM monitoring in `apps.plugin` runs independently.

## The host part and the job

[The plugin command](../../cmd/javaplugin/main.go) runs two parts through the [Go Agent](../agent/README.md).

- The [host part](host/host.go) owns what exists once per host: the list of JVMs, the receiver, the agent loads with
  their limit and the data of the Java applications Function. It is a service that runs as long as the plugin and
  knows neither job settings nor charts.
- The Java job is a single [V2 collector](collector/java/). It owns the settings, the metrics and the charts. While
  live instrumentation is on, it holds a [registration](host/registration.go) with the host part. Only one job can
  register at a time.

Without a registration, the host part only lists JVMs. It never uses root and the port stays closed.

## Configuring the job

Use **Dynamic Configuration** to edit the Java job or copy the [stock configuration](config/java/java.conf) to
`java/java.conf` in the Agent configuration directory. Set `live_instrumentation` to `true` to inspect and instrument
eligible local JVMs. Set `include` first to choose the applications by JAR file name. Loading can stall requests for a
second or longer. Each instrumented JVM uses additional memory and CPU.

The plugin-level [`java.conf`](config/java.conf) only enables the plugin and its module. `enabled: no` stops everything.
`java: no` below `modules` removes only the job. The host part keeps listing JVMs, and the Function keeps showing them.

Restart Netdata to apply file changes. A saved UI configuration takes precedence over the file
and replaces the whole job, including `include`. Check the effective settings in the UI.
The plugin requires an Agent that restores saved choices before starting a job. Earlier development
builds used a separate activation file. Its settings are ignored. Set `include` before opting in.

The stock job runs with instrumentation off. Test and configuration preview check settings without
contacting JVMs. Enable and Restart reuse the current settings.

## From a running JVM to charts

1. The host part lists the JVMs when the plugin starts and every minute. [Listing](internal/jvm/) needs no privileges.
   It [reconciles](host/reconcile.go) every list with the [load markers](internal/marker/).
2. The [running job](collector/java/run.go) registers. This opens the receiver on a port that only privileged processes
   can open, and requests a list at once. The [control loop](host/control.go) of the registration
   [dispatches](host/dispatch.go) one attachment at a time.
3. The [helper client](host/helper.go) invokes `nd-java-monitor` through the fixed `ndsudo` command
   `java-attach-v2`. Both executables use the same [protocol](internal/protocol/). The [monitor](monitor/) runs as root
   only for a load. It repeats all checks, creates the marker and supervises the
   [Attach client](../../../collectors/java.plugin/NetdataAttach.java) running as the application user.
4. The OpenTelemetry Java agent and [Netdata extension](../../../collectors/java.plugin/extension/) export metrics to
   the [receiver](host/receiver.go) every second. The [ingestion package](internal/ingest/)
   validates the expected metrics and prepares intervals for each JVM.
5. Once a second, [collection](collector/java/collect.go) publishes [observations](collector/java/write_metrics.go) for
   the [chart templates](collector/java/charts.yaml). The
   [runtime](../framework/jobruntime/README.md#chart-sample-times) timestamps completed intervals on whole-second
   ticks.

The read-only [Java applications Function](javafunc/router.go) reads a [snapshot](host/applications.go) without listing
processes or loading agents.

## When something fails or ends

- **The receiver cannot open.** Another program uses the port, or the kernel cannot name the owner of a connection.
  The job fails with the cause and is retried every minute until it runs.
- **The receiver ends later.** The job keeps running. The registration opens the receiver again every minute and loads
  no agent in the meantime. The log names each cause once.
- **The JVMs cannot be listed.** Nothing changes for JVMs that are already monitored. No agent is loaded, and the
  Function shows the reason instead of rows.
- **The job ends.** An edit, Disable, Restart or the end of the plugin withdraws the registration. This cancels a
  running helper call, waits for it and closes the port before the next job can register. A job that follows tries
  refused JVMs once more.
- **A defect causes a panic.** In the loop that lists the JVMs, only the host part ends, and only a new process starts
  it again. The job fails, and the Function asks for a restart of Netdata. In a goroutine of the registration, a panic
  ends the whole plugin. The Agent starts a failed plugin again if it has produced output, and a registered Function
  counts as output. The pause before that is 10 seconds by default. The markers prevent a second load.

## Which exports the receiver accepts

All JVMs use the same [settings file](../../../collectors/java.plugin/opentelemetry-javaagent.properties.in), and no
secret exists. The receiver recognizes the sender in two steps.

- For each new connection, the kernel [names the account](internal/peercred/) that owns the other end. This needs the
  kernel module `tcp_diag` and netlink sockets. The receiver closes connections of root and connections that the client
  has closed in the meantime. It also closes connections of accounts without a running JVM that has a load marker. One
  account can hold 8 of the 16 places, so its idle connections alone don't lock out other accounts. Applications of the
  same account share these places.
- The extension adds the PID and the start time of its process to every export. Before it reads the body, the receiver
  checks in `/proc` that this process exists and belongs to the account. The process must have a load marker, and the
  job must select its application. The application name also comes from `/proc`.

An account can therefore send false values only for its own monitored JVMs.

The markers in `/run/netdata-java` are the only record of loads. The helper creates one right before a load, and only a
later load removes the markers of processes that have certainly exited. A marked JVM never gets a second load. After a
restart of the plugin, marked JVMs continue to export and the plugin tries refused JVMs once more. The extension also
starts an idle thread named `netdata-agent`, which shows the agent in a JVM whose marker is missing.

The list shows JVMs in another PID namespace as unsupported. Only the helper can detect other isolation, such as a
private network or root directory. It refuses the load, and the table shows its reason.

The job enforces the opt-in and the application selection, the host part enforces the dispatch limits. Treat the Netdata
service account and callers allowed to invoke this `ndsudo` operation as trusted. They can invoke the helper
independently of the job. The helper checks the bundle and target and runs the Attach client as the application user.

## Stopping monitoring

Save `live_instrumentation: false` to withdraw the opt-in. Disabling the job pauses it and retains the setting. Both
actions stop new dispatches and close the receiver. A load already handed to a JVM may finish. Restart affected
applications to unload the Java agent. Until then, the agent tries to export every second. It writes nothing to the
application's output. Only the JVM itself can write a few warnings there, once, when the agent is loaded.

Run `java.plugin --status` as root or as the Netdata account to list the JVMs that need a restart. This works after
monitoring stops. Use `--help` or `--version` for command information.
