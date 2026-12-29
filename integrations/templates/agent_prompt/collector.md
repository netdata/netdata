## Goal

Netdata on this machine collects [[ name ]] data.

[% include 'agent_prompt/_before.md' %]
## Steps

[% if file %]
[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata: `sudo systemctl restart netdata`, `Restart-Service Netdata` on Windows, or restart its container.
[% else %]
There is nothing to configure. Check that Netdata is running on this machine.
[% endif %]

## Verify

[% if adds_go_d_job and chart_module %]
Wait a minute, then run `curl -s 'http://localhost:19999/api/v1/allmetrics?format=json&filter=netdata.go_d_[[ chart_module ]]*_data_collection_status'` and find the chart of the job you added: `netdata.go_d_[[ chart_module ]]_<job>_data_collection_status`, where `<job>` is the job name from step 4 with spaces, dots and colons replaced by `_`, or `netdata.go_d_[[ chart_module ]]_data_collection_status` when the job is named `[[ chart_module ]]`. Ignore charts of other modules. It must show the job collecting successfully: `success` is 1 and `failed` is 0. If the chart is missing or failing, show me the recent Netdata log lines about it and stop.
[% else %]
[% if contexts %]
[% set charts = ('the context `' if contexts | length == 1 else 'the contexts `') ~ contexts | join('`, `') ~ '`' %]
[% elif chart_module %]
[% set charts = 'charts whose `module` is `' ~ chart_module ~ '`' %]
[% elif chart_plugin %]
[% set charts = 'charts whose `plugin` is `' ~ chart_plugin ~ '`' %]
[% else %]
[% set charts = 'charts for ' ~ name %]
[% endif %]
Wait a minute, then run `curl -s http://localhost:19999/api/v1/charts` and look for [[ charts ]]. If they are missing, show me the recent Netdata log lines about it and stop.
[% endif %]
