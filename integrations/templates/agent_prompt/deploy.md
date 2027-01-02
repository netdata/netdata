## Goal

Netdata is installed and running on [[ name ]].

## Steps

Show me the command or configuration below, ask me to confirm, then apply it.

```
{% install_command %}
```

## Verify

Wait a minute, then run `curl -s http://localhost:19999/api/v1/info` where Netdata was installed. It must return JSON with the Netdata `version`. If it does not, show me the output and stop.
