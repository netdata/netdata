## Goal

Netdata on this machine collects [[ name ]] data.

[% include 'agent_prompt/_before.md' %]
## Steps

[% if file %]
[% if contexts and not (adds_go_d_job or required_options or notes) %]
First, run the check under Verify without waiting. If the charts are there, Netdata already collects this data: tell me, and go on only if I want to change a setting.

[% endif %]
[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata in the way that fits this installation:
   - Linux with systemd: `sudo systemctl restart netdata`
   - Linux without systemd, or FreeBSD: `sudo service netdata restart`
   - macOS with Homebrew: `brew services restart netdata`
   - macOS without Homebrew: `sudo launchctl stop com.github.netdata`, wait until `pgrep -x netdata` prints nothing (if it still prints something after three minutes, tell me and stop), then `sudo launchctl start com.github.netdata` and check that `pgrep -x netdata` prints a process id (if it does not, tell me)
   - Windows: `Restart-Service Netdata`
   - Container: restart the container that runs Netdata
[% else %]
There is nothing to configure. Check that Netdata is running on this machine.
[% endif %]

## Verify

[% if long_interval %]
[% set wait = 'Wait for two collection intervals: this collector collects every ' ~ long_interval ~ ' seconds, unless `' ~ file.name ~ '` sets another `update_every`. Then run' %]
[% elif adds_go_d_job %]
[% set wait = 'Wait a minute, or two collection intervals if `' ~ file.name ~ '` sets an `update_every` of more than 30 seconds, then run' %]
[% else %]
[% set wait = 'Wait a minute, then run' %]
[% endif %]
[% if adds_go_d_job %]
[[ wait ]] `curl -s 'http://localhost:19999/api/v1/allmetrics?format=json&filter=netdata.go_d_[[ chart_module ]]*_data_collection_status'` (in Windows PowerShell, use `curl.exe`) and find the chart of the job you added: `netdata.go_d_[[ chart_module ]]_<job>_data_collection_status`, where `<job>` is the job name from step 4 with spaces, dots and colons replaced by `_`, or `netdata.go_d_[[ chart_module ]]_data_collection_status` when the job is named `[[ chart_module ]]`. Ignore charts of other modules. It must show the job collecting successfully: `success` is 1 and `failed` is 0. If the chart is missing or failing, show me the recent Netdata log lines about it and stop.
[% elif contexts or chart_module or chart_plugin %]
[% if contexts %]
[% set charts = ('the context `' if contexts | length == 1 else 'the contexts `') ~ contexts | join('`, `') ~ '`' %]
[% elif chart_module %]
[% set charts = 'charts whose `module` is `' ~ chart_module ~ '`' %]
[% else %]
[% set charts = 'charts whose `plugin` is `' ~ chart_plugin ~ '`' %]
[% endif %]
[[ wait ]] `curl -s http://localhost:19999/api/v1/charts` (in Windows PowerShell, use `curl.exe`) and look for [[ charts ]]. If they are missing, show me the recent Netdata log lines about it and stop.[[ ' This shows only that the collector runs: ask me to confirm that I see ' ~ name ~ ' in Netdata.' if not contexts ]]
[% else %]
Ask me to open the Netdata dashboard and confirm that I see [[ name ]] there.
[% endif %]
