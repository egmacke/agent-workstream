# agent-workstream

A single-user, local web dashboard for your work: what you are working on, what is next, what needs your attention, and what your Claude agents are doing. It reads Shortcut, Notion and GitHub (and can make changes you ask for there), discovers Claude Code sessions, and lets you answer Claude prompts from the browser for the sessions it can control.

- One Go process (about 28 MiB RSS under the benchmark fixture) serves the UI, the JSON API and server-sent events. It stores data in embedded SQLite, has no build step for the frontend and needs no Docker or broker.
- Shortcut, Notion and GitHub are **read-only until you allow changes**, per provider and per workspace. Then the item drawer offers explicit actions (change state, comment, review, merge...), each confirmed by you. Queue order, pins, deferrals and manual links change only the dashboard.
- As installed, it serves the UI on all interfaces at port 7788: this machine over plain HTTP on loopback, other devices only over HTTPS after a password sign-in. Tokens stay on the server, sealed in the desktop keyring or encrypted in the database.

## Contents

1. [Install](#install)
2. [First run in the browser](#first-run-in-the-browser)
3. [Using it](#using-it)
4. [Claude coverage and control](#claude-coverage-and-control)
5. [Network access](#network-access)
6. [Changing Shortcut, GitHub and Notion](#changing-shortcut-github-and-notion)
7. [Permissions and security](#permissions-and-security)
8. [Performance](#performance)
9. [Troubleshooting](#troubleshooting)
10. [Development](#development)

## Install

You need Linux with systemd; WSL works with systemd turned on (`systemd=true` under `[boot]` in `/etc/wsl.conf`). Node 18 or later is optional: it is needed only for controlling Claude sessions from the browser (the Agent SDK bridge). The Claude Code CLI is optional: it is needed for local session discovery.

**From a release** (no Go needed). This installs the latest release for amd64 or arm64:

```bash
curl -fsSL https://raw.githubusercontent.com/egmacke/agent-workstream/master/install.sh | sh
curl -fsSL https://raw.githubusercontent.com/egmacke/agent-workstream/master/install.sh | sh -s -- --no-lan   # with options
AGENT_WORKSTREAM_VERSION=v0.2.0 sh install.sh                                                                # a chosen release
```

The script downloads the archive for your platform from [Releases](https://github.com/egmacke/agent-workstream/releases), checks it against the release's `checksums.txt` and runs the installer inside it. It refuses an archive it cannot verify. Each archive also carries build provenance: `gh attestation verify <archive> --repo egmacke/agent-workstream`.

**From source** (Go 1.23 or later):

```bash
git clone https://github.com/egmacke/agent-workstream.git && cd agent-workstream
./scripts/install.sh            # build, install, enable and start the user service
./scripts/install.sh --demo     # the same, plus two demo workspaces with fixture data
./scripts/install.sh --no-lan   # loopback only: no network listener
./scripts/install.sh --no-boot  # start at login instead of at boot
```

Both take the same options. The network setting is chosen on the first install (on unless `--no-lan`) and kept on later runs unless you pass `--lan` or `--no-lan`. The same goes for the peer listener, which pairs with other instances (on unless `--no-peer`; see [Other agent-workstream instances](#other-agent-workstream-instances-peers)).

Then open <http://127.0.0.1:7788/> on the machine itself, or `https://<machine>:7788/` from another device (see [Network access](#network-access)).

The installer does the following:

| Step | Result |
|---|---|
| Build (or copy the released) binary | `~/.local/bin/agent-workstream` |
| Install the Agent SDK bridge | `~/.local/share/agent-workstream/bridge/` (from `npm ci`) |
| Write the service environment | `~/.config/agent-workstream/env`, with absolute paths to `node`, `claude` and `gh`, so the service does not depend on your shell |
| Install the systemd user unit | `~/.config/systemd/user/agent-workstream.service` (restart-on-failure, logs in the journal) |
| Run `agent-workstream doctor` through `systemd-run --user` | Shows that the service can find its dependencies and credentials outside an interactive shell |
| Set the network access password | Prompts for it (hidden) when run in a terminal and none is set |
| Enable linger | The service starts at boot, before anyone logs in (`--no-boot` to skip) |
| Enable and start the service | Running now and at every boot |

| Task | Command |
|---|---|
| Update | `agent-workstream upgrade`, or the **Update** button in the dashboard (release installs); `git pull && ./scripts/install.sh` (source installs). Both keep your database and env file |
| Check for an update | `agent-workstream upgrade --check` |
| Uninstall | `./scripts/uninstall.sh` (keeps data) or `./scripts/uninstall.sh --purge` (deletes data) |
| Logs | `journalctl --user -u agent-workstream -f` |
| Status | `systemctl --user status agent-workstream` |
| Start at login only | `loginctl disable-linger "$USER"` |
| Network access password | `agent-workstream web-password` |
| Show paths | `agent-workstream paths` |
| Check dependencies | `agent-workstream doctor` |

### Updates

A release install checks GitHub for a newer release a minute after the service starts and every 6 hours after that. It sends one `HEAD` request to `github.com/egmacke/agent-workstream/releases/latest` and nothing about you or your data. When a newer release is out, an **Update to vX.Y.Z** button appears in the header. Settings → Updates shows the version, the last check, a link to the release notes, **Check now** and **Install**.

Installing downloads and verifies the release, then runs its installer in a separate systemd unit, so the service restart at the end does not cut it short. Output goes to `~/.local/share/agent-workstream/upgrade.log`. Open tabs reload when the new version answers. From a terminal, `agent-workstream upgrade` does the same; `--version vX.Y.Z` picks a release, and `--force` reinstalls or goes back.

Set `AGENT_WORKSTREAM_NO_UPDATE_CHECK=1` in `~/.config/agent-workstream/env` to turn the checks off. A build from source is never offered releases; `agent-workstream upgrade` replaces it with the latest release.

SSH hosts follow the dashboard: when a host runs a different version, the dashboard installs its own version there (see [Remote hosts over SSH](#remote-hosts-over-ssh)). A release install downloads the build for a host's platform from the matching release the first time a host needs it.

**Moving from agent-tracker.** This project used to be called agent-tracker. The first run of agent-workstream, or of either installer, stops and removes the `agent-tracker` service and moves its settings, data and state to the new directories, leaving a symlink at each old path. It also renames the database, maps `AGENT_TRACKER_*` variables to `AGENT_WORKSTREAM_*`, and moves desktop keyring entries the first time each is read. `~/.local/bin/agent-tracker` becomes a symlink to `agent-workstream`, so hooks and MCP settings that name it keep working. Network sign-ins are lost once because the cookie name changed.

Paths follow XDG:

| Path | Contents |
|---|---|
| `~/.config/agent-workstream/env` | Environment file for the service |
| `~/.local/share/agent-workstream/agent-workstream.db` | Database (mode 0600): configuration, sealed tokens, cache, queues, links, session state |
| `~/.config/agent-workstream/secret.key` | Key for tokens encrypted in the database (mode 0600; only when the desktop keyring is not used) |

To try the app without installing it:

```bash
go run ./cmd/agent-workstream serve --demo --db /tmp/at-demo.db   # http://127.0.0.1:7788
```

## First run in the browser

You do all setup in **Settings** (the `⚙` button, or press `,`). You do not need the terminal after bootstrap.

1. **Workspaces.** A workspace named `synap` is created with these defaults:
   - Shortcut owner `egmacke`, workflow `Development`.
   - GitHub repository `SynapLearning/synap`, with "use `gh auth token`" turned on.
   - A local environment whose allowed root is `~/workspace`.

   Edit the following to match your setup:
   - Real workflow state names: ready states feed the ticket queue, active states feed the active tickets list, and upcoming epic states feed the project queue.
   - Identities.
   - Repositories.
   - Environment roots.
   - Claude profile (`CLAUDE_CONFIG_DIR`).
2. **Credentials.** On first run a **Set up credentials** dialog opens (also under Settings → Workspaces, or run `agent-workstream setup` in a terminal, which reads tokens without echo). Each token is checked with its provider (`whoami`), and the account it acts as fills in your identity. Only then is it stored, sealed (see [Credential storage](#credential-storage)). Tokens are never shown again or sent back to the browser. For each provider you also choose whether the dashboard may **make changes**; this is off by default and can be changed in Settings. Use least-privilege tokens:

   | Provider | Read-only | Additionally, to allow changes |
   |---|---|---|
   | Shortcut | API token (Shortcut has no read-only tokens; the dashboard only reads unless you allow changes) | the same token |
   | GitHub | Fine-grained token for just this workspace's repositories: *Pull requests*, *Contents*, *Metadata*, *Actions*, *Checks*, *Commit statuses* (read). Or keep "use `gh auth token`" on. | *Pull requests* (write) to comment, review, request reviewers and mark ready; *Actions* (write) to re-run failed jobs; *Contents* (write) to merge |
   | Notion | Internal integration with *Read content*, shared with only the project databases you configure | *Update content* (set status) and *Insert comments* |

   Shortcut, GitHub and Notion can also be connected with **OAuth** instead of a pasted token; see [Signing in with OAuth](#signing-in-with-oauth).
3. **Notion data sources.** Add one line per data source and map the properties explicitly: title, status, owner, priority, Shortcut epic, date, and the status values that mean active and next. The app queries only these data sources and never crawls the workspace. A Shortcut epic URL or number in the mapped epic property links that Notion page to the epic, so the two appear together.
4. **Workstreams.** Each workstream filters a workspace by epic ids, labels, repositories, worktree paths or explicit items. Records linked to those (PRs, stories, projects) follow.
5. **Claude.** You can install lifecycle hooks here (optional, see below) and view the capability matrix.

## Using it

### Focus

The **Focus** view opens by default. It is one ordered list of what to do next, built from the Shortcut stories assigned to you and their pull requests and agents:

1. **Needs you.** Work already in flight that waits on you: agents waiting for an answer, failing checks (PRs that fail the same check are grouped into one step), merge conflicts (a conflict with a stack base gets its own step), change requests, approved PRs to merge, green PRs with no reviewer, and reviews requested from you.
2. **In progress.** Every other story you have started, as *Continue <story>*: nothing is needed from anyone else, so it most likely waits on you to work on it. The reason shows its state and what its pull requests wait on (in review, CI running, or no pull request yet), and *Continue with agent* opens a session with a suggested prompt.
3. **Unblocks.** Blocked stories, grouped by what is at the root of each blocker chain: a story to start or finish, someone to ask, green PRs to get reviewed, or blockers outside your view to check.
4. **New work.** Your unstarted stories, in your ticket queue order.

Above the steps, **All**, **Needs you**, **In progress**, **Unblocks** and **New work** choose what to show; the summary cards do the same. When an epic is selected, the summary cards count that epic, with the overall total beside each number.

The first step is shown as **Now**, with the reason it comes first and a button for its next action (for example *Fix with agent*, which opens a new Claude session with a suggested prompt, linked to the story). **Mark done** hides a step until anything about it changes (kept in this browser). **Skip for now** opens a menu: *Move to the end of the list* (kept in this browser), *Put on hold* until you resume it, or *Suspend for* 5 minutes, 15 minutes, 1 hour, 4 hours, 1 day or 1 week. The other steps keep these behind a **…** menu, and clicking one shows its full card in place, without changing the order, with *Do this now* (makes the step Now), *Mark done* and the same *Skip for now* choices. A step on hold or suspended leaves the list, and its stories stop counting toward your work in progress (so the capacity line has room again). A suspended step comes back by itself when the time is up; work on hold stays aside until you resume it. Both are listed under **On hold and suspended** below the steps, with **Resume now**; on-hold stories are listed one by one. Suspensions are stored on the server, so every browser sees them.

Shortcut and GitHub refresh in the background every 5 minutes while a dashboard tab is open, and every 15 minutes otherwise; change the interval in **Settings → Workspaces**. When you come back to the tab and the data is more than 2 minutes old, it refreshes straight away. The Focus heading shows when the data was last updated, with **Refresh now**.

A **capacity line** separates steps that start new work. It appears when your work in flight reaches your limit (8 by default; change it with − and +). Each started story counts once, except that a stack of pull requests (branches based on one another, as GitHub and stk build them) counts once however many layers it has.

A step that a live agent is already working on says so: **Agent working** in green, or **Agent waits for you** in amber. Its stories are marked, and **Open agent** replaces the start button. Such steps move below work nobody has picked up, and starting a second agent on them asks first. Epics show how many agents are working on them. **Your sessions**, under the summary, has one button per live session and per session that ended in the last day; click one to open it. The **Agents** button in the top bar (or `a`) lists them too. Closing a session's panel never stops the session; open it again from there.

The left column lists the epics you have open stories in. Select one to see only its steps. Drag the epics, or use ↑, ↓ and **Make primary**, to set your priority: blocker and new-work steps follow this order, so your first epic is your primary focus. Fixes to work already in flight always come first. The order is stored locally. **Map** opens an epic's constellation. **Include unassigned stories in these epics** adds stories nobody owns as new work.

#### Checkouts

Agents you start from a step can run in a checkout you already have. In **Settings → Checkouts**, select **Find checkouts in <environment>** to list the git checkouts and linked worktrees under a local environment's roots (three levels deep; hidden folders, `node_modules` and `vendor` are skipped). Tick the ones to keep, or add any directory by path, including on SSH environments. Every path must be inside its environment's approved roots.

When you start an agent, the **Where** list shows your checkouts with their repository and current branch. The best match for the story or PR is selected: a checkout on the PR's branch, or on a branch that names the story (for example `sc-1234-...`), ranks first. Then come checkouts of the PR's repository, then those of the workspace's repositories. A checkout where an agent is already running ranks lower. The place where the last session for the same story or epic ran beats all of these; if it is not a saved checkout, it is offered anyway, marked *not saved*. **Other directory…** keeps the free-form environment and directory fields. When the prompt was filled in for you and a checkout is selected, the session starts by itself after 5 seconds; the Start button counts down. Any click, key press or edit in the dialog stops the countdown. Branch and repository are read from the `.git` files; git is not run.

When a session ends and a git worktree was created while it ran (by the agent, by Claude Code's worktree tools, or by hand), the dashboard asks what to do with it. **Keep as checkout** saves it for future work. **Remove** runs `git worktree remove`; the branch and its commits stay, and git refuses if there are uncommitted changes. **Leave it, don't ask again** stops asking. The question opens once when the session ends; after that it waits as a Focus step and on the session's panel. Only local environments are checked, for sessions that ended in the last 14 days.

When [stk](https://github.com/egmacke/stk) is installed, the prompts that Focus suggests ask the agent to manage branches and pull request stacks with it rather than raw git: `stk restack` and `stk continue` for rebases, `stk create` for new branches, and `stk submit --no-prompt` to push. The installer adds stk's folder to the service's `PATH`, so agents started from the dashboard can find it.

New sessions start in Claude Code's `auto` permission mode by default: routine actions are approved by its classifier, and risky ones still come to you.

### On a phone

The dashboard works on a phone or small tablet (see [Network access](#network-access) for reaching it from another device). Below 900px wide:

- The top bar becomes three rows. Only search and the **Agents** button stay on screen while you scroll; scroll to the top for workspaces, workstream, sources and settings.
- The epic list folds into **Epics and priority**, above the steps. Open it to choose an epic or reorder with ↑, ↓ and **Make primary** (dragging needs a mouse).
- Ticket and session panels and dialogs fill the screen. The session console's input stays above the on-screen keyboard.
- An epic's map is drawn wider than the screen: swipe sideways to pan it.

### Ticket and session detail

Click a story chip in a Focus step, or a search result, to open the **ticket detail** panel. Click a session (in **Your sessions**, the **Agents** menu or a step) to open the **session** panel. Focus stays where you left it.

Ticket detail shows:
- Tracked dependencies.
- Linked notes and mapped Notion records.
- All PRs, including stacked PRs, with each PR's own next action:
  - open a PR
  - mark ready
  - request a review
  - respond to change requests
  - fix CI
  - resolve conflicts
  - ready to merge
- Related sessions.
- Suggested links that you can accept or reject.

### Remote Control

[Remote Control](https://code.claude.com/docs/en/remote-control) lets you continue a Claude session from claude.ai/code or the Claude app. The session panel connects a session to it:

- When the session's Remote Control link is known, a **Remote Control ↗** link sits in the panel header. The dashboard finds the link by itself where it can:
  - **From the session record.** Each running Claude Code process writes `sessions/<pid>.json` in its profile (`~/.claude` by default), and that record carries the Remote Control id while Remote Control is on. The dashboard reads it on each poll, locally and through `agent-workstream node` on SSH hosts. It checks that the record's pid and session id match the session first. The file is not a documented interface, so an unreadable or unfamiliar record is ignored. The link is cleared when the record shows Remote Control is off.
  - **From the hooks** (the `X-Remote-Control-Session` header).
  - **From a link you paste.**
- Otherwise, **Connect via Remote Control** lists the steps for that kind of session:
  - **A terminal session that is running:** type `/remote-control` (or `/rc`) in its terminal.
  - **A background session:** run `claude attach <name>`, then type `/remote-control`.
  - **A session that is not running:** run the `claude --resume <id> --remote-control <name>` command shown. Over SSH, the command includes the `ssh -t` prefix.
  - **A session the dashboard is driving:** end dashboard control first, then resume it with the command shown. Two programs never write to one conversation.
- Paste a `https://claude.ai/code/…` link (or the bare session id) to attach it to the session. Only claude.ai/code links are accepted. A link the dashboard found takes priority over a pasted one.

The dashboard does not speak the Remote Control protocol and never starts a Remote Control session itself. Remote Control needs a claude.ai login; API keys do not work. To turn it on for every new session, use **Enable Remote Control for all sessions** in Claude's `/config`.

### Status labels

Every status has a text label as well as a colour. Records are labelled as follows:

| Label | Meaning |
|---|---|
| `confirmed` | Fresh evidence from the source |
| `inferred` | Derived from evidence such as a story reference in a branch name or PR title, or from a hook only |
| `stale` | The source has not refreshed recently or is failing. Sessions with no live evidence say "last seen … · stale". |

### How links are resolved

1. Provider IDs and explicit relationships come first: Shortcut epics, story links and VCS branches, Notion epic properties and GitHub base branches.
2. Verified story references come next: `sc-1234` in a branch name, PR title or PR description, kept only if the story exists.
3. Ambiguous matches are only suggestions.

Your manual links and rejections are preserved across syncs. In the All workspaces view, records are deduplicated by provider identity.

### Keyboard

| Key | Action |
|---|---|
| `/` | Search tickets, projects, PRs and sessions |
| `0`–`9`, `[` `]` | Switch workspace (`0` is All) |
| `s` | Switch workstream |
| `a` | Agents: running and recent sessions |
| `j` `k`, `Enter` | Move through rows, open detail |
| `Alt+↑` `Alt+↓` | Reorder a queue item |
| `p` | Pin a queue item |
| `d` | Defer a queue item one week |
| `r` | Refresh all sources |
| `t` | Toggle theme |
| `n` | New Claude session |
| `c` | Claude assistant: open it (cursor in its input), or jump to its input when open |
| `e` | Collapse or expand the epics bar (Focus view) |
| `?` | Keyboard help |
| `Esc` | Close |

Your selected workspace, workstream and theme persist across restarts.

### Claude assistant panel

**✦ Claude** in the top bar (or `c`) opens a chat with a Claude session that runs inside the dashboard. Ask it what needs you, which agents are stuck, or what an epic is waiting on. It answers from live dashboard data and shows what it talks about: it opens tickets and sessions in the side panel, switches workspace, opens epic maps and runs searches.

- **It asks before changing anything.** Reading and navigating run straight away. Starting, messaging, interrupting or ending agents, answering their approvals and changing tickets show an approval card in the panel first.
- **Dock it** to the left, right or bottom edge with the buttons in its header, and drag its inner edge to resize it. The browser remembers the dock, the size and whether the panel was open.
- **Conversations persist.** It runs with your Claude login and settings in its own empty folder (`~/.local/share/agent-workstream/assistant`). After a restart, your next message resumes the last conversation; **New chat** starts over. The assistant's session is kept out of agent lists.
- On phones the panel fills the screen, and a ticket or session it opens shows over it.

### Outages

Each source shows a chip with its status and last success time. Click a chip to refresh that source. When a source fails or is unauthorised, the dashboard keeps showing the last good snapshot, marks it stale, and shows a banner with the error. Connectors use paginated reads, timeouts, bounded retries and `Retry-After` and rate-limit backoff. Notion syncs are incremental, filtered by `last_edited_time`.

## Claude coverage and control

What the app can see and do depends on the session type. The matrix below was verified on this machine with Claude Code 2.1.335 and Agent SDK 0.3.335. The app also shows a live version under Settings → Claude.

| Session type | Discovery | Live status | Read | Control from browser | Browser handoff |
|---|---|---|---|---|---|
| Local interactive (terminal) | `claude agents --json` | busy / waiting (+ `waitingFor`) / idle; hooks add detail | Last message (hooks), SDK history | No: owned by its terminal, and no second writer is opened | Remote Control URL when the session has Remote Control on and hooks are installed |
| Local background (`claude --bg`) | `claude agents --json` | state + status | `claude logs <id>` | No | `claude attach <id>` or Remote Control |
| Started or resumed from the dashboard (Agent SDK) | Yes | Yes (SDK stream) | Streamed output (bounded) | **Follow-up, answer question, allow/deny one approval, interrupt, end, resume** | n/a |
| Subagents | Hooks (`SubagentStart/Stop`), SDK stream | Start / stop | Last message | Through the parent | Parent |
| Desktop / IDE-started | If the local CLI process is listed; hooks if enrolled | As interactive | Hooks | No | The app |
| Cloud / web (`claude.ai/code`) | **No**: there is no documented list API | No | No | No | Open claude.ai/code |
| Remote hosts over SSH (`agent-workstream node`) | `claude agents --json` on the host; hooks relayed by the node (opt-in) | As local | As local, plus SDK history from the host | As local: **full control of sessions the dashboard starts or resumes there**; terminal sessions are not controlled | `ssh -t <host> claude attach <id>`, or Remote Control |
| Other agent-workstream instances (peers) | Everything the peer discovers (its local and SSH hosts) | The peer's; stale when the peer is unreachable | The peer's, including transcripts it holds | What the peer can control, **if it granted this dashboard control** | The peer's |
| Other machines (hooks only) | Only explicitly enrolled hosts that send hooks (see below) | Hooks | Hooks | No | Remote Control URL |
| Claude Managed Agents | Not configured; shown as a separate, disabled capability | — | — | — | — |

**There is no account-wide coverage.** Claude Code has no documented interface that lists every session on an account. The dashboard says so in the Other agents section and in Settings.

### Discovery

- Local discovery runs `claude agents --json --all`. The app checks for it once per installation. Each run has an 8 s time limit. The app runs it every 15 s while a browser tab is visible and every 60 s otherwise.
- A session is shown as live only when there is positive evidence:
  - it appeared in the latest successful poll, or
  - it sent a hook event in the last 2 minutes and has not ended, or
  - it is hosted by the bridge.
- Sessions from history (the SDK `listSessions`, read every 15 minutes) are never shown as running.
- Each status keeps its original provider text and the time it was observed.

### Lifecycle hooks (optional, recommended)

Settings → Claude → *Install lifecycle hooks* adds `http` hooks to `~/.claude/settings.json`. A timestamped backup is written first.

- **Events:** `SessionStart`, `UserPromptSubmit`, `PermissionRequest`, `PermissionDenied`, `PostToolUse`, `Notification`, `Stop`, `StopFailure`, `SubagentStart`, `SubagentStop`, `SessionEnd`.
- **Authentication:** a per-install token header.
- **Remote Control:** the hooks forward `$CLAUDE_CODE_BRIDGE_SESSION_ID` so the dashboard can offer a Remote Control link.
- **They never decide anything:** the endpoint always returns `{}`, and hook failures are non-blocking. If the dashboard is down, Claude works as before.
- **Removing them:** use *Remove hooks* in Settings.

To try the hooks without changing your settings, pass them to one session:

```bash
curl -s http://127.0.0.1:7788/api/hooks/snippet | jq '{hooks}' > /tmp/at-hooks.json
claude --settings /tmp/at-hooks.json
```

To observe sessions on **another host**, add it as an [SSH environment](#remote-hosts-over-ssh) with a hook relay port and use *Install hooks on host*. Do not forward the dashboard port to the host (`ssh -R`): the loopback address needs no sign-in, so anyone on that host could then start sessions on this machine.

### Control path

Control uses the official **Claude Agent SDK** through a small Node child process (`bridge/bridge.mjs`). The process starts on demand and exits after 2 idle minutes. It is not part of the server's resource budget.

- **New sessions:** press `n`, or use *Start Claude session for this ticket* in a ticket detail. The working directory must be inside the environment's approved roots. Symlinks are resolved before the check.
- **Permission modes:** `auto` (the default for new sessions), `default`, `acceptEdits` and `plan`. In `auto` mode Claude Code's classifier approves routine actions and still asks you about risky ones. `bypassPermissions` and `dontAsk` cannot be set from the browser.
- **Console:** a session's panel is a terminal-style console: the conversation fills the panel, requests that need you sit above the input, and the input is pinned to the bottom. Press Enter to send, Shift+Enter for a new line, ↑ and ↓ to recall earlier messages, and Ctrl+C (with no text selected) to interrupt. ⤢ widens the panel. Status, repository and branch show in one line at the top; everything else is under **Details**.
- **Restarts:** sessions the dashboard runs stop when the dashboard restarts (for example after an install or upgrade). Those that were mid-task (running, or waiting on you) are resumed the next time you open the dashboard, with a message asking the agent to check the state of the work and carry on. They resume in `auto` permission mode. Each session is resumed automatically at most 3 times a day, and only within a day of the restart. Idle sessions are left alone.
- **Your Claude settings stay in effect:** the user, project and local settings and their permission rules still apply, because `settingSources` is set.
- **Approvals:** every tool approval or `AskUserQuestion` arrives as a pending request that needs an explicit decision. Allow and deny apply to that single request.
  - Each decision is matched to its session and request id.
  - A second decision on the same request is rejected with HTTP 409.
  - Expired requests are rejected with HTTP 410. They expire after 30 min and are then denied to Claude.
  - The outcome is recorded only after the SDK confirms it.
- **Resume:** you can resume a history session from its detail panel. If the session shows any live evidence, the dashboard refuses with HTTP 409, because it never opens a competing writer.
- **If the dashboard or bridge stops:** dashboard control ends, pending requests are cancelled and labelled, and the session can be resumed later in the terminal (`claude --resume <id>`) or from the dashboard. The original Claude paths stay usable.

**Verified browser-API round trip on this machine.** These steps ran through the HTTP API the UI uses, with a Haiku session started in an allowed scratch root:

1. Start the session.
2. A `Bash: touch roundtrip.txt` approval arrives.
3. Allow it. The outcome is "Approved; Claude confirmed receipt" and the file is created.
4. Send a duplicate decision. It is rejected with 409.
5. Send a follow-up. An `AskUserQuestion` arrives. Answer "blue". The session replies "blue".
6. Start a session in `/etc` (outside the allowed roots). It is refused with 403.
7. Resume the live terminal session. It is refused with 409.

The same flow runs without credentials in demo mode: the demo session `sc-1042 retry webhook delivery` has a pending approval.

### Remote hosts over SSH

An SSH environment lets the dashboard discover, start and control Claude sessions on another machine. The dashboard runs `agent-workstream node` on the host through your system `ssh` client and talks to it over that connection's stdin and stdout.

- **Encrypted and authenticated by SSH.** `BatchMode=yes`, so the connection never prompts. By default the host key must already be in `known_hosts`. You can choose *accept on first connection* (`accept-new`) per host. Agent, X11 and port forwarding are forced off whatever `~/.ssh/config` says. Aliases, keys, `ProxyJump` and other settings in `~/.ssh/config` still apply.
- **Not a shell.** The node offers a fixed set of operations:
  - `hello`
  - `agents` (`claude agents --json`, with git info read on the host)
  - `checkdir`
  - hook install and remove
  - Agent SDK bridge commands
  
  The node picks its own `claude` binary. It ignores any binary path or environment variables sent by the dashboard. It checks the working directory itself, with symlinks resolved on the host.
- **Two layers of roots.** The environment's allowed roots are checked on the host. The host can also set its own limit with `agent-workstream node --roots`, which applies even if the dashboard is misconfigured.
- **Same rules as local sessions.** Sessions the dashboard starts or resumes on the host are fully controllable. Terminal sessions are observed only, and resuming a live session is refused with 409. Duplicate and expired decisions are rejected.
- **Outages and reboots.** By default `agent-workstream node` attaches to one long-lived node per user and dashboard environment (and per roots/hook configuration) on the host, starting it if needed. That node runs the Agent SDK sessions and the hook relay, so sessions are not tied to the SSH connection:
  - **The connection drops** (network outage, laptop suspend, dashboard restart): sessions keep running on the host, and their prompts stay pending. SSH keepalives notice a dead link within about 30 s. The dashboard reconnects by itself, backing off from 1 s to 30 s with jitter (*Test connection* retries at once). It then replays the events it missed (numbered, up to 20,000 events or 32 MiB are kept) and re-attaches to its sessions. Meanwhile they show *reconnecting* and cannot be controlled.
  - **The host restarts** (or the node is killed): the dashboard sees a new node instance and marks the sessions it ran as *interrupted: the host restarted*, with their pending requests closed. You can resume them. With *Resume sessions that were working when the host restarted* turned on for the environment, sessions that were working are resumed automatically with a note asking Claude to check the state of its work and continue. This happens at once, at most 3 times per session per day. With it off, sessions that were working are resumed the next time someone opens the dashboard, so a person is around when they start again.
  - **Limits.** With no dashboard attached, the node exits after 10 minutes if no sessions run. After 24 hours it stops its sessions and exits, so agents do not run unwatched indefinitely (`--idle-exit`, `--detached-limit`).
  - **Isolation.** The node listens on a unix socket in `~/.local/state/agent-workstream/run/` (`$XDG_STATE_HOME`; a private `0700` directory under the temp dir when that path is too long for a socket), and checks that the connecting process belongs to the same user. Nothing new listens on the network.
  - **Survival requirements.** The node must outlive the SSH login. That is the default unless the host's logind sets `KillUserProcesses=yes`. In that case run `loginctl enable-linger` for the user on the host.
  - **Updates.** A node whose binary was replaced keeps running its sessions. Once none run, it exits and the dashboard reconnects to the new binary within seconds. Meanwhile new sessions are refused with a message to try again.
  - Turn off *Keep sessions running when the connection drops* (`agent-workstream node --no-persist`) to tie sessions to the connection as before: they stop when it drops.
- **Hooks without a tunnel.** Set a hook relay port and the node listens on the host's `127.0.0.1:<port>`. *Install hooks on host* then adds hooks to the host's Claude settings, and the node relays them over the SSH connection. Relayed hooks use a token derived for that environment, and only loopback `Host` headers are accepted. Prompts that arrive through hooks are shown but never answered.

**Set up a host.** Nothing needs installing by hand. The host needs `sshd`, a POSIX shell, and Claude Code installed and logged in once.

1. Add the host under **Settings → Remote → Add an SSH host**. Fill in the SSH host or alias and the allowed roots on the host. For hook relay, also give a port such as 7789.
2. That's it. The dashboard connects. If agent-workstream is missing on the host, it installs it (*Install and update agent-workstream on the host automatically*, on by default):
   - It checks the host's OS and architecture.
   - It copies agent-workstream to `~/.local/bin/agent-workstream`: this binary, or for another platform a build that `./scripts/install.sh` makes in `~/.local/share/agent-workstream/dist/` (linux/darwin, amd64/arm64).
   - It installs the Agent SDK bridge in `~/.local/share/agent-workstream/bridge`. It uses `npm ci` when the host has Node.js 18+ and npm. Otherwise it copies the bridge with its `node_modules` from this machine.
   - If the host has no Node.js, it copies this machine's `node` to `~/.local/share/agent-workstream/node/bin/node`. This works only when the OS and architecture match.
   - It runs `agent-workstream node --check` and connects.
   Each part is compared by SHA-256 first, so a host that is up to date costs one round trip. Nothing is installed system-wide, and no root access is needed.
3. **Updates.** When the dashboard connects to a host running a different version, it updates the host the same way. Updates are attempted at most every 15 minutes per host. *Install agent-workstream on host* / *Update agent-workstream on host* on the host's card does the same on demand and shows each step.

To do it from a terminal instead, for example before you restrict the key, run:

```bash
agent-workstream remote setup [-p port] [-l user] [-i key] [-J jump] [--accept-new] [--binary path] [--no-bridge] myhost
```

**Spreading agents across machines.** Each host's card shows its capacity: CPUs, load, free memory, and how many sessions the dashboard runs there. The **Environment** list in *New Claude session* shows how busy each host is ("2 agents · 35% CPU busy"), or *unreachable*, so you can start the next agent on the machine with room.

**Least privilege (recommended).** Give the dashboard its own key and restrict that key on the host in `~/.ssh/authorized_keys`, so it can do nothing except run the node:

```text
restrict,command="~/.local/bin/agent-workstream node --roots ~/src --hook-listen 127.0.0.1:7789" ssh-ed25519 AAAA... agent-workstream
```

A restricted key cannot copy files, so the dashboard cannot install or update the host with it. The install reports this. Update such hosts with `agent-workstream remote setup` and an unrestricted key.

The systemd service has no ssh-agent. Use a key without a passphrase that is restricted as above, or set `SSH_AUTH_SOCK` in `~/.config/agent-workstream/env`. `AGENT_WORKSTREAM_SSH` selects a different ssh client.

**Verified here** with a throwaway `sshd` on a localhost port and the forced-command key above:
- Discovery over SSH, including SDK history from the host.
- A Haiku session started on the host. Its `Bash: touch` approval was allowed and the file was created.
- A duplicate decision was refused with 409.
- A start in `/etc` was refused with 403.
- Resuming a live terminal session was refused with 409.
- After *End*, the session moved to history.

### Other agent-workstream instances (peers)

A second agent-workstream, running as its own service on another machine, can be mirrored into this dashboard. It can also be controlled from here, if it allows that. The other instance keeps its own sessions and applies its own approved roots, permission-mode limits, and duplicate and expiry checks. This dashboard mirrors the state and forwards your actions. Mirrored ids are prefixed `peer:<id>:`.

- **Encryption and identity.** Peers use mutual TLS 1.3. Each instance has a self-signed ECDSA P-256 certificate in `~/.config/agent-workstream/peer/` (private key mode 0600). Each side pins the other's SHA-256 fingerprint, so no certificate authority is trusted. The peer listener rejects:
  - plain HTTP
  - TLS 1.2
  - a client without a certificate
  - a certificate that is not allowed
- **Opt-in on both sides.** The other instance must allow this dashboard's fingerprint, and this dashboard must pin the other's. Allowed instances are read-only unless you also grant *control*. Control lets them start or resume sessions in that instance's environments, send messages, interrupt and answer prompts. Grants are checked again on every request, so revoking one takes effect at once.
- **No chains or loops.** An instance never re-exports sessions it mirrors from its own peers. It also refuses to relay control through more than one hop.
- **Freshness.** While a tab is open here, the dashboard follows the peer's change stream. Otherwise it polls every 60 s. When the peer becomes unreachable, its sessions show *stale* and cannot be controlled. Reconnection backs off from 5 s to 5 min. Session detail and transcripts are read from the peer when you open them.
- **Idle cost** measured here with one peer configured: about 0.07% CPU on each side.

**Pair two instances with a PIN (recommended):**

A first install turns the peer listener on (`0.0.0.0:7790`; `--no-peer` to opt out). An instance with the listener on a network address advertises itself on the local network with multicast DNS (service `_agent-workstream._tcp`), handled inside agent-workstream; no system mDNS daemon is needed.

1. On one instance, open Settings → Remote and choose **Allow pairing** (or run `agent-workstream peer pairing --control`). It shows a 6-digit PIN for 5 minutes. Untick *may control sessions here* to give the other instance view access only.
2. On the other instance, open Settings → Remote. It appears under **Nearby**. Choose **Pair…** and enter the PIN (or run `agent-workstream peer pair <name or host:port> <PIN> --control`). If it is not listed (another subnet, a VPN, or WSL with NAT networking), use *Pair by address*.
3. Both instances now pin each other's certificate and mirror each other. Each dashboard shows the other's sessions and environments, and can start and control agents there if the other side allowed control. If one instance has no peer listener on a network address, the pairing is one way: it mirrors the other but is not mirrored.

How the PIN is protected:

- Being found grants nothing. The mDNS record carries the name, version, port, fingerprint and whether pairing is open, none of which is secret. `AGENT_WORKSTREAM_NO_DISCOVERY=1` stops advertising.
- Outside a pairing window, unknown certificates are still refused during the TLS handshake. During one, they reach only the two pairing endpoints.
- The PIN is never sent. The instances run SPAKE2 (RFC 9382) over edwards25519, bound to both TLS certificate fingerprints, so an eavesdropper learns nothing and a man in the middle with its own certificate cannot complete the exchange. Each attempt is one online guess.
- The PIN works once: a successful pairing closes the window, and so do 3 attempts or 5 minutes. Opening a window, like any grant, is possible only on the loopback address, and the PIN is shown only there.
- Revoke a paired instance under *Allowed to connect here*, and stop mirroring it under *Mirrored here*, as for instances added by fingerprint.
- A firewall must let in TCP 7790 (peers) and UDP 5353 (mDNS) for discovery and pairing on the local network. WSL 2 passes multicast only with `networkingMode=mirrored` in `%UserProfile%\.wslconfig`; otherwise pair by address over a tunnel.

**Pair two instances by fingerprint:**

1. On the machine to be mirrored (the "box"), turn on the peer listener. Add `AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790` to `~/.config/agent-workstream/env`, or use an address on a VPN such as Tailscale. Then restart the service.
2. Print each instance's fingerprint by running `agent-workstream peer id` on both machines. Compare them over a channel you trust.
3. On the box, allow this dashboard. Use Settings → Remote → *Allowed to connect here*, or run:

   ```bash
   agent-workstream peer allow <laptop fingerprint> --name laptop [--control]
   ```
4. On this dashboard, add the box. Use Settings → Remote → *Mirrored here*, or run:

   ```bash
   agent-workstream peer add box box.example:7790 <box fingerprint> --name "Build box"
   ```

   Then click *Test connection*.

Only the peer port needs to be reachable. The dashboard UI stays on loopback on both machines. If the box is behind NAT, reach its peer port over a VPN or an SSH tunnel (`ssh -L 7790:127.0.0.1:7790 box` and add the peer as `127.0.0.1:7790`). The pinned fingerprint still authenticates the instance at the other end.

**SSH host or peer?**
- Use an **SSH environment** when you can SSH to the machine and it does not need its own dashboard.
- Use a **peer** when the machine runs agent-workstream anyway, with its own hooks, history and approvals, or when SSH access is not available.

They combine: a peer's SSH hosts appear here through the peer.

**Verified here** with two instances on one machine, paired with the CLI as above:
- The peer listener refused plain HTTP, TLS 1.2, a client without a certificate and an unknown certificate. It answered the allowed one.
- This dashboard mirrored the peer's local and demo sessions, with liveness and pending prompts.
- A prompt was allowed through the peer, and the duplicate was refused with 409.
- A session was started on the peer's environment, and its question was answered.
- When the peer was stopped, its sessions went stale within 2 s. They recovered within 5 s of the restart.
- `TestPeersMutualTLS` covers these cases without a network:
  - wrong pin
  - unknown client
  - read-only versus control
  - start outside roots
  - revocation
  - removal

### MCP server: the dashboard as Claude Code tools

`agent-workstream mcp` is a Model Context Protocol server over stdio. It gives any Claude Code session the assistant panel's tools. Add it once:

```bash
claude mcp add --scope user agent-workstream -- ~/.local/bin/agent-workstream mcp
```

Settings → Claude shows this command with the right path. The server finds the running dashboard through `~/.local/share/agent-workstream/api.json`. The dashboard writes that file at start-up with its loopback URL and a local API token, readable only by you. To point it elsewhere, use `--url` and `--token` (or `AGENT_WORKSTREAM_URL` and `AGENT_WORKSTREAM_TOKEN`).

| Tool | Does |
|---|---|
| `focus`, `search`, `get_item`, `item_actions` | Read the focus queue, find and read tickets, epics, projects and PRs |
| `list_agents`, `get_agent` | Agent sessions on every machine, with pending requests and recent transcript |
| `checkouts`, `environments` | Where agents can run: checkouts, allowed roots, host capacity |
| `start_agent`, `message_agent`, `interrupt_agent`, `end_agent`, `answer_request` | Control dashboard-run agents |
| `run_item_action`, `sync` | Change a ticket in its provider; refresh sources |
| `ui_state`, `ui_open`, `ui_select_workspace`, `ui_search`, `ui_notify` | See what the open dashboard shows, and drive it |

`ui_*` tools act on dashboard tabs that are open and visible. When none is open, they say so.

### Clearing cached session content

Settings → Claude → *Clear cached session content* deletes these:
- stored transcripts
- last outputs
- the inputs of requests that have been decided

Transcripts are kept only for sessions the dashboard hosts, at most 400 entries per session. Each entry is limited to 8 KB.

## Network access

The installer sets `AGENT_WORKSTREAM_ADDR=0.0.0.0:7788`, so the main UI listens on every interface, on one port:

| Client | Protocol | Sign-in |
|---|---|---|
| This machine, via `127.0.0.1` / `localhost` | HTTP (or HTTPS) | none |
| Any other device | HTTPS only: plain HTTP gets a redirect to `https://` on the same port and no content | password |

To keep the dashboard on this machine only, set `AGENT_WORKSTREAM_ADDR=127.0.0.1:7788` (or re-run the installer with `--no-lan`). `AGENT_WORKSTREAM_LAN_LISTEN` can still add network access on a separate port while the main address stays on loopback.

- **Encrypted.** Only TLS 1.3. Plain HTTP and older TLS versions are refused. By default the certificate is self-signed and generated in `~/.config/agent-workstream/web/`, for the host name, `<host>.local` and the machine's addresses. Browsers warn about it once: check that the fingerprint they show matches the one in Settings → Network access, or in the log line `network listener`. To use your own certificate, set `AGENT_WORKSTREAM_TLS_CERT` and `AGENT_WORKSTREAM_TLS_KEY`.
- **Password sign-in.** Set the password with `agent-workstream web-password` or in Settings → Network access on the loopback address. It must be at least 12 characters and is stored as a PBKDF2-SHA256 hash (600,000 iterations). Until a password is set, nobody can sign in over the network. Setting a new password signs every browser out, including from the CLI while the service runs.
- **Sessions.** Signing in sets a `__Host-` cookie (`Secure`, `HttpOnly`, `SameSite=Strict`) that lasts 30 days. The database stores only its hash. *Sign out* ends it.
- **Brute force.** Sign-in is refused for 15 minutes after 5 failures from an address, or 30 failures overall. At most 2 passwords are checked at once; further attempts get HTTP 429. Every attempt is audited.
- **Same protections as loopback.** Writes still need a same-origin `https` `Origin` header and the `X-Agent-Workstream` header. Requests whose `Host` is not this machine's name or address are refused (add others to `AGENT_WORKSTREAM_ALLOWED_HOSTS`). HSTS is sent.
- **Kept local.** Claude hooks, changing the password and granting peers control are accepted only on loopback.
- **Turning it off.** Re-run the installer with `--no-lan`, or set `AGENT_WORKSTREAM_ADDR=127.0.0.1:7788` in `~/.config/agent-workstream/env` and restart the service. A host firewall can narrow it further, for example to your LAN.

Anyone who signs in can do everything the dashboard can: answer Claude prompts, start sessions in approved roots and, if allowed, change Shortcut, GitHub and Notion. Use a strong password.

## Changing Shortcut, GitHub and Notion

With changes allowed for a provider, the item drawer shows an **Actions** section, built from the record's current state at the provider:

| Provider | Actions |
|---|---|
| Shortcut story | Move to a state of its workflow; make me / remove me as owner; comment (epics: comment) |
| GitHub pull request | Comment; approve or request changes (not on your own PRs); request reviewers; mark a draft ready; re-run failed workflow jobs for the head commit; merge (squash, merge or rebase) |
| Notion project | Set the mapped status property (status or select); comment |

How changes are kept safe:

- **Explicit and confirmed.** Nothing changes unless you press an action and confirm it. Merge needs a second, typed confirmation. There are no automatic writes and no bulk actions.
- **No lost updates.** Each action carries the state you saw (story state, owners, head commit, Notion `last_edited_time`). If the record changed in the meantime, the action is refused with a conflict (HTTP 409) and the actions are reloaded. A merge also passes the head SHA to GitHub, which refuses it if new commits were pushed.
- **Scoped.** Only records of this workspace's configured repositories, Shortcut workspace and Notion data sources can be changed; ids are validated before any request.
- **Never retried blindly.** A failed write is reported, not retried, because it may have been applied. Only rate-limit refusals are retried.
- **Audited.** Every change and every refused change is written to the `audit` table (comment text is not; only its length). The provider is re-synced afterwards so the dashboard shows the result.

Demo workspaces apply changes to their in-memory fixtures only.

### Signing in with OAuth

For GitHub and Notion, OAuth uses an app that **you** register, so no third party holds a client secret for your data. For Shortcut the dashboard registers itself as a public client (no secret exists). Its tokens go into the same sealed store as pasted tokens, are never sent to the browser, and are renewed automatically shortly before they expire. If a provider refuses a token, the dashboard renews it once and retries. If renewal is impossible (the grant was revoked, or not used for months), the sync error says to sign in again.

**GitHub (device flow).** Nothing on GitHub needs to reach this machine, so this works over SSH, from the network UI, or from `agent-workstream setup`.

1. Create a **GitHub App** (recommended: Settings → Developer settings → GitHub Apps → New). A callback URL is not used; enter any URL you own. Under *Identifying and authorizing users*, tick **Enable Device Flow**. Give it repository permissions: *Pull requests*, *Contents*, *Metadata*, *Actions*, *Checks*, *Commit statuses* (read); for changes, *Pull requests* and *Actions* (write), and *Contents* (write) to merge. Install it on only the repositories this workspace tracks. A user token can never do more than both the app and you can.
   Or create an **OAuth App** with device flow enabled. It asks for the `repo` scope, which covers all your repositories, so prefer the GitHub App.
2. In the setup dialog, open **Sign in with GitHub**. Enter the app's *Client ID* (not secret, no client secret needed) and its type, then **Sign in with GitHub**. Open the link shown, enter the code, and approve. GitHub App tokens last 8 hours and are renewed with a single-use refresh token, valid for 6 months.

**Notion (authorization code).** Notion sends the browser back to the dashboard.

1. Create a **public integration** at notion.so/profile/integrations, with the capabilities from the table above. Note its *OAuth client ID* and *client secret*.
2. Add the redirect URI that the setup dialog shows, exactly, for example `http://127.0.0.1:7788/oauth/notion/callback` on this machine or `https://<host>:7788/oauth/notion/callback` over the network. Register each address you sign in from.
3. In the setup dialog, open **Connect with Notion OAuth**, enter the ID and secret, and **Connect Notion**. In Notion, pick only the databases the workspace uses. The client secret is sealed in the store, because every renewal needs it.

**Shortcut (authorization code with PKCE).** Nothing to register by hand.

1. In the setup dialog, tick **Allow the dashboard to make changes in Shortcut** first if you want changes, then **Sign in with Shortcut**.
2. The first time, the dashboard registers itself with Shortcut's authorization server (dynamic client registration). Shortcut approves only loopback redirect addresses, so the callback is always this machine's, e.g. `http://127.0.0.1:7788/oauth/shortcut/callback`. Signing in on this machine completes by itself. From another device (the network address), Shortcut sends that tab to the loopback address, which the device cannot open: copy the tab's whole address and paste it into the dialog. The code in it is useless without the PKCE verifier, which never leaves the server.
3. Approve access in Shortcut. The dashboard asks for `read`, plus `story-write` and `comment-write` only when changes are allowed, never `write` or `admin`. The PKCE verifier stays on the server. Tokens are sent to the REST API as `Authorization: Bearer` and renewed automatically.

Shortcut documents only API tokens for its REST API; its OAuth server is the one its MCP server uses. If Shortcut's API refuses the OAuth token, the sign-in fails at the identity check with nothing stored, and an API token still works.

The redirect back carries no sign-in cookie (it comes from notion.com or shortcut.com, and the cookie is `SameSite=Strict`). It is accepted only with the single-use `state` that the dashboard issued to a signed-in user less than 10 minutes before. In a terminal, `agent-workstream setup` prints the Notion address, then asks you to paste the address the browser lands on.

### Credential storage

`AGENT_WORKSTREAM_SECRETS` (in `~/.config/agent-workstream/env`) chooses where tokens are kept:

- `file` is what the installer sets, because the service starts at boot, before a desktop login could unlock the keyring.
- `auto` (the default without the installer): the desktop keyring through the Secret Service (GNOME Keyring, KWallet) when it is available and unlocked, otherwise `file`.
- `keyring`: always the desktop keyring. The database holds only a marker.
- `file`: AES-256-GCM in the database, under a random key in `~/.config/agent-workstream/secret.key` (mode 0600; refused if other users can read it). Each ciphertext is bound to its workspace and provider. A copy of the database alone does not reveal the tokens.

Tokens stored in plain text by earlier versions are sealed automatically at start-up. If the service runs where the keyring stays locked (no graphical login, for example on a server or before you log in), use `file`, so the service can read tokens at boot. `agent-workstream doctor` shows which store is in use.

## Permissions and security

- **Network clients need HTTPS and a password.** Only connections from loopback are served without a sign-in. Every other client must use TLS 1.3 and sign in; plain HTTP from them gets only a redirect (see [Network access](#network-access)). Requests with an unexpected `Host` header are rejected (DNS-rebinding protection).
- **Browser writes** require a same-origin `Origin` header and an `X-Agent-Workstream` header. A cross-site page cannot send them without a CORS preflight, which the server never grants.
- **Content Security Policy:** `default-src 'self'`, with no inline script and no framing.
- **Hooks** authenticate with a random per-install token, compared in constant time.
- **The MCP server** calls the API with a second random token (`Authorization: Bearer`), accepted on loopback only. It is stored in `~/.local/share/agent-workstream/api.json`, readable only by you. The browser-driving endpoint accepts a fixed list of navigation actions, not script. The assistant runs read and navigation tools without asking; every tool that changes agents or tickets needs your approval in the panel.
- **Tokens** are sealed in the desktop keyring or encrypted in the database (see [Credential storage](#credential-storage)) and are never returned to the browser. They are validated with the provider before they are stored. Diagnostics redact them, and errors containing a token are scrubbed.
- **Provider changes** are off per provider until you allow them, need an explicit confirmed action, are refused on conflicting state, and are audited (see [Changing Shortcut, GitHub and Notion](#changing-shortcut-github-and-notion)).
- **Agent operations** apply only to sessions the dashboard registered and roots you approved. There is no general-purpose shell or command endpoint.
- **Remote hosts** are reached only over SSH, which encrypts and authenticates the traffic. Host keys are checked and forwarding is disabled. The remote node runs a fixed set of operations, and the host can restrict it further with a forced command and `--roots`. SSH targets entered in the browser are validated against a strict character set, so they cannot inject ssh options or shell syntax.
- **Peers** use mutual TLS 1.3 with both certificates pinned. The peer listener is on by default for a first install made with `scripts/install.sh` (`--no-peer` to opt out) and otherwise off. It is the only thing that may bind a non-loopback address, and it serves only the peer API to allowed fingerprints, plus the two pairing endpoints while a PIN is shown. Peers are read-only unless granted control, and the owning instance re-checks every action.
- **Audit log.** Session starts, decisions, link changes, hook installs, secret updates and provider changes are recorded in the database `audit` table. Entries are kept for 30 days.
- **Old history** is pruned once a day: sessions with no live evidence and no update for 30 days (with their requests and transcript), and tickets, PRs and records the provider dropped more than 30 days ago. Links you made or rejected are kept.

## Performance

The figures below come from `agent-workstream bench`. It runs the real HTTP server in-process on a reproducible fixture of 1,000 tickets, 100 projects (50 epics and 50 Notion records), 250 PRs and 25 session records. One SSE client stays connected throughout, so the "visible tab" poll rate applies and background sync is enabled.

```bash
go build -o bin/agent-workstream ./cmd/agent-workstream
./bin/agent-workstream bench --idle 5m --switches 300 --out docs/benchmark.md
```

Measured results are in [docs/benchmark.md](docs/benchmark.md) and repeated here:

- Date: 2026-12-03T18:05:31Z
- Machine: mini-tower, Intel(R) Core(TM) i5-4440 CPU @ 3.10GHz, 4 CPUs, linux/amd64, Go go1.27.1
- Command: `agent-workstream bench --idle 5m0s --switches 300`
- Fixture (synap-demo): 1000 stories, 50 epics + 50 Notion projects, 250 PRs; 25 fixture session records (+1 discovered live on this host, also polled)
- Sync: fixture connectors on their normal schedule; Claude discovery polls `claude agents --json` every 15 s (watched-tab rate)

| Metric | Target | Measured | Result |
|---|---|---|---|
| Steady-state server RSS | < 75 MiB | 28.2 MiB (max during idle 28.2 MiB) | pass |
| Idle CPU, server process, 5m0s, sync on | < 1% of one core | 0.173% | pass |
| Workspace switch p95 (warm) | < 250 ms | 0.36 ms (p50 0.19 ms, max 24.63 ms) | pass |

Reported separately (not in the server budget):

- Cold overview builds (cache miss): 29.0 ms, 1.1 ms, 25.3 ms
- Active sync of all 6 sources (fixture connectors): 107ms wall, 120ms CPU
- Integration subprocesses during idle (claude agents --json polls): 16 launches, 3610 ms CPU (children), 1.203% of one core
- Agent SDK bridge launches: 1 (started only on demand)

Integration overhead is reported separately and is not part of the server budget: `claude agents --json` takes about 0.2 s of CPU per poll and runs once per poll interval, and the Node bridge runs only while sessions are hosted. Live diagnostics are under Settings → Diagnostics: RSS, heap, spawn count, spawn CPU and bridge RSS.

## Troubleshooting

| Symptom | Fix |
|---|---|
| Page says "host not allowed" (421) | On this machine, open `http://127.0.0.1:7788`. From another device, use the machine's host name, `<host>.local` or one of its addresses. To use another name (a DNS alias, say), set `AGENT_WORKSTREAM_ALLOWED_HOSTS=name:port` in the env file. |
| "Local discovery unavailable" | `claude` was not found by the service, or it is too old for `claude agents --json`. Run `systemd-run --user --wait --pipe -p EnvironmentFile=$HOME/.config/agent-workstream/env ~/.local/bin/agent-workstream doctor`, then fix `AGENT_WORKSTREAM_CLAUDE` or `PATH` in the env file. |
| "Agent SDK bridge not installed" | Install Node and rerun `./scripts/install.sh`, or set `AGENT_WORKSTREAM_NODE`. |
| `the desktop keyring is locked` | Tokens were stored in the keyring, which is locked now. Log in to the desktop, or set `AGENT_WORKSTREAM_SECRETS=file` in the env file and run `agent-workstream setup` again. |
| GitHub chip shows `no credentials configured` | The service cannot see your shell's `GH_TOKEN`. Paste a token in Settings, or run `gh auth login` so `gh auth token` works for the service. |
| A session is "last seen running · stale" | There is no live evidence: it ended, or discovery or hooks stopped reporting. That is expected and deliberate. |
| Workspace trust error when Claude starts a session | Claude Code asks for workspace trust once per directory. Run `claude` in that directory once and accept the prompt. |
| Hooks show "no events received" | Install the hooks, then start a new Claude session (running sessions read settings at start). |
| Sync errors | The banner and source chips show the redacted error and the last success time. Cached data stays visible. |

Logs are in the journal (`journalctl --user -u agent-workstream`). They never contain tokens.

## Development

```bash
go test ./...                                    # unit and acceptance tests (no network)
go run ./cmd/agent-workstream serve --demo --db /tmp/dev.db
(cd bridge && npm install)                       # for SDK control from a source checkout
```

Layout:

| Path | Contents |
|---|---|
| `cmd/agent-workstream` | Entry point: `serve`, `bench`, `doctor`, `paths` |
| `internal/core` | Data model, link resolution, next-action rules, queue ordering |
| `internal/store` | SQLite persistence |
| `internal/connectors` | Shortcut, GitHub and Notion: sync and explicit writes, plus demo fixtures |
| `internal/vault` | Credential sealing: desktop keyring or AES-256-GCM with a 0600 key file |
| `internal/claude` | Discovery, liveness, hooks, Agent SDK bridge manager, demo driver |
| `internal/app` | Sync scheduler, overview, detail, search, SSE hub |
| `internal/web` | HTTP API and embedded UI (`static/`: vanilla JS and CSS, about 80 KB) |
| `bridge/` | Node Agent SDK bridge |
| `docs/` | Capability spike notes and benchmark results |

### Releasing

Releases are made by [release-please](https://github.com/googleapis/release-please) from [Conventional Commits](https://www.conventionalcommits.org/):

- Every commit on `master`, and every pull request title (pull requests are squash-merged), is `type: subject`, for example `feat: add a reconnect button for peers`. The types are `feat`, `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`, `revert` and `style`. CI checks pull request titles.
- release-please keeps a `chore: release X.Y.Z` pull request open with the changelog so far. Before 1.0, `feat` bumps the minor version and `fix` the patch.
- Merging that pull request tags the release. The release workflow runs lint and tests, builds `agent-workstream_<tag>_<os>_<arch>.tar.gz` for linux and darwin on amd64 and arm64 (`make dist`), attests them and attaches them with `checksums.txt`.
- A failed build can be re-run from the Actions tab (workflow **release**, with the tag).

`make lint`, `make test` and `make dist VERSION=v0.0.0` run the same checks locally.
