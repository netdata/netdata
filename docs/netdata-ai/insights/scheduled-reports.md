# Scheduled Reports

Run AI Insights reports and investigations on a recurring schedule. Each run is kept in **AI Insights** and emailed
to the people you choose. All schedules use the same **Schedule Report** dialog, delivery and
management.

## What you can schedule

| Type | How it runs | Default recurrence |
|---|---|---|
| Infrastructure Summary | On demand or on a schedule | Weekly |
| Anomaly Analysis | On demand or on a schedule | Weekly |
| Performance Optimization | On demand or on a schedule | Monthly |
| Capacity Planning | On demand or on a schedule | Monthly |
| Investigation (**New Investigation**) | On demand or on a schedule | Monthly |
| Alert Investigation | On demand, from an alert | - |
| Change Impact | On demand | - |

## Create a schedule

You open the **Schedule Report** dialog from a report form, from a completed report, or from the investigation form
(see [Scheduling an investigation](#scheduling-an-investigation)).

1. Open the **Troubleshoot** menu, then **AI Insights**.
2. Open the dialog:
   - **From a report form:** open the report type, set its options as every run should use them, and click
     **Schedule**, next to **Generate**. **Schedule** is available whenever **Generate** is.
   - **From a completed report:** click the clock icon **Schedule** in the report's toolbar (tooltip
     **Schedule report**). The schedule copies the report's settings. The icon appears on reports of a schedulable
     type that are not themselves scheduled runs.
3. In **Report name**, enter a name for the schedule. The field is required and starts empty.
4. In **Start date**, pick the date and time the schedule starts from, now or later.
5. In **Recurrence pattern**, choose how often the report runs. From a report form, it starts at the type's
   default recurrence. See [Recurrence](#recurrence).
6. Under **Email Notifications**, choose who receives each run in the **Add recipients** table. See
   [Recipients and delivery](#recipients-and-delivery).
7. Click **Schedule**. The message "You have successfully created a scheduled report." confirms it.

**Schedule** stays disabled until the schedule has a name and a recurring rule. While it is disabled, its tooltip
reads "Provide a name and a recurring rule in order to schedule".

<!-- SCREENSHOT: Schedule Report dialog with Report name, Start date, Recurrence pattern and Email Notifications -->

## Recurrence

**Recurrence pattern** offers **Daily**, **Weekly**, **Monthly**, a yearly option and **Custom...**. **Does not
repeat** clears the rule; a schedule is saved with one of the recurring choices.

**Custom...** sets the unit (day, week, month or year), when in the period the run happens ("on day" a given day, or
"on the" **First**, **Second**, **Third**, **Fourth** or **Last**), and when the schedule ends: **Never**, **On** a
date, or **After** a number of runs.

Times use your browser's UTC offset. The schedule's page shows the next run as "Report scheduled to be generated
at" followed by the time and its UTC offset. A schedule runs at each occurrence of its rule after it was created or
last saved. When an end date or run count is reached, no further runs are created.

Each run uses the settings stored with the schedule. Report types keep the options set on their form. Investigations
keep their checked prompt and their MCP Connections selection. A scheduled run can read the previous run's report, so it
can describe what changed since then. The first run has no previous report.

## Recipients and delivery

- From a report form, you are pre-selected as a recipient.
- Add more people in the **Add recipients** table. The dialog states: "Selected users will be emailed each time this
  report is generated."
- Recipients are users with read access to the room.
- Turning **Email Notifications** off clears the list. Runs are then kept in **AI Insights** without an email.
- A recipient who later loses read access to the room is skipped.

Email is the delivery channel. Every run is also kept in **AI Insights**. There the schedule is one entry, with its
runs nested under it and their count in brackets. The schedule's page lists the runs under **Reports**. Each run is
named with its date and time in UTC, followed by the schedule name.

## Manage your schedules

Open the schedule from **AI Insights**. Its page shows the status, **Repeats** followed by the rule in words, and,
while the schedule is enabled, the time of the next run. The status is one of:

- **ENABLED**: the schedule runs at each occurrence of its rule.
- **PAUSED**: a user paused it.
- **SYSTEM_DISABLED**: Netdata stopped it. This happens when the Space has no AI Investigations left (see the next
  section) or when the schedule's creator can no longer create reports in the room and the Space has no admin.

Actions:

- **Edit:** click the clock icon (tooltip **Schedule**). The same dialog opens with the schedule's settings. Change
  them and click **Update schedule**. The message "You have successfully updated scheduled report" confirms it.
- **Pause:** in the edit dialog, click **Pause schedule**. It is available while the schedule is enabled.
- **Resume:** open the edit dialog and save. Saving always re-enables a schedule. For a paused schedule the button
  reads **Schedule**.
- **Delete:** use the delete action in the schedule's toolbar. The dialog **Delete report?** warns "You are going to
  delete a report and this action cannot be reverted." Click **Yes, delete** to confirm. The schedule is removed from
  the list.

Admins, managers, members and troubleshooters can create, edit, pause and delete schedules. Every role, observers
included, can see schedules and their runs.

A run executes as the user who created the schedule, as long as that user can still create reports in the room.
Otherwise it executes as the first Space admin with access to the room.

## When the Space has no AI Investigations left

Creating a schedule requires AI Investigations available in the Space. When the Space runs out of them, every
enabled schedule in the Space changes to **SYSTEM_DISABLED**, and Space admins and billing members are notified.

When AI Investigations are added to the Space, every **SYSTEM_DISABLED** schedule is re-enabled automatically.
No action is needed on the schedules.

## Scheduling an investigation

An investigation uses the same **Schedule Report** dialog, recurrence, delivery and management as the report types.
In **AI Insights**, click **New Investigation**, type the prompt, and use the **Schedule** control inside the text
box. Sending the prompt then creates the schedule instead of a report, and Netdata checks the prompt at that moment,
asking clarifying questions if the request is unclear. The steps and prompt examples are on
[Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md).

With the [AI SRE](/docs/netdata-ai/ai-sre.md), investigations start automatically, without waiting for someone to
start them.

## Plans

AI Investigations are bought per investigation or as an annual bundle.
See [pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md)
- [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md)
- [Investigations](/docs/netdata-ai/investigations/index.md)
- [Infrastructure Summary](/docs/netdata-ai/insights/infrastructure-summary.md),
  [Anomaly Analysis](/docs/netdata-ai/insights/anomaly-analysis.md),
  [Performance Optimization](/docs/netdata-ai/insights/performance-optimization.md) and
  [Capacity Planning](/docs/netdata-ai/insights/capacity-planning.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
