# Netdata Access Control and Feature Availability

This document explains the access control policies that govern feature availability in Netdata, and how these change based on your authentication and subscription status.

## Overview

Netdata implements a layered access control system to protect sensitive information while keeping core monitoring capabilities freely available. The system distinguishes between three access levels:

| Access Level                | Description                                                                                             |
|-----------------------------|---------------------------------------------------------------------------------------------------------|
| **Anonymous**               | Using the Netdata dashboard without signing in                                                          |
| **Netdata Cloud Community** | Signed in to Netdata Cloud (free tier)                                                                  |
| **Netdata Cloud paid plan** | Signed in with a paid plan (Homelab, Business, or Enterprise On-Premise) or an active Business trial    |

## Why Access Controls Exist

Netdata functions can expose sensitive system information:

- **Process details** reveal running applications, command-line arguments (which may contain passwords or tokens), and resource consumption patterns
- **Network connections** expose active services, connected clients, and internal network topology
- **System logs** may contain application errors, security events, and debugging information with sensitive context
- **Database queries** can reveal query patterns, table structures, and potentially sensitive data in error messages

Without authentication, anyone who can reach the Netdata dashboard could access this information. The access control system ensures that sensitive data is only available to authenticated users who belong to the same Netdata Cloud Space as the monitored nodes.

## Feature Availability by Access Level

### Metrics and Visualization

| Feature                            |  Anonymous  | Community  |   Paid    |
|------------------------------------|:-----------:|:----------:|:---------:|
| Real-time metrics (all collectors) |      ✓      |     ✓      |     ✓     |
| Historical data and retention      |      ✓      |     ✓      |     ✓     |
| Charts and dashboards              |      ✓      |     ✓      |     ✓     |
| Anomaly detection (ML)             |      ✓      |     ✓      |     ✓     |
| Alert notifications                |      ✓      |     ✓      |     ✓     |
| Nodes in one multi-node dashboard  |   5 nodes   |  5 nodes   | No limit  |
| Custom dashboards                  | 1 per agent | 1 per room | No limit  |

### Functions (Live Tab)

Functions provide on-demand, detailed information beyond standard metrics.

| Function                | Description                                 | Anonymous | Community | Paid |
|-------------------------|---------------------------------------------|:---------:|:---------:|:----:|
| **Block Devices**       | Disk I/O activity                           |     ✓     |     ✓     |  ✓   |
| **Containers/VMs**      | Container and VM resource usage             |     ✓     |     ✓     |  ✓   |
| **IPMI Sensors**        | Hardware sensor readings                    |     ✓     |     ✓     |  ✓   |
| **Mount Points**        | Disk usage per mount                        |     ✓     |     ✓     |  ✓   |
| **Network Interfaces**  | Interface traffic and status                |     ✓     |     ✓     |  ✓   |
| **Systemd Services**    | Service resource usage                      |     ✓     |     ✓     |  ✓   |
| **Processes**           | Running processes, command lines, resources |     ✗     |     ✓     |  ✓   |
| **Network Connections** | Active TCP/UDP connections                  |     ✗     |     ✓     |  ✓   |
| **Systemd Journal**     | System and application logs                 |     ✗     |     ✓     |  ✓   |
| **Windows Events**      | Windows event logs                          |     ✗     |     ✓     |  ✓   |
| **BMC Event Logs**      | IPMI SEL and Redfish log services           |     ✗     |     ✓     |  ✓   |
| **Systemd Units**       | Unit status and configuration               |     ✗     |     ✓     |  ✓   |
| **Database Queries**    | Top queries, deadlocks, errors              |     ✗     |     ✓     |  ✓   |
| **Streaming Status**    | Netdata streaming topology                  |     ✗     |     ✓     |  ✓   |
| **API Call Tracing**    | Netdata API request tracing                 |     ✗     |     ✓     |  ✓   |
| **Network Flows**       | NetFlow, IPFIX and sFlow traffic analysis   |     ✗     |     ✗     |  ✓   |
| **Traces**              | OpenTelemetry traces stored on the Agent    |     ✗     |     ✗     |  ✓   |
| **OpenTelemetry Logs**  | OpenTelemetry logs stored on the Agent      |     ✗     |     ✗     |  ✓   |
| **SNMP Traps**          | SNMP trap logs received by the Agent        |     ✗     |     ✗     |  ✓   |
| **Topology Maps**       | SNMP, app dependencies, vSphere, Cato       |     ✗     |     ✗     |  ✓   |
| **RUM**                 | Real User Monitoring: sessions and errors   |     ✗     |     ✗     |  ✓   |
| **Browser Tests**       | Synthetic Playwright journeys, Lighthouse   |     ✗     |     ✗     |  ✓   |
| **DEM History Status**  | Retained RUM and browser-test history status |     ✗     |     ✗     |  ✓   |

### Configuration and Management

| Feature                            | Anonymous | Community | Paid |
|------------------------------------|:---------:|:---------:|:----:|
| View agent configuration           |     ✗     |     ✓     |  ✓   |
| Dynamic Configuration (collectors) |     ✗     | View only |  ✓   |
| Dynamic Configuration (alerts)     |     ✗     | View only |  ✓   |
| Alert silencing rules              |     ✗     |     ✗     |  ✓   |
| Notification configuration         |     ✗     |     ✗     |  ✓   |

### AI-Powered Features

| Feature                         | Anonymous | Community | Paid |
|---------------------------------|:---------:|:---------:|:----:|
| Alert explanations              |     ✗     |     ✗     |  ✓   |
| Alert configuration suggestions |     ✗     |     ✗     |  ✓   |
| AI-powered insights             |     ✗     |     ✗     |  ✓   |

### Organization Features

| Feature                          | Anonymous | Community | Paid |
|----------------------------------|:---------:|:---------:|:----:|
| Role-based access control (RBAC) |    N/A    |     ✗     |  ✓   |
| Single Sign-On (SSO)             |    N/A    |     ✗     |  ✓   |
| Team management                  |    N/A    |  Limited  | Full |

## MCP (Model Context Protocol)

Netdata provides MCP in two ways:

- **Netdata Cloud MCP** at `app.netdata.cloud/api/v1/mcp` — access to all your nodes (requires a Paid plan)
- **Agent/Parent MCP** — available directly at Netdata Agents and Parents, free and open-source

When accessing Netdata via Agent/Parent MCP:

- **Without Cloud connection**: MCP can access public functions and metrics, but sensitive functions follow the same restrictions as the dashboard
- **With Cloud connection**: MCP inherits the user's Cloud permissions, enabling access to sensitive functions for authenticated users
- **With `[web].bearer token protection = yes`**: local MCP requires the local MCP API key on all transports (HTTP, SSE, WebSocket); anonymous MCP requests are rejected
- **Network ACL**: local MCP exposure is controlled by `[web].allow mcp from` (in addition to the global `[web].allow connections from`)

For MCP setup and configuration, see the [MCP documentation](/docs/netdata-ai/mcp/README.md).

## How to Enable Features

### Enable Sensitive Functions

1. **Sign in to Netdata Cloud** at [app.netdata.cloud](https://app.netdata.cloud)
2. **Connect your nodes** to your Netdata Cloud Space
3. **Access the dashboard** through Netdata Cloud

Once signed in, you'll have access to the sensitive functions (processes, logs, network connections, etc.) on nodes within your Space. Network Flows, Traces, OpenTelemetry Logs, SNMP Traps, topology maps (SNMP, application dependencies, vSphere and Cato Networks), Real User Monitoring, Synthetic Browser Tests and DEM History Status require a signed-in member of the node's Space with permission to view sensitive data, on a paid plan or an active trial.

Collection and storage remain available on every plan, according to the configured outputs; only viewing through these Functions is plan-gated. SNMP traps need journal output for local storage and the `snmp:traps` view. System logs, BMC event logs and the streaming topology need a signed-in member of the node's Space with sensitive-data permission, on every plan; SNMP device metrics and API, uptime and other checks are metrics, available on every plan.

### Enable Dynamic Configuration

On the Community plan, you can list and view configurations in Netdata Cloud. Changing them with Dynamic Configuration requires a paid plan:

1. **Sign in to Netdata Cloud**
2. **Upgrade to a paid plan** from the billing settings
3. **Access Dynamic Configuration** from the settings menu on any connected node

### Increase Node Limits

The 5-node limit counts the nodes that one dashboard shows. It applies to both **Anonymous** and **Community** users, on the dashboards that show several nodes: Netdata Cloud, and the local dashboard of a Parent showing its Children. It does not limit how many Agents you run: a standalone Agent's dashboard shows that one node, so you can run any number of standalone Agents, each with its own dashboard, free and without signing in.

To see more than 5 nodes in one dashboard, you can:

1. **Upgrade to a paid plan** to remove the node limit
2. **Select preferred nodes** to choose which 5 nodes stay accessible

This limit is a **plan entitlement**, not a streaming or connection limit. You can stream any number of nodes to a parent and chain parents across multiple levels — both are fully supported, and every node continues collecting and storing its data regardless of this limit. On a dashboard that shows more nodes than your limit, a node outside your preferred nodes shows as **Locked**: every per-node feature — its single-node dashboard, Functions, Configuration, silencing rules, Anomaly Advisor, and alert details — becomes inaccessible, and it is excluded from the combined Metrics tab, until you either select it as one of your preferred nodes or upgrade to a paid plan.

The local dashboard of a Parent gets the limit of your plan from Netdata Cloud. When the Parent is not connected to Netdata Cloud, or Netdata Cloud cannot be reached, its local dashboard applies the 5-node limit to the nodes it shows.

```mermaid
flowchart LR
    subgraph S["Streaming — no node limit"]
        C1["Child 1"] --> P["Parent"]
        CN["Child 2..N"] --> P
    end
    P --> D["Dashboards: Netdata Cloud and local<br/>(single-node & Metrics tab)"]
    D --> Q{"Node in your<br/>5-node quota?"}
    Q -->|Yes| V["Dashboard & per-node<br/>features accessible"]
    Q -->|No| L["Locked — select as preferred<br/>node or upgrade plan"]
    classDef parent fill:#f3e8ff,stroke:#9b59b6,stroke-width:2px
    classDef dash fill:#e8f4f8,stroke:#2196F3,stroke-width:2px
    classDef locked fill:#fdecea,stroke:#e74c3c,stroke-width:2px
    class P parent
    class D,V dash
    class L locked
```

:::note

Netdata Cloud and each Agent keep separate preferred-node lists. Netdata Cloud stores one per Space (**Space Settings > Nodes**). An Agent or Parent stores its own in its settings, and you select it on that Agent's local dashboard (`http://<agent-ip>:19999`). Which nodes appear in the local dashboard's multi-node views is still determined by the Agent's streaming configuration.

:::

## Summary

| What You Get              | Anonymous   | Community     | Paid        |
|---------------------------|-------------|---------------|-------------|
| **Metrics & Charts**      | Full access | Full access   | Full access |
| **Anomaly Detection**     | Full access | Full access   | Full access |
| **Alert Notifications**   | Full access | Full access   | Full access |
| **Public Functions**      | Full access | Full access   | Full access |
| **Sensitive Functions**   | Blocked     | Full access   | Full access |
| **Network Flows, Traces, OpenTelemetry Logs, SNMP Traps, Topology Maps, RUM, Browser Tests, DEM History Status** | Blocked     | Blocked       | Full access |
| **AI Features**           | Blocked     | Not available | Full access |
| **Dynamic Configuration** | Blocked     | View only     | Full access |
| **Nodes per Multi-Node Dashboard** | 5 nodes | 5 nodes | No limit |
| **Custom Dashboards**     | 1 per agent | 1 per room    | No limit    |
| **RBAC & SSO**            | N/A         | Not available | Full access |

Netdata's access control model ensures that sensitive system information is protected while keeping powerful monitoring capabilities freely available. Sign in to Netdata Cloud to unlock sensitive functions, or use a paid plan or an active trial for Network Flows, Traces, OpenTelemetry Logs, SNMP traps, topology maps, Real User Monitoring, synthetic browser tests and DEM history status. A paid plan also provides full configuration control and no node limit.
