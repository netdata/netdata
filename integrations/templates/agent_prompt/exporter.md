[% if file %]
## Goal

Netdata exports its metrics to [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

The settings below belong in one connector section of the file, named `[<connector type>:<instance name>]`. Ask me for the instance name.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata in the way that fits this installation:
   - Linux with systemd: `sudo systemctl restart netdata`
   - Linux without systemd, or FreeBSD: `sudo service netdata restart`
   - macOS with Homebrew: `brew services restart netdata`
   - macOS without Homebrew: `sudo launchctl stop com.github.netdata`, wait until `pgrep -x netdata` prints nothing (if it still prints something after three minutes, tell me and stop), then `sudo launchctl start com.github.netdata` and check that `pgrep -x netdata` prints a process id (if it does not, tell me)
   - Windows: `Restart-Service Netdata`
   - Container: restart the container that runs Netdata

## Verify

Read the recent Netdata log lines about exporting. If there is an error, show it to me and stop. Otherwise, ask me to confirm that data arrives in [[ name ]].
[% endif %]
