# Custom Investigations

An Investigation answers a question you write about your infrastructure and returns a report. This page covers the
form, how to write the description, what Netdata checks before it starts, and worked examples; for what an
Investigation is and when to use one, see [Investigations](/docs/netdata-ai/investigations/index.md).

## Open the form

1. Open the **Troubleshoot** menu, then **AI Insights**.
2. Click **New Investigation**, or the **Automated Troubleshooting & RCA** card.
3. The form opens under the heading **Start a New Investigation**.

The investigation covers the whole room you start it in.

<!-- SCREENSHOT: Start a New Investigation form with the text box, the example templates, MCP Connections and the
Schedule control -->

Admins, managers, members and troubleshooters can start investigations. Observers can read the reports.

## The form

The form has one input, the description, and the controls around it:

- **Description box.** Type your question and its context in your own words. The placeholder reads "Describe your
  investigation. Include context like when it started, what changed, impact, and what you've already tried...". The
  description holds up to 10,000 characters. Press Shift+Enter for a new line.
- **Example templates.** The form offers three groups of starting points: **Troubleshoot a problem** (for example
  "Find root cause of increased 5xx errors in API gateway"), **Analyze a change** (for example "How did the Redis
  upgrade affect cache performance?") and **Optimize performance** (for example "Identify underutilized nodes for cost
  optimization"). Click one to copy it into the box, then edit it with your own services, nodes and period.
- **Connected tools.** Under "Connected tools:" below the box, pick the MCP Connections this investigation uses, up to
  five. The investigation reads them, read-only, to see what changed. Setup is on
  [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md).
- **Schedule.** The **Schedule** control inside the box sets the investigation to run on a schedule. See
  [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md).
- **Send.** Press Enter or click the send button. With an empty box, the send button's tooltip reads "Please type
  something".

You can start several investigations at once, one per question.

## Write a good description

Netdata expands your description into the working instructions for the investigation, so the context you give
decides where it looks. Write it the way you would brief a teammate who is about to look into the problem. Include:

- **The period.** "Since yesterday 14:00" or "over the last 7 days". You set the time window in the description; when
  you leave it out, Netdata sets one of at least one hour.
- **The nodes or services.** Name the hosts, containers, services or databases involved. The investigation covers the
  whole room; the names tell it which part matters.
- **The symptom and its impact.** Error rates, latency, restarts, failed jobs, who is affected.
- **What changed.** Deployments, upgrades, configuration or traffic changes, with their times.
- **What you already tried.** Restarts, rollbacks, scaling, theories you ruled out.
- **The answer you want.** A root cause, a before-and-after comparison, a list of nodes, a recommendation.

Paste error messages, ticket text or deployment notes as they are; the description holds up to 10,000 characters.
[Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md) describes how the investigation uses the evidence.

## What Netdata checks before it starts

When you send the description, Netdata reviews it before the investigation runs:

- **Accepted.** Netdata accepts descriptions by default; a short description is enough to start.
- **Clarifying questions.** When Netdata needs more detail, it asks one to four questions before it starts. The form
  switches to answer mode with the placeholder "Type your answer", and the example templates hide. Each answer holds up
  to 1,000 characters.
- **Requests to run a change.** Investigations recommend changes; you apply them. Ask what to change, not to change it:
  "What should I change to stop the OOM kills?" runs, "Restart the pods" comes back with a reason. Requests unrelated
  to monitoring, personal or account requests, and requests for tutorials also come back with a reason.
- **Report name.** Netdata names the report from your description, in up to 35 characters.
- **Period.** When the description names no period, Netdata sets one, never shorter than one hour.

## Examples

Troubleshooting:

```text
Checkout latency on payments-api went from about 200 ms to over 2 s since yesterday around 14:00.
We deployed payments-api v2.14 yesterday at 13:40.
It runs on the k8s-prod nodes and calls postgres-main and redis-cache.
Customers see timeouts at payment; about 3% of orders fail.
We restarted the payments-api pods at 16:00; latency dropped for ten minutes, then came back.
Find the root cause and what to change.
```

Change analysis:

```text
We upgraded redis-cache from 7.0 to 7.2 two days ago at 10:00 and moved it to the cache-02 node.
Compare the 3 days before the upgrade with the time since.
Look at cache hit rate, memory, evictions, latency of the services that call it, and any new errors in their logs.
Did the upgrade or the move change anything, and should we roll back?
```

Optimization:

```text
Over the last 30 days, which nodes in this room ran below 20% CPU and 30% memory most of the time?
Which containers have memory limits far above what they use, and which hit their limits?
List the nodes we can consolidate and the limits to change, with the evidence for each.
```

## After you send it

The report appears in **AI Insights** in about two minutes, under the name Netdata gave it, and Netdata emails you when
it is ready. From the report, **Download** saves it as a PDF, **Share** emails it to members of the room, and **Add to
conversation** opens it in a conversation so you can ask about it. See [AI Insights](/docs/ml-ai/ai-insights.md).

## Related pages

- [Investigations](/docs/netdata-ai/investigations/index.md)
- [Scheduled Investigations](/docs/netdata-ai/investigations/scheduled-investigations.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
- [AI Insights](/docs/ml-ai/ai-insights.md)
- [Root Cause Analysis](/docs/ml-ai/root-cause-analysis.md)
