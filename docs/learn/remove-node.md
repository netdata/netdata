# Removing a node from your Netdata Cloud Space

You can remove a node from your Space in Netdata Cloud, but the process depends on the node's current state and requires different approaches for different scenarios.

## Understanding Node States

Before attempting to remove a node, it's important to understand what each status means:

* **Online** (Live): Node is actively connected and streaming data
* **Stale**: Node disconnected, but a Parent connected to Netdata Cloud has its historical data
* **Offline** (Unreachable): Node is disconnected and no longer has data available for querying

For a complete explanation of node states, state transitions, and when nodes move between states, see [Node States and Transitions](/docs/netdata-cloud/node-states-and-transitions.md).

<details>
<summary><strong>Why Can't I Delete Stale Nodes?</strong></summary><br/>

**Stale means this node is a Child that has stopped streaming to its Parent, but the Parent still retains its historical data.**

You can't delete a Stale node because the Parent is alive/connected to the Cloud and has data for the Stale node. The UI disables the "Delete" option to protect this historical data and maintain the parent-child relationship integrity.<br/>

This is why stale nodes show "Delete is disabled" - the system prevents deletion while the parent node still holds queryable metrics data for that child.<br/>
</details>

## Quick Decision Guide

**What type of node is it?**

```
🔴 Standalone node (connects directly to Cloud) → Removing Standalone Nodes
🟡 Child node (streams through a Parent Agent) → Removing Child Nodes
```

**Then, what's the node status?**

```
📴 Node shows "Offline" → Use the UI removal method
🟡 Node shows "Stale" → Use the CLI method
```

:::note

Deleting a node from the Space requires the **Admin** role; removing it from a room only requires **Manager** or **Admin**, or **Organizer** in that room. The CLI method requires a system with Netdata Agent installed.

:::

## Singular or Standalone Nodes

These are nodes that connect directly to Netdata Cloud without streaming through a Parent Agent.

<details>
<summary><strong>Removing Offline Standalone Nodes (UI Method)</strong></summary><br/>

**When to use**: Your standalone node shows as **Offline** status in Netdata Cloud.

:::note

Stale status does not apply to standalone nodes — stale specifically means a child node stopped streaming to its parent.

:::

**Steps**:

1. Stop the Netdata Agent on the node you want to remove.
2. In Netdata Cloud, go to **Space Settings > Nodes** (click the ⚙️ cog icon below the spaces list).
3. Locate the offline node in the list
4. Select the trash icon to remove it

:::note

The trash icon here performs the **Delete** action, which removes the node from the Space entirely and requires the **Admin** role. This is different from the **Remove** action shown in room views, which only removes a node from that specific room. Remove is unavailable in the default "All Nodes" room — shown disabled or replaced with a different delete option depending on the view — but works normally in other rooms.

:::

</details>

## Child Nodes

These are nodes that stream metrics through a Parent Agent. When a child node stops streaming to its parent, it becomes **Stale**.

<details>
<summary><strong>Removing Stale Child Nodes (CLI Method)</strong></summary><br/>

**When to use**: Your child node shows as **Stale** status and UI shows "Delete is disabled".

**Step 1: Get the Node Identifier**

1. In Netdata Cloud, navigate to the stale node
2. Click the **node information (i)** button
3. Click **"View node info in JSON"**
4. Copy the identifier from the JSON data (node_id, machine_guid, or hostname)

**Step 2: Remove the Stale Node**
Run this command on the **Parent Agent** that holds the stale child's data:

```bash
netdatacli remove-stale-node <identifier>
```

Replace `<identifier>` with one of:

* `node_id` - The node's unique identifier
* `machine_guid` - The machine GUID from the node info
* `hostname` - The node's hostname

:::important

This command must be run on the **Parent Agent** that holds the node's metrics data, not on any arbitrary machine with Netdata Agent installed.

:::

:::note

If a node is represented by multiple Parent Agents in an HA setup, this command must be executed on **each** Parent Agent.

:::

**What happens next**: The node is marked as ephemeral and disconnected. On the **Parent Agent**, the node is removed from queries and disappears from the dashboard immediately. On **Netdata Cloud**, the node transitions to Offline — but because it is ephemeral, Cloud deletes it immediately rather than waiting for the standard Offline cleanup window, so it typically disappears from the Cloud dashboard within 1-2 minutes as Cloud processes the update and the UI refreshes. See [Node States and Transitions](/docs/netdata-cloud/node-states-and-transitions.md) for details on node states and cleanup timing.

</details>

<details>
<summary><strong>Removing All Child Nodes from a Parent</strong></summary><br/>

**When to use**: You need to remove all stale child nodes from a Parent Agent at once.

```bash
# Remove ALL stale child nodes from this Parent (use with extreme caution)
netdatacli remove-stale-node ALL_NODES
```

:::caution

This command affects all disconnected child nodes on the Parent Agent where it is run. Use with caution in production environments.

:::

</details>

## Prevention and Best Practices

### Auto-scaling/Spot Instances

For environments with auto-scaling cloud instances or spot instances that get terminated frequently, consider configuring nodes as ephemeral:

```ini
# In netdata.conf
[global]
is ephemeral node = yes
```

:::tip

For nodes that are part of streaming configurations, see [Nodes Ephemerality](/docs/nodes-ephemerality.md) for more advanced configuration options.

:::

### Prevent Automatic Reconnection

To prevent removed nodes from reappearing:

* [Stop the Netdata Agent](/docs/netdata-agent/start-stop-restart.md) on the node
* Remove or clear any existing `claim.conf` file
* Clear related environment variables on the node

To remove Netdata from the node entirely instead, see [Uninstall Netdata](/packaging/installer/UNINSTALL.md).

## Troubleshooting

**"Remove option is disabled" (or "node removal is not allowed in this room")**: The room-scoped **Remove** action is unavailable in the default "All Nodes" room by design — some views show it disabled, others replace it with a different delete option — but it works normally in other rooms. This is not the Stale-node "Delete is disabled" case described below. To remove an Offline node from the Space entirely, use **Delete** in Space Settings > Nodes instead. See the note under **Removing Offline Standalone Nodes (UI Method)** above for the Remove vs. Delete distinction.

**"Delete is disabled"**: The node is Stale, not Offline. Use the CLI approach for child nodes.

**"Command not found"**: Ensure you're running `netdatacli` on a system with Netdata Agent installed.

**"Permission denied"**: Deleting a node from the Space requires the **Admin** role; removing a node from a room requires **Manager** or **Admin**, or **Organizer** in that room.

**"Node '\<name>' (machine guid: \<guid>) is our localhost - not changing it"**: The machine GUID you provided belongs to the agent where you are running `netdatacli`—in this procedure, that should be the Parent Agent—not the stale child node you want to remove. This usually happens when you accidentally copy the Parent's own machine GUID instead of the stale child's. Verify you are using the correct machine GUID by checking the stale child's node info in Netdata Cloud — the GUID must belong to the disconnected child, not the Parent Agent you are logged into.

**Node reappears after removal**: The agent may still be running and configured to reconnect. Stop the agent and clear claim configuration.

## Node Decommissioning

You can mark nodes as pending for decommissioning to avoid getting notifications about them. This action can also be performed in bulk, and it can be undone if needed.

**Steps**:

1. In Netdata Cloud, go to **Space Settings > Nodes** (click the ⚙️ cog icon below the spaces list)
2. Multi-Select the nodes for which you want to toggle commissioning status or act on each node separately (⏻ / ↪)
3. In the dialog that appears, click **Yes, continue** to verify the action

## Additional Resources

For a complete reference on node states and transitions, see [Node States and Transitions](/docs/netdata-cloud/node-states-and-transitions.md).

For more advanced configuration options with streaming setups, see [Nodes Ephemerality](/docs/nodes-ephemerality.md).

To avoid removal issues when cloning VMs, see [VM Templates](/docs/learn/vm-templates.md) for proper identity cleanup.

To understand how node identity affects removal and cleanup, see [Node Identities](/docs/learn/node-identities.md).
