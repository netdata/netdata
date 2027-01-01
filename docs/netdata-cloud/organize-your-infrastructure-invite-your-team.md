# Spaces and Rooms

This guide explains how you can effectively organize your nodes and teams using Netdata Cloud.

## Overview

You can organize your monitoring with two primary concepts that work together.

**Spaces** serve as your primary collaboration environment where you organize team members and manage access levels, connect nodes for monitoring, and create a unified monitoring environment.

**Rooms** function as organizational units within Spaces that provide dashboards across their nodes, real-time metrics visualization, focused monitoring views, and flexible node grouping.

**Key Relationship:** Each node can only belong to **one** Space, but you can assign a node to **multiple** Rooms within that Space.

## Getting Started

### Create Your Space

1. Use the left-most sidebar to switch between Spaces
2. Click the plus (**+**) icon to create a new Space

:::tip

You can create multiple Spaces, but we recommend using a single Space for most use cases. All team members in a Space can access its monitoring data based on their assigned roles.

:::

### Set Up Team Access

You control what each team member can do in a Space by assigning them a **role**. The **Admin** role has full control over the Space, including users, nodes, rooms, and billing. To make someone an Admin, you must already be an Admin yourself — only current Admins can assign the Admin role to others. For the full list of roles and what each one permits, see the [role-based access model](/docs/netdata-cloud/authentication-and-authorization/role-based-access-model.md).

#### Invite a new user and make them an Admin

1. In the Space's sidebar, click **Invite Users**.
2. Enter the invitee's email address.
3. Select **Admin** as the role for the invitation.
4. Send the invitation. The invitee becomes an Admin when they accept and join the Space.

#### Change an existing member's role to Admin

1. Click **Space Settings** (⚙️) on the left sidebar below the spaces list.
2. Open the **User Management** tab.
3. Find the member and change their role to **Admin**.

Role changes take effect immediately — the member gains the new permissions right away, with no reload or restart needed.

:::tip

**Best Practices for Team Access:** Invite all relevant team members (SRE, DevOps, ITOps) and configure role-based access control. Maintain clear permission hierarchies and conduct regular access reviews and updates.

:::

### Create Your First Room

1. Access Rooms through the Space's sidebar
2. Click the green plus (**+**) icon next to "Rooms" to create new Rooms

   <img src="https://github.com/user-attachments/assets/16958ba8-53ac-4e78-a51f-7ea328e97f31" height="400px" alt="Individual Space sidebar"/>

:::info

All nodes automatically appear in the "All nodes" Room. Each Room has independent dashboards and monitoring tools.

:::

## Organize Your Nodes

### Room Organization Strategies

| Strategy                              | Use Case                                                                                    | Examples                                                                                                                                                                                                                        |
|---------------------------------------|---------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| **Service-Based Organization**        | Group nodes by **specific services**, **purpose**, **location**, or **infrastructure type** | **Nginx**, **MySQL**, **Pulsar**, **webserver**, **database**, **application**, **physical location**, **bare metal**, **containers**, **cloud provider**                                                                       |
| **End-to-End Application Monitoring** | Create Rooms for **complete application stacks** and **service dependencies**               | **Complete SaaS product stacks**, **internal service dependencies**, **full application ecosystems** including **Kubernetes clusters**, **Docker containers**, **Proxies**, **Databases**, **Web servers**, **Message brokers** |
| **Incident Response**                 | Create dedicated Rooms for **troubleshooting** and **problem resolution**                   | **Active incident investigation**, **problem diagnosis**, **performance troubleshooting**, **root cause analysis**                                                                                                              |

## Manage Your Setup

### Space Configuration

1. Select your Space
2. Click **Space Settings** (⚙️) on the left sidebar below the spaces list
3. Access settings for room management, node configuration, integration setup, and general Space settings

### Room Configuration

1. Click the ⚙️ next to the Room name
2. Manage room access, node grouping, dashboard settings, and monitoring configurations

### Move or Add Nodes to a Room

Each node belongs to one Space but can be a member of **multiple Rooms** within that Space, so "moving" a node between Rooms means adding it to the destination Room and, optionally, removing it from the source Room.

**Steps to add existing nodes to a Room:**

1. Open the destination Room.
2. Click the ⚙️ next to the Room name to open **Room settings**.
3. Select the **Nodes** tab.
4. Add the existing nodes from the Space to this Room.

To move a node out of a Room, remove it from that Room's **Nodes** tab. A node's membership in one Room is independent of its membership in any other Room, so removing it from the source Room does not affect the destination Room.

Only **Admins**, **Managers**, and **Organizers** can add existing nodes to a Room and remove nodes from a Room. Organizers can do so in the Rooms they belong to. See the [Room Management table in the RBAC reference](/docs/netdata-cloud/authentication-and-authorization/role-based-access-model.md) for the full permissions matrix.

A node's Room membership can be **STATIC** (added manually), **RULE** (added automatically by label-based rules), or both. For automated assignment based on host labels instead of manual moves, see [Node Rule-Based Room Assignment](/docs/netdata-cloud/node-rule-based-room-assignment.md).

### Leaving a Room

Any user with Room access — **Admin**, **Manager**, **Organizer**, **Troubleshooter**, or **Observer** — can leave a Room. **Billing** users do not have Room access and cannot leave a Room.

Leaving a Room removes your access to that Room's nodes, dashboards, metrics, and functions. It does not delete the Room or affect other members.

Rejoining a Room depends on your role:

- **Admins** and **Managers** can rejoin any Room at any time on their own.
- **Organizers**, **Troubleshooters**, and **Observers** cannot rejoin on their own and must be re-added to the Room by an Admin, a Manager, or an Organizer who belongs to that Room.

For the full permission breakdown, see the [Room Management table in the RBAC reference](/docs/netdata-cloud/authentication-and-authorization/role-based-access-model.md).

### Delete a Room

Only **Admins**, **Managers**, and **Organizers** can delete a Room. Organizers can delete the Rooms they belong to. See the [Room Management table in the RBAC reference](/docs/netdata-cloud/authentication-and-authorization/role-based-access-model.md) for the full permissions matrix.

:::warning

Deleting a Room is permanent and cannot be undone. The Room and its dashboards are removed.

:::

The nodes in a deleted Room are not deleted — they remain available in the "All nodes" Room and any other Rooms they belong to within the Space.

**Steps to delete a Room:**

1. Click the ⚙️ next to the Room name to open the Room's settings.
2. Click **Delete Room**.

### Delete a Space

Only users with the **Admin** role can delete a Space. See the [role-based access model](/docs/netdata-cloud/authentication-and-authorization/role-based-access-model.md) for full permission details.

:::warning

Deleting a Space is permanent and cannot be undone. You cannot delete the only Space on your account — each account must have at least one Space.

:::

**Steps to delete a Space:**

1. Navigate to **Space Settings** (⚙️) on the left sidebar below the spaces list.
2. Select the **Info** tab.
3. Click **Delete Space**.
