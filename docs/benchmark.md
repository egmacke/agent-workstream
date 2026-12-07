# agent-workstream benchmark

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
