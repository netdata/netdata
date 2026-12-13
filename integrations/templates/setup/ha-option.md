`ha` shares this job with the other Netdata Agents of a high availability group: one Agent collects it at a time, and
another takes over when that Agent stops. Configure the same job on every Agent of the group. See
[High Availability Data Collection](/src/collectors/HIGH-AVAILABILITY.md#share-jobs).

| Key | Meaning |
|:----|:--------|
| `enabled` | `yes` shares the job; `no` keeps it on this Agent. |
| `name` | Optional. Jobs with the same `name` move between Agents together. Set it the same on every Agent. |
| `group` | Optional. The group to use when this Agent runs more than one. |

The Agents treat jobs as the same when they have the same identity. A job whose `vnode` option names a virtual node is
shared with that node: set `ha` on the virtual node instead. A job that creates its own node sets `ha` itself.
`name` sets the identity yourself. Otherwise:
