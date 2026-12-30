[% if file %]
## Goal

Netdata discovers targets with [[ name ]] and creates collector jobs for them.

[% include 'agent_prompt/_before.md' %]
## Steps

The file has a `discoverer:` block and a `services:` block. Keep the stock `services:` rules unless I ask to change them. If the file says `disabled: yes`, change it to `disabled: no`, or Netdata ignores the file.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata: `sudo systemctl restart netdata`, `sudo service netdata restart` without systemd, `brew services restart netdata` with Homebrew, its launchd service on macOS without Homebrew, `Restart-Service Netdata` on Windows, or restart its container.

## Verify

Wait a minute, then read the recent Netdata log lines about service discovery. There must be no discovery error. If there is one, show it to me and stop. Otherwise, ask me to confirm that the jobs I expect appear.
[% endif %]
