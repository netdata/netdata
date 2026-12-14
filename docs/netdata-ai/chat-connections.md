# Chat Connections

Connect a Netdata Cloud Space to Slack so your team can ask Netdata AI about the nodes in a Room and follow up in the same Slack thread. You can also ask questions directly in Netdata Cloud through [Conversations](/docs/netdata-ai/conversations.md).

## Connect Slack to a Space

Each Space can connect to one Slack workspace, and each workspace can connect to one Space. Choose an individual workspace, even if your Slack organization has several.

You need permission to manage Netdata AI in the Space and to install apps in the Slack workspace. If your workspace requires approval, ask a Slack administrator to approve the app.

1. In Netdata Cloud, select the Space and open **Settings → AI → Chat Connections**.
2. Select **Slack**. If you see a list of existing connections, select **Add connection** first when available.
3. In **Add Slack**, select **Add to Slack**.
4. Check the workspace in Slack, review the requested permissions, and approve the installation. Stay signed in to the same Netdata Cloud account throughout setup.
5. Back in **Chat Connections**, check that Slack shows **Connected**. The list shows the connection status without the workspace name.

## Ask Netdata AI in Slack

Each person asking a question needs a Netdata Cloud account with the same email address they use in Slack and permission to create AI reports in the thread's Room. The Space also needs AI credits.

:::warning
Everyone who can read a Slack thread can read the answers, including people without access to the Netdata Room. Netdata AI can also use other messages in the channel thread as context. Check the audience before asking about sensitive data, or use a direct message.
:::

| Where | Start a conversation | Follow up |
| --- | --- | --- |
| Channel | Invite the app to the channel. Type `@`, select the app from Slack's suggestions, and include your question. | Reply in the thread and mention the app again with each question. |
| Direct message (DM) | Open the app in Slack, select **Messages**, and send your question directly. | Reply in the thread without a mention. |

The welcome message names the Space and Room. Each channel and DM starts in the Space's default Room, **All Nodes**.

For example, ask “Which nodes had the highest CPU usage in the last 30 minutes?” In the answer thread, ask “Which processes used the most CPU on the busiest node?” Start a new top-level message for a separate investigation.

## Choose a Room with `/netdata room`

The `/netdata room` slash command is available only in workspaces where the Room picker is enabled. You can ask questions with a mention or DM even if the command is unavailable.

1. In the channel or DM you want to configure, wait for the welcome message. If you haven't received one, mention the app in the channel or send it a DM.
2. Send `/netdata room` in that channel or DM.
3. Under **Netdata room**, use **Search rooms** to find a Room you can access and create AI reports in. Select it and choose **Save**.
4. Start a new thread to ask about nodes in that Room.

The choice applies to everyone starting a new thread in that channel, or just to your DM if you ran the command there. Existing threads keep their original Room. Changing the Room doesn't change who can read Slack replies.

## Disconnect Slack

Uninstall the app from the Slack workspace, or ask a Slack administrator to do so. This disconnects the entire workspace, including channels and DMs. Refresh **Chat Connections** to verify that Slack is no longer connected.

## Troubleshooting

| Problem | What to check |
| --- | --- |
| **Chat Connections** or **Slack** is missing | Open Netdata Cloud and check that you have permission to read AI reports in the Space. Chat Connections and Slack must both be enabled for Slack to appear. |
| **Add to Slack** is missing | Check whether Slack is already connected. If it isn't, ask a Space administrator to check your permission to manage Netdata AI. |
| Setup expired or you declined access | Check the connection status first. If Slack isn't connected, start again from **Chat Connections**. Each authorization link works once. |
| Netdata AI can't find your account | Sign in to Netdata Cloud with your Slack email address or ask a Space administrator to invite that address. |
| Netdata AI denies access after you changed Rooms | Check the Room where the thread started. Ask a Space administrator for permission to create AI reports there, or start a new thread in the selected Room. |
| The Room picker says the connection changed | Close it and run `/netdata room` again in the same channel or DM. |
