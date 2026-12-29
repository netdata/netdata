[% if file %]
## Goal

Netdata can read secrets from [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

The settings below belong in one entry under `jobs:` in the file. Ask me for its name.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata: `sudo systemctl restart netdata`, `Restart-Service Netdata` on Windows, or restart its container.

## Verify

Read the recent Netdata log. There must be no error or warning for this secretstore. If there is one, show it to me and stop.
[% endif %]
