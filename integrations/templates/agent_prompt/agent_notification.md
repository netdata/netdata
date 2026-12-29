[% if file %]
## Goal

The Netdata Agent on this machine sends alert notifications through [[ name ]].

[% include 'agent_prompt/_before.md' %]
## Steps

[% include 'agent_prompt/_config_steps.md' %]

## Verify

Tell me that real test messages will be sent, through every notification method enabled for the `sysadmin` role, and ask me first. Then, as the `netdata` user, run `alarm-notify.sh test` from `/usr/libexec/netdata/plugins.d/` or `/opt/netdata/usr/libexec/netdata/plugins.d/`. If it reports a failure, show me the output and stop. Otherwise, ask me to confirm that the messages arrived.
[% endif %]
