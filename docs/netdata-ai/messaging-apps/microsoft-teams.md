# Microsoft Teams

Connect your Microsoft 365 organization to a Netdata Cloud Space to ask Netdata AI questions in Teams channels, group chats, and a personal chat with the app. Send `room` to choose which Room's nodes to investigate.

## Connect Microsoft Teams to a Space

Each Space can connect to one Microsoft 365 organization, and each organization can connect to one Space.

You need permission to manage Netdata AI in the Space, and a Netdata Cloud account with the same email address you sign in to Teams with. Guest accounts in the Microsoft 365 organization can't connect it.

### Add the Netdata app to Teams

A Teams administrator adds the Netdata app to your Microsoft 365 organization once.

1. In Netdata Cloud, select the Space and open **Settings → AI → Messaging Apps**.
2. Select the **Microsoft Teams** tile, then **Download the Netdata app package for Microsoft Teams**. Give the file, `netdata-teams.zip`, to a Teams administrator.
3. The administrator opens the [Teams admin center](https://admin.teams.microsoft.com), goes to **Teams apps → Manage apps**, and selects **Actions → Upload new app** to upload the file.
4. In Teams, open **Apps → Built for your org**, select **Netdata**, and choose **Add**. A newly uploaded app can take a while to appear.

### Connect the organization

1. In Netdata Cloud, open **Settings → AI → Messaging Apps** and select the **Microsoft Teams** tile. If you see a **Microsoft Teams** row in the list of existing connections instead, the Space is already connected.
2. In **Add Microsoft Teams**, select **Add to Teams**. Teams opens in a new tab, in your chat with the Netdata app, with a `connect` message already written.
3. Send that message without changing it. The app replies **Connected** and names the Space.
4. Return to Netdata Cloud. **Messaging Apps** shows the connection.

The `connect` message works once and expires after 10 minutes. Send it from the Teams account whose email matches the Netdata Cloud account that started setup.

## Ask Netdata AI in Teams

Your Space needs a plan that includes Netdata AI conversations. Each person asking a question needs a Netdata Cloud account with the same email address they use in Microsoft 365 and permission to create AI reports in the Room. Netdata AI doesn't answer guests of the Microsoft 365 organization.

:::warning
Everyone who can read a Teams channel or group chat can read the answers, including people without access to the Netdata Room. Check the audience before asking about sensitive data, or use your personal chat with the app.
:::

| Where | Start a conversation | Follow up |
| --- | --- | --- |
| Channel | Type `@`, select the app from Teams' suggestions, and include your question. | Reply in the thread and mention the app again with each question. |
| Group chat | Add the app to the chat. Mention the app with your question. | Mention the app again with each question. |
| Personal chat | Open the app in Teams and send your question. | Send the next question. No mention is needed. |

The welcome message names the Space and Room. Each channel and chat starts in the Space's default Room, **All Nodes**.

In a channel, each thread is a separate Netdata AI conversation, and the app only reads the messages that mention it. A group chat or personal chat has one conversation at a time. Send `new` (with a mention in a group chat) to start a fresh one.

While Netdata AI works on an answer, it shows a **Looking into it…** card. The person who asked can select **Stop** to cancel it.

When you ask Netdata AI to schedule a report, the reply ends with an **Open report** button for each report.

Teams doesn't show tables in an app's messages, so a table in an answer appears as aligned plain text.

## Choose a Room with `room`

Send `room` to choose the Room for new Netdata AI conversations. To open the picker, your Netdata account needs permission to view Rooms and create AI reports in the Space.

Anyone in the channel or group chat with these permissions and access to the selected Room can change the Room for everyone using the app there. In a personal chat, the change applies only to that chat.

1. In the channel or chat you want to configure, wait for the welcome message. If you haven't received one, mention the app, or send it a message in your personal chat.
2. Send `room`. In a channel or group chat, mention the app: `@Netdata room`.
3. Select **Choose room**. Only you see the Room list.
4. Search for a Room you can access and create AI reports in, select it, and choose **Save**.

In a channel, the Room applies to new threads; existing threads keep the Room they started in. In a group chat or personal chat, changing the Room starts a new conversation. Changing the Room doesn't change who can read the replies in Teams.

## Remove the app or switch organizations

**Remove the app from a team or a group chat** to stop using it there. If you add it back, new Netdata AI conversations start in **All Nodes** until you choose another Room.

### Disconnect the organization

To disconnect, send `disconnect` to the app in your personal chat. You need permission to manage Netdata AI in the Space. Disconnecting removes the Room selections and conversation associations for all channels and chats. Refresh **Messaging Apps** to verify that Microsoft Teams is no longer connected.

Uninstalling the app from Teams doesn't disconnect the organization from the Space.

### Switch organizations

To use a different Microsoft 365 organization with the same Space, send `disconnect` first. Once the old connection disappears from **Messaging Apps**, [connect Microsoft Teams to the Space](#connect-microsoft-teams-to-a-space) from an account in the new organization.

## Troubleshooting

| Problem | What to check |
| --- | --- |
| **Messaging Apps** is missing | Open the Space in Netdata Cloud and check that you have permission to read AI reports in the Space. |
| **Add to Teams** is missing | Check whether Microsoft Teams is already connected. If it isn't, ask a Space administrator to check your permission to manage Netdata AI. |
| Teams opens without a chat with the app | [Add the Netdata app to Teams](#add-the-netdata-app-to-teams) first, then select **Add to Teams** again. |
| Teams shows the Netdata app with **Add** unavailable | The app isn't in your organization's app catalog. Ask a Teams administrator to upload it in the Teams admin center. Uploading it from inside Teams isn't enough when your organization blocks custom apps. |
| “This code is invalid or has expired.” | The `connect` message works once and lasts 10 minutes. Start again from **Messaging Apps**. |
| “This code was created by a different Netdata account.” | Send the message from the Teams account whose email matches the Netdata Cloud account that started setup. |
| “This Microsoft 365 organization is already connected to a Netdata space.” | Send `disconnect` in your personal chat with the app, then start setup again. |
| “That Netdata space is already connected to a Microsoft 365 organization.” | A Space connects to one organization. Disconnect the other organization first. |
| “This Microsoft 365 organization isn't connected to a Netdata space yet.” | Ask a Space administrator to [connect Microsoft Teams to the Space](#connect-microsoft-teams-to-a-space). |
| Netdata AI can't find your account | Sign in to Netdata Cloud with your Microsoft 365 email address or ask a Space administrator to invite that address. |
| Netdata AI doesn't reply in a channel or group chat | Mention the app in every message meant for it. |
| Netdata AI denies access after you changed Rooms | In a channel, an existing thread keeps its original Room. Start a new thread, or ask a Space administrator to review your Room access and permission to create AI reports. |
| The Room picker says the connection changed | Close it and send `room` again. |
| “I'm answering a question here.” when saving a Room | Wait for the answer in that chat to finish, then send `room` again. |
