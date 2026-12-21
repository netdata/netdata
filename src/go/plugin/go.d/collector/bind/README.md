# BIND 9

Monitor uptime, DNS traffic, response codes, recursion limits, socket failures and stale answers.
Track zone notifications, full and incremental transfer requests, and dynamic updates.
Compare upstream latency, quota events, DNSSEC validation and cache memory use across selected views.

Each poll reads one `/server` snapshot. Use the `transport` label for UDP and TCP, `ip_version` for IPv4 and IPv6,
and `direction` for sent and received notifications. BIND reports transport and IP version separately.

## Enable statistics

For a local Netdata Agent, add a restricted HTTP statistics channel to `named.conf`.

```text
statistics-channels {
    inet 127.0.0.1 port 8653 allow { 127.0.0.1; };
};
```

Check the configuration with `named-checkconf`, reload BIND and verify that
`curl -fsS http://127.0.0.1:8653/json/v1/server` returns statistics.

## Configure Netdata

Listener discovery creates a JSON job for `named` or `bind` on port 8653. For an XML-only server, a different
port or a remote server, add a job in `go.d/bind.conf`. Netdata appends `/server` to the URL.

```yaml
jobs:
  - name: branch
    url: http://192.0.2.1:8653/xml/v3
    permit_view: "internal external"
```

By default, `permit_view` is `"!_bind *"`. This includes the default view and skips BIND's internal view.
Use `"*"` for all views or `""` for server charts only. The filter leaves server totals unchanged.

See [the integration metadata](metadata.yaml) for all settings and charts.
