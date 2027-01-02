[% if file %]
## Goal

The Netdata Agent on this machine sends alert notifications through [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

[% include 'agent_prompt/_config_steps.md' %]

## Verify

Tell me that real test messages will be sent, through every notification method enabled for the `sysadmin` role, and ask me first. Then, as the `netdata` user (my own user with Homebrew), run `./alarm-notify.sh test` in `/usr/libexec/netdata/plugins.d/`, `/opt/netdata/usr/libexec/netdata/plugins.d/` (static install), `/usr/local/netdata/usr/libexec/netdata/plugins.d/` (macOS), `/usr/local/usr/libexec/netdata/plugins.d/` (FreeBSD) or, elsewhere, the plugins directory that `netdata -W buildinfo` shows. If it reports a failure, show me the output and stop. Otherwise, ask me to confirm that the messages arrived.
[% endif %]
