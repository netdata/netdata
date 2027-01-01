# Java application monitoring

`java.plugin` monitors HTTP requests and HikariCP pools in supported Java applications.
This experimental plugin is available only in source builds.
Review the [build instructions](../../../../packaging/java/README.md) and
[supported applications and setup](collector/java/metadata.yaml) before enabling it.
The integration page is not published while only source builds include the plugin. To publish it, add
`src/go/plugin/java/collector` to `integrations/_common.py` and `integrations/gen_docs_integrations.py`.
Passive JVM monitoring in `apps.plugin` runs independently.

## The host part, the discovery and the jobs

[The plugin command](../../cmd/javaplugin/main.go) runs three parts through the [Go Agent](../agent/README.md).

- The [host part](host/host.go) owns what exists once per host: the list of JVMs, the [receiver](host/port.go), the
  agent loads with their limit and the data of the Java applications Function. It is a service that runs as long as the
  plugin and knows no charts.
- The [discovery](jvmsd/) takes every list from the host part and decides which applications have a job. The
  [service discovery](../agent/discovery/sd/) of the Go Agent creates the jobs.
- A Java job is a [V2 collector](collector/java/) that monitors one application. It owns the settings, the metrics and
  the charts. While it runs, it holds a [registration](host/registration.go) with the host part. The load attempts, the
  accepted JVMs and their exports belong to the registration and end with it.

As long as every job has `load: never`, the host part only lists JVMs. It never uses root and the port stays closed.
Only the test of a job with another value uses both for a moment.

## One job for each application

An application is a JAR file name without version, together with the systemd service that runs it, or the account
outside a service. All JVMs with the same values belong to one job. In a service the account does not count: where cron
jobs run in `cron.service`, `orders@cron` covers the `orders.jar` of every account that starts it from its crontab. The
[jvm package](internal/jvm/application.go) derives the values from `/proc` and the local account file, never from what a
JVM reports. It keeps a part of the name that is not clearly a version, because one opt-in must not cover another
application. A JVM without a known JAR never matches a job.

The job name follows from these values: `<application>@<service>` or `<application>@~<account>`. A job with another name
is refused. Applications whose values differ only in characters that a job name cannot hold, such as `a.b` and `a_b`,
share one name, so only one of them can have a job. The Agent saves an edited job in a file with its name, so the end of
a very long name is replaced with a hash.

`load` decides what a job does.

| `load` | JVMs | Exports | Charts |
| --- | --- | --- | --- |
| `never` (default) | Nothing runs as root for this application | Refused | None |
| `startup` | The helper checks each running JVM without the agent once and loads nothing | Accepted | HTTP, pools and JVMs by monitoring state |
| `runtime` | The agent is loaded into eligible running JVMs, one at a time on the host | Accepted | HTTP, pools and JVMs by monitoring state |

A load into a running JVM can stall requests for a second or longer. Each JVM with the agent uses additional memory and
CPU.

`load` does not decide whether a JVM starts with the agent. Only the launch option of the application does, see
[Loading the agent when a JVM starts](#loading-the-agent-when-a-jvm-starts). `startup` and `runtime` both collect from
every JVM with the agent, however it got there.

## Discovery

The stock [service discovery](config/java/sd/jvm.conf) creates one job with `load: never` for each application. This
needs no root, opens no port and loads nothing.

- An application gets its job when one of its JVMs has been running for a minute. Short-lived tools of a build server
  get none. A JVM with the agent is no such tool, so its application gets the job at once. Otherwise the charts would
  lack the first minute after a reboot.
- It keeps the job for 10 minutes after its last JVM has ended, so a deployment changes neither the job nor its charts.
  A list that fails changes nothing.
- Netdata creates jobs for at most 100 applications of one account, because any account can start processes that look
  like Java applications. Those that have a job keep it. The log names the ID of an account that reaches the limit.
- JVMs of root or the root group, in another PID or user namespace, with mixed credentials or without a known JAR get
  no job.
- An application whose launch rules out the agent gets one, because a restart can change that.

The pipeline `jvm` has two settings: `load` for the jobs, and `include`, a simple pattern for the names of the
applications that get this value. The [selection](jvmsd/selection.go) decides, and all other applications get `never`.
The rule below these settings only copies the values of a target into a job. The form doesn't show it, because a wrong
template could load the agent into an application that somebody wanted to keep out.

The [tracker](jvmsd/applications.go) that decides about ages, ends and limits belongs to the plugin, not to the pipeline.
Each edit of the settings starts a new pipeline, and an application that is just being deployed must not lose its job
because of that. A pipeline sends a target only for the name, service and account of an application and its `load`, so
nothing about single JVMs ever replaces a job.

## Configuring the jobs

To monitor one application, edit its job in **Dynamic Configuration** and set `load`. `runtime` is the way to try it, and
`startup` the way to keep it. The edit is saved under the name of the job. It survives new versions, restarts and the
end of the application.

To monitor all applications with exceptions, edit the pipeline `jvm` in the service discovery of the plugin, or copy
the stock file to `java/sd/jvm.conf` in the Agent configuration directory:

```yaml
discoverer:
  jvm:
    load: runtime
    include: '!billing* !ledger *'
```

This also covers applications that start later and that nobody has seen yet. The exceptions also apply to new versions.
Edited jobs and jobs from a file keep their settings, so an explicit `never` wins over the discovery. With `runtime`,
Netdata loads the agent into at most six JVMs of a host. With `startup` instead, the Java applications table shows the
launch option for each application.

- The first name that matches decides, so exceptions come first and `*` last. Upper and lower case matter. The discovery
  refuses settings that can only be a mistake, such as exceptions after `*` or without it, and logs the reason.
- Keep the quotes in the file. Without them, YAML reads `!billing* orders*` as `orders*`, and Netdata cannot notice it.
- Change the pipeline `jvm` instead of adding a second one. With two, the jobs can stay on `never`.

A job from [`java/java.conf`](config/java/java.conf) replaces the discovered job of the same application. This file
contains only commented examples. To create no jobs, disable the pipeline or set `disabled: yes` in its file. Jobs from
files and from the UI stay.

A removed edit doesn't bring the discovered job back at once
([#23302](https://github.com/netdata/netdata/issues/23302)). It returns after a restart of Netdata, or when the
application has been gone for 10 minutes and starts again. To keep a job without the agent, set `load` to `never`
instead of removing the edit.

The plugin-level [`java.conf`](config/java.conf) only enables the plugin and its module. `enabled: no` stops everything.
`java: no` below `modules` removes the jobs and the discovery. The host part keeps listing JVMs, and the Function keeps
showing them.

The **Details** column of the Java applications table names the job of an application that isn't monitored, or tells why
it has none and what to do.

Restart Netdata to apply file changes. A saved UI configuration takes precedence over the file and replaces the whole
job. The plugin requires an Agent that restores saved choices before starting a job.

Configuration preview only converts settings to YAML, also when a job would refuse them. Enable and Restart reuse the
current settings. Test does more than check the values, and never loads the agent:

- The test of the pipeline lists the JVMs once. It fails when a name in `include` matches no running application or has no
  effect, because an exception with a typo would let the agent into the application.
- The [test of a job](host/trial.go) tells what the Java applications table would show for the job. It fails when no
  such application runs, when Netdata doesn't support it, or when the receiver cannot open. Otherwise the helper checks
  the JVMs for the chosen `load`. The test uses the list and the loads that the host part knows, but it stores nothing
  there. So it doesn't disturb running jobs, doesn't wait for them and takes none of the six places. Without contact to
  the JVM, nobody knows how much of its heap is in memory. The test of `runtime` therefore refuses only what the load is
  sure to refuse, and the load measures again.

Both can fail for an application that just isn't running. Then the settings can still be saved.

## Loading the agent when a JVM starts

An application must start and run, whatever is wrong with Netdata. So Netdata never edits a service, and in every doubt
the agent stays out.

1. The user sets `load: startup`. The helper examines the running JVMs of the application and answers for each whether
   its next start would work with the launch option. This reads files only and does not contact the JVM.
2. The Java applications table shows the status **Launch option missing** with [a command](host/launch.go), or the
   reason and what to change first. An option for a systemd service reaches all its JVMs, so the command appears only
   when every JVM of the service belongs to this application and passes the check. For a service that also runs other
   Java programs, and outside a service, the table shows the option for
   [one `java` command](#the-option-in-one-java-command) instead. That reaches no other JVM, so the other JVMs don't
   matter. Netdata does not examine programs whose job has `load: never`.

   A JVM that got the agent while it ran keeps sending data until its next restart. The helper examines it, too. The
   status stays **Collecting**, and the details tell that the monitoring ends with the next restart and show the same
   command. So one restart is enough, and the user chooses when.
3. The user copies the command. It creates one file for the service and lets systemd read it. The name of the unit is
   an argument of the script and never a part of it, and a name that systemd would not accept gets no command.

   ```bash
   sudo sh -c 'umask 022; d=/etc/systemd/system/$0.d; mkdir -p "$d" && printf "%s\n" "[Service]" "EnvironmentFile=-/usr/share/netdata/java/start.env" > "$d/netdata-java.conf" && systemctl daemon-reload' shop.service
   ```

   Then the user restarts the application, or its instances one after the other. The table names the restart command of
   each JVM. Netdata [reads the file](host/option.go) if it can. For a JVM that is older than the file, the table shows
   the status **Restart required**. For a JVM that has started since then without the agent, it tells that the option
   has not reached the application. `ls /etc/systemd/system/*.d/netdata-java.conf` lists all services with the option.
   This command removes it, and the next restart ends the monitoring:

   ```bash
   sudo rm /etc/systemd/system/shop.service.d/netdata-java.conf && sudo systemctl daemon-reload
   ```

4. systemd reads `start.env` at each start. It sets `JDK_JAVA_OPTIONS`, which adds
   `-javaagent:/usr/share/netdata/java/netdata-java-start.jar` to every `java` command of the service.
5. The JVM runs the [launcher](../../../collectors/java.plugin/launcher/org/netdata/start/Launcher.java) before the
   application. It works on Java 8 and later and never lets an error reach the application. It makes the
   [same checks](../../../collectors/java.plugin/launcher/org/netdata/start/Eligibility.java) as the Attach client,
   compares the checksums of the agent files, [checks the memory](#memory) and starts the agent.
   Otherwise the application runs without it. JDK tools and other Java programs of the service never get the agent, but
   they read the option, too.
6. When `java -jar` starts without the agent on Java 17, 21 or 25, an idle thread keeps the
   [reason](internal/protocol/refusal.go) in its name, such as `netdata-options`. The table explains it. A name like
   `netdata-m120` also has the missing MiB.

The option alone is the consent to load. Netdata loads nothing itself, so these JVMs don't count for the limit of six.

### Which applications can have the agent

[One class](../../../collectors/java.plugin/launcher/org/netdata/start/Eligibility.java) decides for the launcher and
the Attach client.

- **Libraries.** It has the lowest tested versions of Spring Boot, Spring MVC, Tomcat and HikariCP for each line of
  Spring Boot. Later patch releases of the same lines are accepted, because applications get them all the time and a
  refused update would end the monitoring. A new line needs a test with a real application first.
- **Java options.** Only known options are accepted, because others can change which program runs. The same rule applies
  to the command line and to the variables `JAVA_TOOL_OPTIONS` and `_JAVA_OPTIONS`. `JDK_JAVA_OPTIONS` of the
  application is accepted only for a load into the running JVM. `EnvironmentFile=` takes precedence over `Environment=`
  in a systemd service, so the launch option would replace these options without a message.
- **Order of the options.** Java applies `JAVA_TOOL_OPTIONS`, `JDK_JAVA_OPTIONS`, the command line and `_JAVA_OPTIONS`
  in this order, and the last value of an option wins. The check of the memory needs the value that wins. The launcher
  gets it from the JVM. The Attach client [splits the variables](../../../collectors/java.plugin/NetdataAttach.java)
  like the JVM does and refuses values that the JVM would refuse. The other checks refuse an option wherever it is, also
  when a later one cancels it. Netdata then only monitors less, and the reason names the option and its variable.

`java.plugin` applies the [rule for options](internal/jvm/launch.go) to the command line before the helper runs. The
tests of both implementations read [the same cases](../../../collectors/java.plugin/tests/options.txt).

The [reason](internal/protocol/refusal.go) names the library with its version, the option, the other agent and the
variable, but never a value, which can contain a password. A thread name has no room for that, so the launcher tells
only the kind of the reason. The library comes before the Java version, because it takes more work to change.

### What can keep an application from starting

The launcher cannot help when the JVM ends before it runs, or when something else fails because of the option. The check
finds these causes in the running JVMs and then shows no command:

- The service cannot read the launcher, for example with `InaccessiblePaths=` or a different root directory. systemd
  reads `start.env` outside these restrictions, so the option is set anyway.
- The JVM runs in a profile of AppArmor or a domain of SELinux. It can deny access, but `/proc` tells only its name.
  The check accepts AppArmor profiles in complain mode and the SELinux types `unconfined_*`, which services without a
  policy of their own have. It also accepts the profile or domain that the helper itself runs in, because the helper
  reads the files as the application user. Users who have allowed access can add the option without the check.
- The Java runtime has no module `java.instrument`.
- The options `-XX:MaxMetaspaceSize` and `-XX:CompressedClassSpaceSize` limit the memory for classes. In testing with
  Java 17, 21 and 25, the agent needed up to 28 MiB of it, and up to 4 MiB of the compressed class space, however large
  the application was. When nothing is left, no class can be loaded, and with `-XX:+ExitOnOutOfMemoryError` the JVM
  ends. So the lowest limits are 256 MiB and 64 MiB, for the launcher and for a load, too. When an option is there more
  than once, each value counts. A size in hexadecimal digits is refused. Netdata doesn't know how much the application
  uses itself. One that needs nearly all of its limit without the agent needs a higher one.
- The JVM writes a class data archive, for example with `-XX:ArchiveClassesAtExit`. Java refuses to write one with an
  agent and doesn't start. After a load into the running JVM, the changed classes end up in the archive. Java 25 also
  doesn't start when `-XX:AOTMode=on` requires a cache that was written without the agent. So the helper refuses such
  applications for both values of `load`.

The check cannot see the following, so the table tells how to go back. The first two concern only the option for a
whole service:

- Other `java` commands of the service that aren't running, for example in `ExecStartPre=` or earlier in a start
  script. The causes above apply to them, too.
- A script that reads the output of `java -version 2>&1`. Java first prints `NOTE: Picked up JDK_JAVA_OPTIONS`.
- A limit of threads, such as `TasksMax=`, that leaves no room. The agent adds about ten.
- Later changes of the runtime or the isolation of the service, or a deleted launcher.
  [Installation and removal](../../../../packaging/java/README.md) keep the launcher readable at every moment.

### Memory

An application with a memory limit must not be killed because of the agent. The
[check](../../../collectors/java.plugin/launcher/org/netdata/start/Memory.java) runs in the launcher, and in the Attach
client right before a load. It assumes that the heap grows to its maximum, and adds what a JVM with the agent needs
besides. Options in variables count, too. These amounts are above the highest values measured with Java 21, with many
clients and many classes. An application that needs much more outside its heap, for example for direct buffers, is not
covered.

| When | Memory that must be free below every limit |
| --- | --- |
| The JVM starts | The maximum heap and 464 MiB, minus what the JVM uses already |
| The JVM runs | What the heap can still grow, and 464 MiB minus what the JVM uses outside its heap, but at least 256 MiB |

An application is often still starting when Netdata loads the agent, so a load has to count the same 464 MiB. The check
before the launch option uses the rule of the launcher, and the memory of the running JVM counts as free. It asks for at
least 160 MiB for the agent. This is more than the launcher asks for only when the JVM already uses more than about
300 MiB outside its heap. A JVM that has the agent already doesn't need them again.

- The limits are `memory.max` and `memory.high` of all enclosing groups. A group without them doesn't count. Inactive
  file pages count as free, because the kernel reclaims them. The tables of the garbage collector add 1/32 to the heap.
- The host needs the same amount of available memory, but at most 256 MiB of the heap count there. Without `-Xmx`, Java
  takes a quarter of the memory as the maximum, whatever the application needs. Few hosts have that much left, and
  their applications run nevertheless. A limit, however, is meant for this application.
- The table tells how much memory is missing, or which value cannot be read. The number is enough for each limit that
  is too small, and has a reserve of 16 MiB. When the maximum heap follows from the limit, the number includes the
  larger heap.
- The agent keeps about 10 MiB in the heap. Nothing checks this. An application that needs nearly all of its `-Xmx`
  without the agent needs a higher one.
- JVMs that start at the same moment below one limit see the same free memory. The check cannot add them up.

When the launcher cannot read a value, the application runs without the agent. The check finds three reasons for that:
`ProcSubset=pid` hides `/proc/meminfo`, `ProtectControlGroups=private` or `strict` hides the limits above the service,
and hosts with cgroup v1 have them elsewhere.

### The option in one java command

```sh
java $(d=/usr/share/netdata/java; [ -r $d/start.env ] && echo -javaagent:$d/netdata-java-start.jar) -jar orders.jar
```

This reaches exactly one JVM. An exported `JDK_JAVA_OPTIONS` would also reach every Java program that the script or the
application starts. The shell leaves the option out when `start.env` doesn't exist. A removal of Netdata deletes this
file first. It deletes the launcher seconds later, and only when no process has the option. The table shows this form
for services that also run other Java programs and for applications outside a service, which include the services of
`systemd --user`.

Use it, too, when the option for a service has no effect. It reaches only programs that inherit the environment of
the service. Commands such as `env -i`, `sudo` and `su` clear it, and cron sets its own. The table then tells after the
restart that the process started without the option.

The command must be in a shell script. Programs that start `java` themselves, such as systemd with `ExecStart=` and
supervisord with `command=`, don't expand `$(…)`. Let them start a script that runs the command with `exec`.

## From a running JVM to charts

1. The host part lists the JVMs when the plugin starts and at least every minute. Every five seconds it looks whether
   other `java` processes run than before or a service has got the launch option, and
   [lists the JVMs again](host/host.go) if so. It also does that when a job starts, when a JVM is old enough for a load,
   every five seconds while an application waits for its job, and at the first export of an unknown JVM. Lists take less
   than a tenth of the time, however often applications start. [Listing](internal/jvm/) needs no privileges. It offers
   every complete list to the discovery, together with the JVMs that have the agent, and
   [reconciles](host/reconcile.go) it with the [load markers](internal/marker/) and the registrations.
2. A [running job](collector/java/run.go) registers and requests a list at once. The first job with `load: startup` or
   `load: runtime` opens the receiver on a port that only privileged processes can open. The
   [control loop](host/control.go) [dispatches](host/dispatch.go) one load or check at a time for all jobs.
3. The [helper client](host/helper.go) invokes `nd-java-monitor` through two fixed `ndsudo` commands:
   `java-attach-v2` loads the agent, and `java-check-v2` only examines a JVM. The request says whether that is for the
   launch option or, in the test of a job, for a load into the running JVM. Both executables use the same
   [protocol](internal/protocol/). The [monitor](monitor/) runs as root only for these commands. It repeats all checks
   and supervises the [Attach client](../../../collectors/java.plugin/NetdataAttach.java) running as the application
   user. Only a load creates a marker.
4. The OpenTelemetry Java agent and [Netdata extension](../../../collectors/java.plugin/extension/) export metrics to
   the [receiver](host/receiver.go) every second. The [ingestion package](internal/ingest/)
   validates the expected metrics and prepares intervals for each JVM.
5. Once a second, each job's [collection](collector/java/collect.go) publishes
   [observations](collector/java/write_metrics.go) for the [chart templates](collector/java/charts.yaml). The
   [runtime](../framework/jobruntime/README.md#chart-sample-times) timestamps completed intervals on whole-second
   ticks.

The read-only [Java applications Function](javafunc/router.go) reads a [snapshot](host/applications.go) without listing
processes or loading agents. The chart of JVMs by monitoring state and the Function use the same
[assessment](host/target.go) of each JVM. A job with `load: never` has no charts, also when a JVM still has the agent.

The [log](host/report.go) has one line for each JVM of a job that got the agent or cannot have it. It tells whether
Netdata has loaded the agent or the application already had it. Nobody looks at the table after a restart, so a warning
tells when a JVM without the agent follows one that had it. When other instances still have the agent, that must be
within 10 minutes, because a later one is new. In a deployment without a pause, the next JVM starts before the other one
ends. When it has started less than 10 minutes before that, the warning comes three minutes after the end, unless
another JVM has started since then. A line also tells when the job of such a JVM changes to `load: never`. A job gets at
most 20 lines and 20 warnings in an hour. On hosts with systemd-journald, the log of Netdata is in a namespace of its
own:

```bash
sudo journalctl --namespace=netdata --grep="monitoring has ended"
```

A row of the Function opens the charts of its JVM. Each collection tells the host part which charts exist, and the
Function offers only these.

## Names in the charts

The labels name the application and its service or account. `service_name` has the running unit, such as
`orders@8081.service`, like the passive charts of `apps.plugin`. The chart of the JVMs belongs to the job, so its
`service` has no instance.

**`jvm`** tells the charts of one JVM from all others. The [host part](host/label.go) assigns it with each list, and a
JVM keeps it for as long as it runs the same application and the plugin runs.

- The only JVM of its application in a running service gets a name that follows from the service and the application.
  The next JVM gets the same one, so the charts continue after a restart.
- Two running JVMs never share a name. If the name of the service is still in use, or a service has several JVMs of the
  application, the name also has the PID, because nothing tells which JVM replaces which. The same is true outside a
  service. Such charts end with their JVM.
- The names are not stored. After a restart of Netdata, each JVM gets the name that fits then. So one that shares its
  service meanwhile, or doesn't anymore, can start new charts.
- A JVM that no list contains yet has no name. Its exports wait for the list, which the first export requests.

**`pool`** is the name of the pool in HikariCP. The [extension](../../../collectors/java.plugin/extension/) reads it
once, when it observes the pool first, and sends it with the limit of the pool. Agents of earlier builds send none, and
the random ID of the pool takes its place. The receiver [cleans the name](internal/ingest/pools.go). The Agent replaces
many characters in the ID of a chart, so two different names can mean the same chart. A pool that would share a chart
gets a part of its ID, too.

## Values and gaps

- The Agent draws a line across seconds in which a chart got nothing. So a chart gets an explicit gap for each second
  without data for as long as its JVM is monitored, and it begins with one, because it can continue an earlier chart.
- An application without enough CPU exports late, and one export can contain the requests of many seconds. The charts
  then show the average rate over the [time between the two exports](internal/ingest/frames.go), once, when the export
  arrives. A job writes only the current second, so the seconds before stay empty. The rate is right, but the sum over
  such a time is too low.
  - A distance of up to 1.5 seconds is one second with jitter, and its counts are shown unchanged. One of up to 2.5
    seconds is two seconds. The second in which the export arrives and the next one show half of the counts each, so a
    single lost second changes no sum. A late export and the one that follows it in time are often two seconds together.
    An export that is already 1.5 seconds old when it is collected is too old for the next second. Then only one second
    shows its average, and the sum is too low.
  - Each second shows one export. When a collection is missed, or a JVM reports before Netdata has listed it, exports
    wait, and the charts of this JVM can stay up to 2.5 seconds behind.
  - An export that arrives 2.5 seconds or more after it was made is too old for the current second. The next one
    contains its requests. The same applies to one that follows the last one within half a second.
  - After a minute, the counting starts again. In tests with 5 % of a CPU, working applications were silent for up to 42
    seconds. The alerts for server errors and missing data look back a minute, too.
  - Requests in progress and pools have only the values from the moment of an export. Nobody knows the values between
    two exports, so there is a gap.
- HTTP loses no request at the beginning, because the first export only starts the counting. Durations lose nothing
  either when they begin together with it. Pools and requests in progress usually lose their first value to the gap.
- A JVM keeps its agent until it restarts. One with the agent of an earlier build doesn't report requests in progress,
  so it gets no chart for them.
- The chart of responses without a status code begins with the first one. It is always one second late, so the gap at
  its beginning doesn't hide this response. It gets its last value one second after its JVM has ended.
- The average duration is exact. The 95th percentile is interpolated within a range of the heatmap. No request takes
  longer than all of them together, so this is its limit. With less than 20 requests in a second, it stands for the
  slowest one, so it is never shown below the average. The last range has no upper limit, so there it is 10 seconds or
  the average, if this is longer.
- Durations need the Tomcat instrumentation. An application that reports only the Servlet instrumentation has no
  charts of the duration, because a part of each request can be missing there.

## Alerts

The [alerts](../../../health/health.d/java.conf) tell about server errors, a pool without free connections and JVMs that
send no data. A window without any value makes an alert undefined instead of clear, because a frozen application has not
recovered. The alert for errors compares average rates instead of sums, because the sum of a chart is too low when an
application exports late. It needs more than two requests per second. When Netdata was stopped for more than a minute
and an application reports only some seconds after the start, the alert for missing data is raised until then. Its
notification waits a minute, longer than any working application was silent in the tests.

## When something fails or ends

- **The receiver cannot open.** Another program uses the port, or the kernel cannot name the owner of a connection.
  Every job with `load: startup` or `load: runtime` fails with the cause and is retried every minute until it runs. Jobs
  that start at the same time share one attempt. Jobs with `load: never` run.
- **The receiver ends later.** The jobs keep running. The host part opens the receiver again every minute and loads
  no agent in the meantime. The log names each cause once.
- **The JVMs cannot be listed.** Nothing changes for JVMs that are already monitored. No agent is loaded, a JVM that
  starts meanwhile has no charts, and the Function shows the reason instead of rows.
- **A job ends.** An edit, Disable, Restart, Remove or the end of the plugin withdraws the registration. This cancels
  the helper call for this job and waits for it. Other jobs keep their loads, attempts and charts. The last job that
  collects closes the port. A job that follows tries refused JVMs once more.
- **A defect causes a panic.** In the loop that lists the JVMs, only the host part ends, and only a new process starts
  it again. All jobs fail, and the Function asks for a restart of Netdata. In a goroutine of the receiver, a panic
  ends the whole plugin. The Agent starts a failed plugin again if it has produced output, and a registered Function
  counts as output. The pause before that is 10 seconds by default. The markers prevent a second load.

## Which exports the receiver accepts

All JVMs use the same [settings file](../../../collectors/java.plugin/opentelemetry-javaagent.properties.in), and no
secret exists. The receiver recognizes the sender in two steps.

- For each new connection, the kernel [names the account](internal/peercred/) that owns the other end. This needs the
  kernel module `tcp_diag` and netlink sockets. The receiver closes connections of root and connections that the client
  has closed in the meantime. It also closes connections of accounts without a running JVM that has the agent. An
  account gets one connection for each of these JVMs and two more, up to 64 of the 128 places, so it cannot lock out
  other accounts. Applications of the same account share these places. The [count](host/gate.go) has no limit for the
  whole host, so thousands of processes of another account change nothing. When a count fails, the previous one holds.
- The extension adds the PID and the start time of its process to every export. Before it reads the body, the receiver
  checks in `/proc` that this process exists and belongs to the account. The process must have a load marker or the
  thread of the agent, and a running job with `load: startup` or `load: runtime` must monitor its application. The
  application also comes from `/proc`.

An account can therefore send false values only for its own monitored JVMs. It can also start a process with such a
thread name, which gives it nothing more than that.

The agent starts an export every second, also when the last one is still on its way. By default it would then overwrite
the data that is being sent, and print an exception to the output of the application. The setting `memory_mode` prevents
this.

The receiver accepts [every version of the agent](internal/ingest/http.go) that Netdata has installed so far, so running
JVMs keep sending after an update. It decodes four exports at a time, because the decoded data of one can need 32 MiB.

The markers in `/run/netdata-java` are the only record of loads into running JVMs. The helper creates one right before a
load, and only a later load removes the markers of processes that have certainly exited. A marked JVM never gets a
second load. After a restart of the plugin, marked JVMs continue to export and the plugin tries refused JVMs once more.
The extension also starts an idle thread named `netdata-agent`, which shows the agent in a JVM without a marker, such as
every JVM that started with it.

The list shows JVMs in another PID or user namespace as unsupported. Only the helper can detect other isolation, such
as a private network or root directory. It refuses the load, and the table shows its reason.

The host part loads the agent only for a registration that allows it and enforces the limits of the host. Treat the
Netdata service account and callers allowed to invoke these `ndsudo` operations as trusted. They can invoke the helper
independently of the jobs. The helper checks the bundle and target and runs the Attach client as the application user.

## Stopping monitoring

Change the job to `load: never` or disable it. Each of these stops new loads for the application and refuses
its exports. A load already handed to a JVM may finish. To unload the Java agent, remove the launch option if the
application has it, and restart the application. Until then, the agent tries to export every second. It writes nothing
to the application's output. Only the JVM itself can write a few lines there, once, about the agent or the launch
option.

Removing Netdata needs no order. The removal deletes `start.env` first, so services with the option start without
it from then on. It keeps the launcher while a running process still has the option.

Run `java.plugin --status` as root or as the Netdata account to list the applications that have or may have the agent,
with their PID and owner. An application may have it when Netdata does not know how a load ended. This works after
monitoring stops. Use `--help` or `--version` for command information.
