# Claude interface spike (2026-12-03)

This note records the Claude interfaces checked before building the dashboard. The environment was Ubuntu 24.04 (kernel 7.0), Claude Code 2.1.335, `@anthropic-ai/claude-agent-sdk` 0.3.335 and Node 26.4.

## Findings

### `claude agents --json [--all] [--cwd]`

The command exists, is documented in the agent view docs and works without a terminal. It took about 0.2 s of wall time per call on this machine.

Fields:

| Field | When present |
|---|---|
| `pid`, `cwd`, `kind` (`interactive` or `background`), `startedAt`, `sessionId`, `name`, `status` (`busy`, `waiting` or `idle`) | Observed on this machine |
| `id` and `state` (`working`, `blocked`, `done`, `failed`, `stopped`) | Background sessions only, according to the docs |
| `waitingFor` | When `status` is `waiting`. Values include `permission prompt`, `input needed`, `sandbox request`, `worker request` and `dialog open`. |

There is no field for a remote or cloud URL. The dashboard uses this command for discovery and live status.

### Hooks

Hooks support `type: "http"` handlers with `url`, `headers`, `allowedEnvVars` and `timeout`.

- **Failures are non-blocking by default**, so a dashboard outage never blocks Claude.
- **The endpoint returns `{}`**, which means "no decision": Claude's normal permission flow continues.
- **Remote Control id:** `CLAUDE_CODE_BRIDGE_SESSION_ID` (the Remote Control session id) can be interpolated into a header through `allowedEnvVars`. The dashboard derives `https://claude.ai/code/<id>` from it as a browser handoff link. This derivation is inferred from the docs; the docs say the id is the URL path segment.
- **Verified:** `claude -p --settings <hooks.json>` sessions started outside the dashboard appeared through hooks. Their last message was captured, and they were marked stopped on `SessionEnd`.

### Agent SDK

The SDK provides these session controls:

| Feature | Used for |
|---|---|
| `query()` with streaming input | Follow-ups |
| `canUseTool` | Per-request allow or deny, and `AskUserQuestion` answers through `updatedInput.answers` |
| `interrupt()` | Interrupting a turn |
| `resume` | Resuming a session |
| `settingSources: ['user','project','local']` | Keeping the user's permission rules in effect |
| `listSessions()` | Local history |

**Verified round trip:** a Bash approval was allowed and the file was created, a duplicate decision was rejected, and a question was answered.

### Not used

| Interface | Reason |
|---|---|
| `~/.claude/sessions/*.json` | Private files that contain a peer token |
| Reading `/proc/<pid>/environ` | Not needed |
| Browser cookies | Not allowed |
| Private claude.ai endpoints | Not allowed |
| `--permission-prompt-tool stdio` with raw stream-json | The SDK is the documented wrapper for it |

### Cloud and web sessions

There is no documented API to list cloud or web sessions, so they are not discovered. `claude --cloud` and `--teleport` are terminal flows. The dashboard offers only a handoff to `claude.ai/code`.

### Remote Control

A Remote Control URL is shown in the terminal, and there is no CLI or JSON output that exposes it. The hook-header approach above is the only documented programmatic signal.

### Claude Managed Agents

Managed Agents are a separate API product that needs an API key. They are shown in the capability matrix as unconfigured and are not mixed with Claude Code cloud sessions.

### `--bg` in untrusted directories

`--bg` fails in an untrusted directory with "Workspace not trusted". The dashboard surfaces this error as is. The user has to accept workspace trust once per directory in Claude.

## Capability matrix

The matrix is reproduced in the README and shown live under Settings → Claude.
