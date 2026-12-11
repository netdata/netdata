# Conversations

Conversations let you ask Netdata AI questions about your infrastructure in a chat panel inside Netdata Cloud. It
answers from the metrics, alerts, logs and live state of the nodes in your room, and you follow up until you have what
you need. Every conversation is saved, so you can come back to it, download it or start a report from it.

## Start a conversation

Click **Ask Netdata AI** in the top bar, or press Ctrl+I, or Cmd+I on a Mac. The same shortcut minimizes the panel when
it is open. Esc inside the panel also minimizes it.

Type your question and press **Enter** to send; **Shift+Enter** adds a new line. The suggested prompts fill the input
box for you to edit and send.

You can also start from a chart, an alert, a report or the Anomalies tab. Each of these opens the panel with that
item already in the conversation:

- Charts: **Add to conversation** in the chart header, or **Add to AI conversation** in the chart menu. The chart
  goes in with its highlighted time range, if you set one.
- Alerts: the row action **Add to conversation with AI** in the alerts table.
- Reports: **Add to conversation** in the report toolbar. Select text in a report and choose
  **Start a conversation** to ask about that passage.
- [Anomalies tab](/docs/ml-ai/anomaly-advisor.md): **Ask AI** opens **New Chat** with a prepared message carrying the
  anomaly evidence of the selected window.
- A highlighted time range on a chart: **AI Analysis** opens **New Chat** with a prepared message carrying the anomaly
  evidence of that time range.

The panel docks on the right side of the page and you can resize it. Use **Expand** for a large overlay and
**Collapse** to dock it again. **Minimize** shrinks the panel to a thin rail labelled **Open Netdata AI**.
**Close** closes the panel and resets the active conversation; your conversations stay in the **Chats** tab.

The room badge, a pill with the room name, shows the room the chat takes its data from: the room you are in, or the
Space's default room.

<!-- SCREENSHOT: the Netdata AI panel docked on the right, with the New Chat tab, the room badge, an attached chart
subject and the + menu open -->

## Give it a subject

A subject points Netdata AI at exactly what you want to discuss. Click **+** next to the input box and pick one:

- **Alert**: pick alerts of the room, with search, and click **Import alerts**.
- **Report**: pick reports from the AI Insights list and click **Import reports**.
- **Chart**: pick nodes with **Select Nodes**, then charts from the category tree, and click **Import charts**.

A conversation holds up to 5 subjects in total, across alerts, reports and charts. Attached subjects show as badges
above the input box. To remove one, use **Remove subject**, then **Delete Subject**.

The **Context** badge holds what is on your screen: the page, selected nodes, filters, time range and page-specific
data. It is sent with your message. Click it to inspect the data and **Copy JSON**.

## What it reads

- The nodes of the room.
- Metrics: search, metadata and time series, with the anomaly rate of every point.
- Alerts and their transitions.
- Logs: systemd journal and Windows event logs.
- Live node state: mount points, block devices, network interfaces, containers and VMs, systemd services, sensors,
  IPMI sensors and processes.
- Your Space's [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md) and the Netdata documentation.
- The subjects you attached, the screen context, the room and Space names, the current date and your timezone.
- The tools of your [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md), read-only.

Under the input box, **Connected tools:** opens your MCP connections; switch each one on or off for this
conversation, up to 5 at a time.

Every tool it uses on your nodes is read-only. When you tell it something worth keeping about your
infrastructure, it saves it to the Space's knowledge, and later conversations, investigations and reports use it.

## What it answers with

- Text, streamed as it works. If the connection drops, the answer keeps being generated in the background.
- Charts drawn from the data it queried: time-series, bar and bubble charts.
- Live Netdata charts, with **Open in metrics** to continue on the dashboard.
- systemd journal and Windows event log views.
- The tools it called, each with its **Input** and **Result**, and its reasoning in a collapsible **Thinking** block.

Each message has **Copy message**, **Edit message**, **Read aloud** and, on the last answer, **Regenerate response**.
Editing a message asks "Edit message?"; **Edit and send** replaces its answer and removes the messages after it. Stop a
running answer with **Stop conversation**. Rate an answer with **Good response** or **Bad response**.

## From a conversation to a report

A conversation answers as it goes. A report takes about two minutes, is kept in
[AI Insights](/docs/ml-ai/ai-insights.md) and is sent to you by email.

Turn on **Generate report** in the **+** menu. The panel shows **Report mode**. Ask for the report you want: Netdata AI
asks clarifying questions first, then starts an [Investigation](/docs/netdata-ai/investigations/index.md) in the same
Space and room, with your access. Report mode turns itself off once the report starts.

## Your conversations

The **Chats** tab lists your conversations under **Your chats**, grouped by date. Search them by title with
**Search conversations**. Netdata AI titles each conversation for you. **New Chat** starts a fresh one. Your
conversations are visible only to you, and the list shows the ones in the chat's room.

- **Rename conversation**: from the pencil in the list or the **Conversation actions** menu; up to 60
  characters.
- **Copy conversation**: copies the whole conversation to the clipboard.
- **Download conversation**: saves it as a Markdown file named after its title.
- **Reload conversation**: loads the conversation again from Netdata Cloud.
- **Delete conversation**: asks "Delete item?"; **Yes, delete** removes it for good.

## Who can use it

Admins, managers, members and troubleshooters can start conversations, attach subjects, rename and delete. Observers
see "You don't have permission to use Netdata AI".

## Cost

AI conversations are included in the Business plan for every user, subject to fair use. See
[pricing](https://www.netdata.cloud/pricing/).

## Related pages

- [AI Insights](/docs/ml-ai/ai-insights.md)
- [Investigations](/docs/netdata-ai/investigations/index.md)
- [Infrastructure Knowledge](/docs/netdata-ai/infrastructure-knowledge.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
- [Anomalies tab](/docs/ml-ai/anomaly-advisor.md)
