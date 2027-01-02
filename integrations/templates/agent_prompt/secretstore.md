[% if file %]
## Goal

Netdata can read secrets from [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

The settings below belong in one entry under `jobs:` in the file. Ask me for its name.

[% include 'agent_prompt/_config_steps.md' %]
5. Ask me, then restart Netdata in the way that fits this installation:
   - Linux with systemd: `sudo systemctl restart netdata`
   - Linux without systemd, or FreeBSD: `sudo service netdata restart`
   - macOS with Homebrew: `brew services restart netdata`
   - macOS without Homebrew: `sudo launchctl stop com.github.netdata`, wait until `pgrep -x netdata` prints nothing (if it still prints something after three minutes, tell me and stop), then `sudo launchctl start com.github.netdata` and check that `pgrep -x netdata` prints a process id (if it does not, tell me)
   - Windows: `Restart-Service Netdata`
   - Container: restart the container that runs Netdata

## Verify

Read the recent Netdata log. There must be no error or warning for this secretstore. If there is one, show it to me and stop. Otherwise, tell me that Netdata accepted these settings, and that this does not show that it can read a secret: only a collector job that uses this secretstore and collects data shows that.
[% endif %]
