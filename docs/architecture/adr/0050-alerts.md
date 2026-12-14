# ADR-0050: Alerts: TritonDrive tells you when something needs you

**Status:** Accepted — 2026-12-05. Builds on ADR-0040 (losses),
ADR-0041 (account health), ADR-0048 (Tang servers) and ADR-0049
(security levels). Adds Layer 4's alerts (L4-R18), and an exception to
the rule that secrets are sealed before they are stored (AGENTS.md rule
12): alert secrets are kept as they are, for the reason below. ADR-0065
adds a warning: new files can't be saved to a volume, after 10 minutes.

## The problem

- TritonDrive shows its problems in the web app, and as Prometheus
  figures. Both need someone to look.
- Most people don't run Prometheus. Nobody looks at the web app every day.
- Some problems can't wait:
  - After a restart at a level above Automatic (ADR-0049), the node can be
    locked. Nothing is served until someone unlocks it.
  - Files can lose data for good once too few copies are left.
  - An account that refuses its key stops taking data.
- Others get worse slowly: an account that stops answering, a pool filling
  up, a check that keeps failing.
- TritonDrive should say so itself, where people will see it.

## The decision

### What it tells you

TritonDrive checks every minute. So "at once" below means within a minute
of TritonDrive noticing the problem.

Urgent alerts. Sent at once:

| Alert | When |
|---|---|
| TritonDrive is locked | After a restart, once it has asked its Tang servers and they didn't unlock it. Or it was unlocked, but its pool didn't open. |
| Some files can't be read | Data that a file or snapshot uses can't be rebuilt (ADR-0040). |
| Account X refuses its sign-in | Its storage refuses TritonDrive's key, or Google its access (ADR-0041). |
| The pool's records aren't being saved | No metadata snapshot for 2 hours, or 4 times the snapshot interval if that is longer. |

Warnings. Sent once they have lasted their time:

| Alert | After |
|---|---|
| Account X isn't answering | 15 minutes |
| Account X is full | At once |
| The pool is nearly full | At once, from 90% |
| Volume X is nearly full | At once, from 90% of its limit |
| Some data has fewer copies than it should | 1 hour |
| Tang server X isn't answering | 15 minutes |
| Tang server X's keys changed | At once |
| A check, repair or clean-up keeps failing | 1 hour from its first failure |

- When a problem goes, TritonDrive sends "Fixed: …", with how long it
  lasted.
- Urgent alerts are sent again each day while they last ("Still: …").
  Warnings are not.
- "Nearly full" stops at 85%, not 90%, so it doesn't come and go.
- While an account is in trouble, missing copies and failing tasks are its
  doing. They aren't told on their own.
- Every message says which pool, and links to the web app's page to look
  at, when `TD_PUBLIC_URL` is set.

### Where it tells you

- **Email**, through any mail server: STARTTLS on port 587, TLS on 465, or
  none on 25 (on a trusted network, with no sign-in).
- **ntfy**, for phones: ntfy.sh, or your own ntfy server. Urgent alerts
  ring at the top priority.
- **A webhook**, as:
  - JSON: the message itself. For Home Assistant, n8n and the like.
  - Discord.
  - Slack, which Mattermost also takes.
- Up to 10 destinations. Each can take urgent alerts only.
- Each has a test button, in the form and in the list.

### Where it is set

- **Settings → Alerts** in the web app, for administrators. There is no
  Docker setting for now.
- Settings also shows what is wrong now, and the last 50 messages, with
  any that failed to send.
- A message that fails is tried again each minute, for half an hour.

### Secrets are kept on the machine as they are

- Every other secret TritonDrive keeps is sealed with the master keys.
  Alert secrets are not: the mail password, the ntfy token, and the
  webhook address (which carries the webhook's secret).
- The reason: a locked node can't open sealed secrets, and "TritonDrive is
  locked" is the alert that matters most.
- The cost: someone with a copy of the machine's disk can read them. So
  the web app says so, in one line, and asks for an app password made just
  for this.
- The API never sends them back. The web app shows a webhook's address
  cut after its host.

### Removing a destination

- Removing a destination, or pointing it somewhere else, sends one last
  message to the old one: "Alerts stopped here", saying who did it.
- So someone who gets into an administrator's account can't quietly turn
  alerts off.

### A new machine

- The destinations travel with the pool's records. An import brings them.
- What was sent, and what was known to be wrong, stay with the old
  machine. A new machine sees its own problems afresh.
- A restart keeps both. A problem already told isn't told again.

### No false alarms at a restart

- At a restart, the node may be locked for a moment while it asks its Tang
  servers. It doesn't send "locked" until it has asked them.
- For 10 minutes after the pool opens, a problem known from before the
  restart, and not found since, is kept as it is, not "fixed". An account
  shows it refuses its sign-in only once it's used again. A problem found
  again since the restart is fixed as soon as it goes.
- An unlock, or an account's new credentials, runs the check at once. So
  "Fixed:" goes out before a restart soon after could hold it back.

### Prometheus

New figures, for those who use Prometheus alerting instead:

- `tritondrive_node_locked`: 1 while it waits to be unlocked.
- `tritondrive_pool_lost_blocks`: data that can't be rebuilt.
- `tritondrive_account_problem{account, kind}`: 1 while an account refuses
  its sign-in (`refused`) or doesn't answer (`unreachable`).
- `tritondrive_alerts_total{result}`: messages sent, and given up.

The example alert rules in the operations guide use them.

## The API

All admin only.

| Route | Does |
|---|---|
| `GET /api/alerts` | The destinations (without secrets), what is wrong now, and the last 50 messages |
| `POST /api/alerts` | Adds a destination. `201` |
| `PUT /api/alerts/{id}` | Changes one. Secrets left empty keep the saved ones |
| `DELETE /api/alerts/{id}` | Removes one, after a last message. `204` |
| `POST /api/alerts/test` | Sends a test to a destination, saved or not. `204`, or `502 unavailable` with why |

A bad destination is refused with `400` and a plain sentence, such as "A
topic is up to 64 letters, digits, - and _."

## Not done now

- Docker settings for alerts.
- Alerts per user. Alerts are for the administrators.
- Grouping alerts into one daily email.
