# Slack

Connect your Slack workspace to a Netdata Cloud Space to ask Netdata AI questions in channels and direct messages. Use `/netdata room` to choose which Room's nodes to investigate.

## Connect Slack to a Space

Each Space can connect to one Slack workspace, and each workspace can connect to one Space. Choose an individual workspace, even if your Slack organization has several.

You need permission to manage Netdata AI in the Space and to install apps in the Slack workspace. If your workspace requires approval, ask a Slack administrator to approve the app.

1. In Netdata Cloud, select the Space and open **Settings → AI → Chat Connections**.
2. Select the **Slack** tile in the provider list. If you see a **Slack** row in the list of existing connections instead, select that row and skip to step 5.
3. In **Add Slack**, select **Add to Slack**.
4. Check the workspace in Slack, review the requested permissions, and approve the installation. Stay signed in to the same Netdata Cloud account throughout setup.
5. On the Slack details page, look for **Connected** beside **Unnamed connection**. Netdata Cloud hides the workspace name. To return to this page later, open **Chat Connections** and select the Slack row.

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

Run `/netdata room` to choose the Room for new Netdata AI conversations. To open the picker, your Netdata account needs permission to view Rooms and create AI reports in the Space.

Anyone in the channel with these permissions and access to the selected Room can change the Room for everyone using the app in that channel. In a shared Slack Connect channel, the command affects only the app installed in the workspace where you run it. In a DM, the change applies only to that DM.

1. In the channel or DM you want to configure, wait for the welcome message. If you haven't received one, mention the app in the channel or send it a DM.
2. Send `/netdata room` in that channel or DM.
3. Under **Netdata room**, use **Search rooms** to find a Room you can access and create AI reports in. Select it and choose **Save**.
4. Start a new thread to ask about nodes in that Room.

When Netdata AI creates a conversation for a Slack thread, it uses the current Room, even if the Slack discussion started earlier. If the Space has no AI credits and creation fails, that attempt doesn't set the thread's Room. Once created, the conversation keeps its Room for follow-up questions. Changing the Room doesn't change who can read Slack replies.

## Remove the app or switch workspaces

**Remove the app from one channel** to stop using it there. If you invite it back, new Netdata AI conversations start in **All Nodes** until you choose another Room. Existing Netdata AI conversations keep their original Rooms.

### Disconnect the workspace

Uninstalling the app disconnects the entire workspace and removes the Room selections and thread associations for all channels and DMs. If you reconnect, channels and DMs start in the default Room again.

To disconnect, uninstall the app from the Slack workspace or ask a Slack administrator to do so. Refresh **Chat Connections** to verify that Slack is no longer connected.

### Switch workspaces

To use a different Slack workspace with the same Space, coordinate with the current workspace administrator before disconnecting. Once the old connection disappears from **Chat Connections**, [connect Slack to the Space](#connect-slack-to-a-space) and select the new workspace in Slack. Invite the app to the channels you need and choose their Rooms again.

## Troubleshooting

| Problem | What to check |
| --- | --- |
| **Chat Connections** is missing | Open the Space in Netdata Cloud and check that you have permission to read AI reports in the Space. |
| **Add to Slack** is missing | Check whether Slack is already connected. If it isn't, ask a Space administrator to check your permission to manage Netdata AI. |
| “The account you selected is already connected.” | The Slack workspace is already linked to a Space. Check which Space your team uses, or restart setup and select a different workspace. |
| Setup expired or you declined access | Check the connection status first. If Slack isn't connected, start again from **Chat Connections**. Each authorization link works once. |
| Netdata AI can't find your account | Sign in to Netdata Cloud with your Slack email address or ask a Space administrator to invite that address. |
| Netdata AI denies access after you changed Rooms | An existing conversation keeps its original Room. Start a new thread in the selected Room or ask a Space administrator to review your Room access and permission to create AI reports. |
| Slack doesn't recognize `/netdata` | An older installation may lack permission to use slash commands. Ask your Slack administrator to check the app permissions before considering a reinstall. Uninstalling removes Room selections and thread associations across the workspace. |
| Netdata AI couldn't open the Room picker | Run `/netdata room` again in the same channel or DM after the welcome message. |
| The Room picker says the connection changed | Close it and run `/netdata room` again in the same channel or DM. |
