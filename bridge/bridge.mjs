// agent-workstream Claude bridge.
//
// A small child process the Go server starts on demand. It drives Claude
// Code sessions through the official Claude Agent SDK and speaks
// newline-delimited JSON on stdin/stdout:
//
//   in : {op:"start", key, cwd, prompt, resume?, title?, permissionMode?, model?, env?,
//         mcpServers?, appendSystemPrompt?, allowedTools?}
//        {op:"rename", sessionId, title, cwd?, env?}   (as /rename; no reply)
//        {op:"send", key, text}
//        {op:"decide", key, requestId, behavior:"allow"|"deny", message?, updatedInput?}
//        {op:"interrupt", key}
//        {op:"close", key}
//        {op:"list", reqId, limit?}            (SDK session enumeration)
//   out: {ev:"ready", sdkVersion}
//        {ev:"started", key, sessionId, cwd, model, claudeVersion}
//        {ev:"state", key, state}              (running|idle|requires_action)
//        {ev:"output", key, kind, text}
//        {ev:"request", key, requestId, toolName, input, toolUseID}
//        {ev:"request_cancelled", key, requestId, reason}
//        {ev:"decision_ack", key, requestId, ok, error?}
//        {ev:"result", key, subtype, isError, text, costUsd}
//        {ev:"exited", key, error?}
//        {ev:"list", reqId, sessions, error?}
//
// The bridge never decides a permission itself: every can_use_tool call is
// forwarded to the dashboard and waits for an explicit decision. Claude's
// configured permission rules (settingSources) still apply before a prompt
// reaches canUseTool.
import { query, listSessions, renameSession } from '@anthropic-ai/claude-agent-sdk';
import { createInterface } from 'node:readline';
import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';

const sdkVersion = (() => {
  try {
    return JSON.parse(readFileSync(new URL('./node_modules/@anthropic-ai/claude-agent-sdk/package.json', import.meta.url))).version;
  } catch { return 'unknown'; }
})();

const out = (o) => process.stdout.write(JSON.stringify(o) + '\n');
const sessions = new Map(); // key -> {q, push, close, pending: Map<requestId,{resolve, input}>}

function inputQueue() {
  const buf = [];
  let wake = null;
  let closed = false;
  return {
    push(m) { buf.push(m); if (wake) { wake(); wake = null; } },
    close() { closed = true; if (wake) { wake(); wake = null; } },
    async *[Symbol.asyncIterator]() {
      while (true) {
        while (buf.length) yield buf.shift();
        if (closed) return;
        await new Promise((r) => { wake = r; });
      }
    },
  };
}

function userMessage(text) {
  return {
    type: 'user',
    message: { role: 'user', content: [{ type: 'text', text }] },
    parent_tool_use_id: null,
    origin: { kind: 'human' },
  };
}

function textOf(content) {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  return content.map((c) => {
    if (c.type === 'text') return c.text;
    if (c.type === 'tool_use') return `[tool ${c.name}] ${JSON.stringify(c.input).slice(0, 300)}`;
    if (c.type === 'tool_result') {
      const t = typeof c.content === 'string' ? c.content : textOf(c.content);
      return `[result${c.is_error ? ' error' : ''}] ${String(t).slice(0, 300)}`;
    }
    return '';
  }).filter(Boolean).join('\n');
}

async function start(cmd) {
  const { key } = cmd;
  if (sessions.has(key)) { out({ ev: 'exited', key, error: 'already controlled by this bridge' }); return; }
  const input = inputQueue();
  const pending = new Map();
  const s = { input, pending, q: null };
  sessions.set(key, s);
  if (cmd.prompt) input.push(userMessage(cmd.prompt));

  const canUseTool = (toolName, toolInput, { signal, toolUseID }) => new Promise((resolve) => {
    const requestId = randomUUID();
    pending.set(requestId, { resolve, input: toolInput });
    signal?.addEventListener('abort', () => {
      if (pending.delete(requestId)) {
        out({ ev: 'request_cancelled', key, requestId, reason: 'cancelled by Claude' });
        resolve({ behavior: 'deny', message: 'Request cancelled' });
      }
    }, { once: true });
    out({ ev: 'request', key, requestId, toolName, input: toolInput, toolUseID });
  });

  const options = {
    cwd: cmd.cwd,
    canUseTool,
    settingSources: ['user', 'project', 'local'],
    systemPrompt: { type: 'preset', preset: 'claude_code' },
    stderr: () => {},
  };
  if (cmd.resume) options.resume = cmd.resume;
  // A new session takes the title; a resumed one keeps its stored title, so
  // it is renamed once it starts.
  if (cmd.title && !cmd.resume) options.title = cmd.title;
  if (cmd.permissionMode) options.permissionMode = cmd.permissionMode;
  if (cmd.model) options.model = cmd.model;
  if (cmd.claudePath) options.pathToClaudeCodeExecutable = cmd.claudePath;
  if (cmd.env) options.env = { ...process.env, ...cmd.env };
  // The dashboard's own assistant gets the agent-workstream MCP server and
  // a note about where it runs; ordinary sessions never set these.
  if (cmd.mcpServers) options.mcpServers = cmd.mcpServers;
  if (cmd.appendSystemPrompt) options.systemPrompt = { ...options.systemPrompt, append: cmd.appendSystemPrompt };
  if (Array.isArray(cmd.allowedTools)) options.allowedTools = cmd.allowedTools;

  try {
    const q = query({ prompt: input, options });
    s.q = q;
    for await (const m of q) {
      if (m.type === 'system' && m.subtype === 'init') {
        out({ ev: 'started', key, sessionId: m.session_id, cwd: m.cwd, model: m.model, claudeVersion: m.claude_code_version, permissionMode: m.permissionMode });
        if (cmd.title && cmd.resume) rename({ sessionId: m.session_id, title: cmd.title, cwd: cmd.cwd, env: cmd.env });
      } else if (m.type === 'system' && m.subtype === 'session_state_changed') {
        out({ ev: 'state', key, state: m.state });
      } else if (m.type === 'assistant') {
        const t = textOf(m.message?.content);
        if (t) out({ ev: 'output', key, kind: m.parent_tool_use_id ? 'subagent' : 'assistant', text: t });
      } else if (m.type === 'user' && !m.isSynthetic) {
        const t = textOf(m.message?.content);
        if (t && t.startsWith('[result')) out({ ev: 'output', key, kind: 'tool', text: t });
      } else if (m.type === 'result') {
        out({ ev: 'result', key, subtype: m.subtype, isError: !!m.is_error, text: typeof m.result === 'string' ? m.result.slice(0, 4000) : '', costUsd: m.total_cost_usd });
        out({ ev: 'state', key, state: 'idle' });
      }
    }
    out({ ev: 'exited', key });
  } catch (e) {
    out({ ev: 'exited', key, error: String(e?.message || e).slice(0, 500) });
  } finally {
    for (const [requestId, p] of pending) {
      out({ ev: 'request_cancelled', key, requestId, reason: 'session ended' });
      p.resolve({ behavior: 'deny', message: 'Session ended' });
    }
    sessions.delete(key);
  }
}

function decide(cmd) {
  const s = sessions.get(cmd.key);
  const p = s?.pending.get(cmd.requestId);
  if (!p) { out({ ev: 'decision_ack', key: cmd.key, requestId: cmd.requestId, ok: false, error: 'no such pending request (expired or already decided)' }); return; }
  s.pending.delete(cmd.requestId);
  if (cmd.behavior === 'allow') {
    p.resolve({ behavior: 'allow', updatedInput: cmd.updatedInput ?? p.input });
  } else {
    p.resolve({ behavior: 'deny', message: cmd.message || 'Denied from dashboard' });
  }
  out({ ev: 'decision_ack', key: cmd.key, requestId: cmd.requestId, ok: true });
}

async function list(cmd) {
  try {
    const all = await listSessions({ limit: cmd.limit || 100 });
    out({ ev: 'list', reqId: cmd.reqId, sessions: all.map((x) => ({
      sessionId: x.sessionId, summary: x.summary, lastModified: x.lastModified, cwd: x.cwd, gitBranch: x.gitBranch,
      customTitle: x.customTitle, fileSize: x.fileSize,
    })) });
  } catch (e) {
    out({ ev: 'list', reqId: cmd.reqId, sessions: [], error: String(e?.message || e) });
  }
}

// renameSession reads CLAUDE_CONFIG_DIR from this process, so renames run
// one at a time with the session's profile swapped in.
let renames = Promise.resolve();
function rename(cmd) {
  if (!cmd.sessionId || !cmd.title) return;
  renames = renames.then(async () => {
    const had = Object.prototype.hasOwnProperty.call(process.env, 'CLAUDE_CONFIG_DIR');
    const old = process.env.CLAUDE_CONFIG_DIR;
    if (cmd.env?.CLAUDE_CONFIG_DIR) process.env.CLAUDE_CONFIG_DIR = cmd.env.CLAUDE_CONFIG_DIR;
    try {
      await renameSession(cmd.sessionId, cmd.title, cmd.cwd ? { dir: cmd.cwd } : undefined)
        .catch(() => renameSession(cmd.sessionId, cmd.title));
    } catch { /* the dashboard keeps its own name either way */ } finally {
      if (had) process.env.CLAUDE_CONFIG_DIR = old; else delete process.env.CLAUDE_CONFIG_DIR;
    }
  });
}

const rl = createInterface({ input: process.stdin });
rl.on('line', (line) => {
  let cmd;
  try { cmd = JSON.parse(line); } catch { return; }
  const s = sessions.get(cmd.key);
  switch (cmd.op) {
    case 'start': start(cmd); break;
    case 'send':
      if (!s) { out({ ev: 'exited', key: cmd.key, error: 'not controlled' }); break; }
      s.input.push(userMessage(cmd.text));
      out({ ev: 'state', key: cmd.key, state: 'running' });
      break;
    case 'decide': decide(cmd); break;
    case 'interrupt': s?.q?.interrupt().catch(() => {}); break;
    case 'close': s?.input.close(); break;
    case 'list': list(cmd); break;
    case 'rename': rename(cmd); break;
  }
});
rl.on('close', () => {
  for (const s of sessions.values()) s.input.close();
  setTimeout(() => process.exit(0), 2000).unref();
});
out({ ev: 'ready', sdkVersion });
