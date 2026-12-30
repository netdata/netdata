[% if file %]
## Goal

Netdata discovers targets with [[ name ]] and creates collector jobs for them.

[% include 'agent_prompt/_before.md' %]
## Steps

The file has a `discoverer:` block and a `services:` block. Keep the stock `services:` rules unless I ask to change them. If the file says `disabled: yes`, change it to `disabled: no`, or Netdata ignores the file.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata in the way that fits this installation:
   - Linux with systemd: `sudo systemctl restart netdata`
   - Linux without systemd, or FreeBSD: `sudo service netdata restart`
   - macOS with Homebrew: `brew services restart netdata`
   - macOS without Homebrew: `sudo launchctl stop com.github.netdata`, wait until `http://localhost:19999` no longer answers, then `sudo launchctl start com.github.netdata`
   - Windows: `Restart-Service Netdata`
   - Container: restart the container that runs Netdata

## Verify

Wait a minute, then read the recent Netdata log lines about service discovery. There must be no discovery error. If there is one, show it to me and stop. Otherwise, ask me to confirm that the jobs I expect appear.
[% endif %]
