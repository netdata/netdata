# Java application monitoring

`java.plugin` monitors HTTP requests and HikariCP pools in supported Java applications.
This experimental plugin is available only in source builds.
Review the [build instructions](../../../../packaging/java/README.md) and
[supported applications and setup](collector/java/metadata.yaml) before enabling it.
The integration page is not published while only source builds include the plugin. To publish it, add
`src/go/plugin/java/collector` to `integrations/_common.py` and `integrations/gen_docs_integrations.py`.
Passive JVM monitoring in `apps.plugin` runs independently.

## One job per host

[The plugin command](../../cmd/javaplugin/main.go) hosts a single [V2 collector](collector/java/)
through the [Go Agent](../agent/README.md). Use **Dynamic Configuration** to edit the Java job
or copy the [stock configuration](config/java/java.conf) to `java/java.conf` in the Agent configuration
directory. Set `live_instrumentation` to `true` to inspect and instrument eligible local JVMs.
Set `include` first to choose the applications by JAR file name. Loading can stall requests for
a second or longer. Each instrumented JVM uses additional memory and CPU.

The plugin-level [`java.conf`](config/java.conf) only enables the plugin and its module.

Restart Netdata to apply file changes. A saved UI configuration takes precedence over the file
and replaces the whole job, including `include`. Check the effective settings in the UI.
The plugin requires an Agent that restores saved choices before starting a job. Earlier development
builds used a separate activation file. Its settings are ignored. Set `include` before opting in.

The stock job runs with instrumentation off. Test and configuration preview check settings without
contacting JVMs. Enable and Restart reuse the current settings. The job lists JVMs only when enabled
with live instrumentation on.

## From a running JVM to charts

1. The [runner](collector/java/run.go) opens the receiver on a port that only privileged processes can open. The
   [control loop](collector/java/control.go) lists the JVMs immediately and every minute.
   [Listing](internal/jvm/) needs no privileges. The loop [reconciles](collector/java/reconcile.go) every list with the
   [load markers](internal/marker/) and [dispatches](collector/java/dispatch.go) one attachment at a time.
2. The [helper client](collector/java/helper.go) invokes `nd-java-monitor` through the fixed `ndsudo` command
   `java-attach-v2`. Both executables use the same [protocol](internal/protocol/). The [monitor](monitor/) runs as root
   only for a load. It repeats all checks, creates the marker and supervises the
   [Attach client](../../../collectors/java.plugin/NetdataAttach.java) running as the application user.
3. The OpenTelemetry Java agent and [Netdata extension](../../../collectors/java.plugin/extension/) export metrics to
   the [receiver](collector/java/receiver.go) every second. The [ingestion package](collector/java/internal/ingest/)
   validates the expected metrics and prepares intervals for each JVM.
4. Once a second, [collection](collector/java/collect.go) publishes [observations](collector/java/write_metrics.go) for
   the [chart templates](collector/java/charts.yaml). The
   [runtime](../framework/jobruntime/README.md#chart-sample-times) timestamps completed intervals on whole-second
   ticks. The read-only [Java applications Function](collector/java/javafunc/router.go) reads a
   [snapshot](collector/java/func_deps.go) without listing processes or loading agents.

## Which exports the receiver accepts

All JVMs use the same [settings file](../../../collectors/java.plugin/opentelemetry-javaagent.properties.in), and no
secret exists. The receiver recognizes the sender in two steps.

- For each new connection, the kernel [names the account](collector/java/internal/peercred/) that owns the other end.
  This needs the kernel module `tcp_diag` and netlink sockets. Without them, the job fails with the cause.
  The receiver closes connections of root and connections that the client has closed in the meantime. It also closes
  connections of accounts without a running JVM that has a load marker. One account can hold 8 of the 16 places, so its
  idle connections alone don't lock out other accounts. Applications of the same account share these places.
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

The collector enforces the opt-in, the application selection and dispatch limits. Treat the Netdata service account and
callers allowed to invoke this `ndsudo` operation as trusted. They can invoke the helper independently of the job. The
helper checks the bundle and target and runs the Attach client as the application user.

## Stopping monitoring

Save `live_instrumentation: false` to withdraw the opt-in. Disabling the job pauses it and retains the setting. Both
actions stop new dispatches and close the receiver. A load already handed to a JVM may finish. Restart affected
applications to unload the Java agent. Until then, the agent tries to export every second. It writes nothing to the
application's output. Only the JVM itself can write a few warnings there, once, when the agent is loaded.

Run `java.plugin --status` as root or as the Netdata account to list the JVMs that need a restart. This works after
monitoring stops. Use `--help` or `--version` for command information.
