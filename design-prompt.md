# Build a local workstream dashboard

Build a single-user web app that gives me one place to see what I am working on, what is next, what needs my attention, and what my Claude agents are doing. Run the server on Linux and make the browser the interface for everyday use, including setup after installation, workspace switching, status review, and agent interaction wherever supported. Deliver a working application and installation instructions.

## What I need to see

Make the default overview answer these questions at a glance. Carry the selected workspace and workstream into relevant views and persist my selection. Provide an All workspaces view and make switching possible in one click or with a keyboard shortcut.

| View | What it shows |
|---|---|
| Active projects and tickets | Active Shortcut stories and their epics, plus linked Notion project pages or configured project records. Show status, owner, and recent meaningful activity. |
| Next tickets | A ranked queue of ready work, seeded from configured Shortcut states, ownership, and priority. Let me pin, reorder, and defer items locally. |
| Next projects | A separate ranked queue of upcoming projects from configured Shortcut epics and Notion sources. Let me order this queue independently of tickets. |
| Needs attention | Blocked tickets, dependencies, outstanding review requests, CI failures, merge conflicts, and Claude prompts awaiting a reply or approval. Show who can act, why it surfaced, and the action or source link. |
| Agents on tracked work | Latest known status, environment, repo/worktree, linked ticket or PR, activity time, and pending input. Show child agents under their parent when the provider exposes them. |
| Other agents | All discovered sessions without a ticket or project link, including unrelated work and ad hoc sessions. Let me link one manually or leave it unlinked. |

Give each ticket a detail view with its tracked dependencies, linked notes, all PRs, related agent sessions, and the next required action when supported by the evidence. Distinguish opening a PR, requesting a review, responding to change requests, fixing CI, and being ready to merge. Use current head checks and review requirements when available. Attribute actions to me, another person, or an unknown owner. Keep a visible distinction between confirmed, inferred, and stale status.

## Workspaces and workstreams

A workspace groups integration accounts, repositories, Notion sources, and execution environments. A workstream is an individual project or ongoing area within a workspace. An execution environment identifies the host or runner, Claude profile, and allowed checkout roots. Keep host, repository, branch and worktree identities distinct so two checkouts of the same repository remain distinguishable. The same dashboard should handle multiple workspaces and worktrees from day one. Support the primary Linux host first, then make additional authorised hosts or runners opt-in when supported. Show where each agent is running and whether its environment is reachable.

For my initial Synap setup, use configurable defaults for Shortcut owner `egmacke`, the Development workflow, and GitHub repository `SynapLearning/synap`. Let me map real workflow states, identities, repo/worktree roots, and Notion data source properties in the browser. Resolve links from provider IDs and explicit relationships first, then from verified story references in branch names, PRs or notes. Treat ambiguous matches as suggestions and preserve my manual links across syncs. Use provider and workspace scope in record identities and deduplicate items displayed in the combined view.

## Integration behaviour

| Source | Responsibilities |
|---|---|
| Shortcut | Use the documented API for stories, epics, workflow states, owners and dependency links. Use this source for ticket status and ownership. |
| Notion | Read configured project data sources and linked pages. Map their properties explicitly. Avoid a workspace-wide crawl. Let me explicitly map overlapping Notion and Shortcut project records so they appear together. |
| GitHub | Read scoped PRs, review requests and decisions, check results, draft and merge state, and branch/head identity. Support several PRs for one ticket and stacked PRs with a branch base other than the default branch. |
| Claude | Discover sessions, surface reliable status and pending input, and expose each available browser control. Follow the capability checks below. |

Use documented interfaces, paginated reads, incremental sync where supported, timeouts and rate-limit backoff. Keep working from the last good local snapshot during service outages, with per-source refresh controls and visible last-success timestamps. Persist local preferences, links and queue ordering in SQLite or an equivalently lightweight embedded store. Make Shortcut, Notion and GitHub read-only for the first release. Queue changes affect the dashboard only. Provide demo fixtures so I can install and explore the app without credentials.

## Claude session discovery and interaction

Treat coverage of every agent associated with my Claude account as the goal. Verify discovery, live status, read and control capabilities independently for local interactive and background Claude Code, app-started sessions, subagents, cloud/web sessions, and sessions on other machines. Report what each configured host, profile and provider exposes. Make unavailable account-wide coverage and stale or unknown status visible in the app.

- Start local discovery with the documented `claude agents --json` interface where available. Feature-detect it per installation and bound its execution time and polling frequency. Check Claude Code hooks for lower-latency lifecycle, permission, and subagent signals where supported. Use official SDK session enumeration for history if needed. Require positive live evidence before showing an old session as running. Monitor visible sessions started outside the dashboard, including sessions in untracked workstreams.
- In the browser, show recent output or practical status, pending questions and approvals, and the session’s working directory and source. For sessions the app can control, let me send a follow-up, answer a question, accept or reject a specific approval, and interrupt or resume where supported. Prove a browser round trip for at least one supported session launched or resumed from an allowed worktree. Keep discovery independent of app-launched sessions.
- Prefer documented CLI, SDK or hook integration. Check whether an existing session has a supported control path before enabling actions. Never open a competing live writer against the same session. For an existing session reachable through Claude Code Remote Control or a cloud session URL, offer a browser handoff when native control is unavailable. Show unsupported actions and why. Use Claude Code cloud and Claude Managed Agents as distinct capabilities and enable the latter only if I have configured it. For remote hosts, support explicitly enrolled hosts or official connections only. Avoid private endpoints, browser cookie capture, and assumptions about account-wide access.
- Track running, waiting for input, waiting for approval, idle, completed, failed, stopped and unknown where observable. Preserve the original status and observation time. Correlate responses with the originating session and specific pending request, reject expired or duplicate decisions, and display confirmed outcomes. Require an explicit user decision for approval and keep configured Claude permission controls in effect. A failed integration must leave the original Claude interaction path usable.

## UI

Use a modern technical dashboard style with a compact workspace and workstream switcher, crisp typography, dark and light themes, a neutral palette with a restrained accent, and clear status labels. Use monospace for IDs, branches, paths and timestamps where it improves scanning. Put Needs attention near the top and provide a ticket or session detail panel that preserves my place in the overview. Include fast search across tickets, projects, PRs and Claude sessions. Make it usable with a keyboard, use visible focus states, and give status a text label in addition to colour. Keep long lists and transcripts smooth and respect reduced-motion preferences.

## Runtime, installation and performance

Choose the language and framework that are easiest to build and maintain while meeting the performance targets. Prefer one lightweight server process serving the browser assets, an embedded database, and a small client bundle. Keep agent processes out of the dashboard’s baseline budget and report any integration subprocess overhead separately. Avoid requiring Docker, an external database, a job broker or a separate frontend runtime in normal operation.

- Use indexed local reads, incremental background refresh, bounded concurrency and caches. Avoid frequent process spawning and filesystem-wide scans. Coalesce browser updates using server-sent events or equivalent where worthwhile. Keep transcript reads lazy and bounded. Avoid continuous animation and work when the browser tab is hidden.
- Treat these as initial benchmarks to measure on a stated Linux machine using a reproducible fixture of 1,000 tickets, 100 projects, 250 PRs and 25 session records. Target under 75 MiB steady-state server RSS, below 1% of one CPU core averaged over five idle minutes with sync enabled, and p95 under 250 ms for a workspace switch against warm cached data. Include bounded poll and sync overhead in the benchmark, and report active sync and process-launch costs separately. Report measured values and any misses.
- Provide a simple Linux install and a systemd user unit with restart-on-failure, logs available via journalctl, stable XDG config/data paths, and documented install, update and uninstall commands. Explain how to enable startup at login and how to enable boot before login via systemd lingering where desired. Run with the user’s permissions so configured worktrees and Claude profiles can be accessed. Verify the service can locate dependencies and authentication outside an interactive shell. Normal operation should require zero terminal interaction after bootstrap, with a browser handoff wherever a provider supports one.
- Bind to loopback by default. Keep tokens on the server, redact credentials and sensitive output from diagnostics, and use least-privilege integration scopes. Validate origins and protect browser writes and streaming controls. Restrict agent operations to registered sessions and approved roots. Avoid exposing a general-purpose shell. Scope transcript access and retention to the selected installation and give me a way to clear cached session content.

## Delivery and acceptance

1. First verify Claude’s supported interfaces with a small spike. Record a capability matrix showing what is observed, controllable, and available via browser handoff by session type. Build a working vertical slice alongside it using demo data.
2. Deliver the dashboard, browser configuration, local persistence, live connectors, local agent discovery and a supported browser control path. Include source code, demo mode, service installer, and a short README covering setup, permissions, coverage, performance measurements and troubleshooting.
3. Verify that I can switch between two workspaces and multiple workstreams, see active work and separate ticket/project queues, and keep local priorities after a restart. A blocked story with multiple PRs should show the right blocker, CI or review issue and responsible person.
4. Verify both a linked local agent and an externally started unlinked agent appear where expected. Demonstrate a supported waiting-for-input and approval flow from the browser, including the outcome and handling of duplicate or expired requests. Verify that a stale session is never shown as confirmed live.
5. Verify that failed or unauthorised connectors leave cached data usable, starting the service relaunches the dashboard with saved configuration, and the resource figures come from a reproducible benchmark. Report any live validations blocked by missing accounts or credentials.

Start with these official references, then verify the versions and features available during implementation.

- [Claude Code agent view and session CLI](https://code.claude.com/docs/en/agent-view)
- [Claude Code hooks](https://code.claude.com/docs/en/hooks)
- [Claude Agent SDK session management](https://code.claude.com/docs/en/agent-sdk/sessions)
- [Claude Code Remote Control](https://code.claude.com/docs/en/remote-control)
- [Claude Code cloud sessions](https://code.claude.com/docs/en/claude-code-on-the-web)
- [Claude Managed Agents session operations](https://platform.claude.com/docs/en/managed-agents/session-operations)
- [Shortcut REST API](https://developer.shortcut.com/api/rest/v3)
- [Notion data source queries](https://developers.notion.com/reference/query-a-data-source)
- [GitHub pull requests API](https://docs.github.com/en/rest/pulls/pulls)

