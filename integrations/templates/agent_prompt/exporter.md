[% if file %]
## Goal

Netdata exports its metrics to [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

The settings below belong in one connector section of the file, named `[<connector type>:<instance name>]`. Ask me for the instance name.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata: `sudo systemctl restart netdata`, `sudo service netdata restart` without systemd, `brew services restart netdata` with Homebrew, its launchd service on macOS without Homebrew, `Restart-Service Netdata` on Windows, or restart its container.

## Verify

Read the recent Netdata log lines about exporting. If there is an error, show it to me and stop. Otherwise, ask me to confirm that data arrives in [[ name ]].
[% endif %]
