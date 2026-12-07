package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// bench runs the reproducible benchmark: fixture of 1,000 tickets,
// 100 projects (50 epics + 50 Notion records), 250 PRs and 25 sessions,
// served by the real HTTP server in this process.
func bench(args []string) int {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	idle := fs.Duration("idle", 5*time.Minute, "idle measurement window (sync enabled, one SSE client connected)")
	switches := fs.Int("switches", 300, "workspace switches to time")
	out := fs.String("out", "", "write the markdown report to this file too")
	_ = fs.Parse(args)

	dir, err := os.MkdirTemp("", "agent-workstream-bench-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	o := options{addr: addr, demo: true, bench: true, db: filepath.Join(dir, "bench.db"), quiet: true}
	srv, a, err := build(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go run(ctx, srv, a, o)
	time.Sleep(300 * time.Millisecond)

	// 25 session records: 7 demo fixtures + 18 synthetic local records.
	now := time.Now()
	for i := 0; i < 18; i++ {
		_ = a.Store.SaveSession(core.Session{ID: fmt.Sprintf("demo:bench:%02d", i), Provider: "demo", Host: "bench", Kind: "interactive",
			SessionID: fmt.Sprintf("bench-%02d", i), Name: fmt.Sprintf("bench session %d", i), Cwd: "/demo/synap/worktrees/sc-" + strconv.Itoa(1000+i*7),
			Branch: fmt.Sprintf("egmacke/sc-%d-x", 1000+i*7), Repo: "SynapLearning/synap", Status: core.SIdle, ObservedAt: now, LastActivity: now})
	}

	// Active sync (all sources, both workspaces), measured separately.
	c0 := cpuSelf()
	t0 := time.Now()
	for _, ws := range []string{"synap-demo", "personal-demo"} {
		for _, src := range []string{"shortcut", "github", "notion"} {
			_ = a.SyncNow(ctx, ws, src)
		}
	}
	syncWall, syncCPU := time.Since(t0), cpuSelf()-c0
	items, _ := a.Store.Items("synap-demo")
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Kind]++
	}
	sessions, _ := a.Store.Sessions()

	base := "http://" + addr
	client := &http.Client{Timeout: 10 * time.Second}
	get := func(path string) (time.Duration, error) {
		st := time.Now()
		req, _ := http.NewRequest("GET", base+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return 0, fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
		}
		return time.Since(st), nil
	}
	// Cold builds (cache miss) for reference.
	var cold []time.Duration
	for _, p := range []string{"/api/overview?ws=synap-demo", "/api/overview?ws=personal-demo", "/api/overview?ws=all"} {
		d, err := get(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		cold = append(cold, d)
	}
	// Warm switches: what the browser fetches on a switch (overview + persisted selection is a tiny POST, excluded).
	targets := []string{"/api/overview?ws=synap-demo", "/api/overview?ws=personal-demo", "/api/overview?ws=all",
		"/api/overview?ws=synap-demo&stream=demo-webhooks", "/api/overview?ws=synap-demo&stream=demo-frontend"}
	for _, p := range targets {
		_, _ = get(p)
	}
	var lat []time.Duration
	for i := 0; i < *switches; i++ {
		d, err := get(targets[i%len(targets)])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		lat = append(lat, d)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p50, p95, max := lat[len(lat)/2], lat[len(lat)*95/100], lat[len(lat)-1]

	// Idle: one SSE client connected (adaptive polling at the "watched" rate), sync loop enabled.
	sse, err := http.Get(base + "/api/events")
	if err == nil {
		go func() { _, _ = io.Copy(io.Discard, bufio.NewReader(sse.Body)) }()
		defer sse.Body.Close()
	}
	runtime.GC()
	ov0 := a.Claude.Overhead()
	c1, ch1 := cpuSelf(), cpuChildren()
	t1 := time.Now()
	var rssMax int64
	for time.Since(t1) < *idle {
		time.Sleep(5 * time.Second)
		if r := rssKB(); r > rssMax {
			rssMax = r
		}
	}
	idleWall := time.Since(t1)
	idleCPU := cpuSelf() - c1
	childCPU := cpuChildren() - ch1
	ov1 := a.Claude.Overhead()
	rss := rssKB()

	host, _ := os.Hostname()
	cpuModel := cpuName()
	var sb strings.Builder
	fmt.Fprintf(&sb, "# agent-workstream benchmark\n\n")
	fmt.Fprintf(&sb, "- Date: %s\n- Machine: %s, %s, %d CPUs, %s/%s, Go %s\n- Command: `agent-workstream bench --idle %s --switches %d`\n",
		time.Now().Format(time.RFC3339), host, cpuModel, runtime.NumCPU(), runtime.GOOS, runtime.GOARCH, runtime.Version(), *idle, *switches)
	fmt.Fprintf(&sb, "- Fixture (synap-demo): %d stories, %d epics + %d Notion projects, %d PRs; 25 fixture session records (+%d discovered live on this host, also polled)\n",
		counts[core.KindStory], counts[core.KindEpic], counts[core.KindProject], counts[core.KindPR], len(sessions)-25)
	fmt.Fprintf(&sb, "- Sync: fixture connectors on their normal schedule; Claude discovery polls `claude agents --json` every 15 s (watched-tab rate)\n\n")
	fmt.Fprintf(&sb, "| Metric | Target | Measured | Result |\n|---|---|---|---|\n")
	fmt.Fprintf(&sb, "| Steady-state server RSS | < 75 MiB | %.1f MiB (max during idle %.1f MiB) | %s |\n", mib(rss), mib(rssMax), pass(mib(rssMax) < 75))
	idlePct := 100 * idleCPU.Seconds() / idleWall.Seconds()
	fmt.Fprintf(&sb, "| Idle CPU, server process, %s, sync on | < 1%% of one core | %.3f%% | %s |\n", idleWall.Round(time.Second), idlePct, pass(idlePct < 1))
	fmt.Fprintf(&sb, "| Workspace switch p95 (warm) | < 250 ms | %.2f ms (p50 %.2f ms, max %.2f ms) | %s |\n", ms(p95), ms(p50), ms(max), pass(ms(p95) < 250))
	fmt.Fprintf(&sb, "\nReported separately (not in the server budget):\n\n")
	fmt.Fprintf(&sb, "- Cold overview builds (cache miss): %s\n", fmtDur(cold))
	fmt.Fprintf(&sb, "- Active sync of all 6 sources (fixture connectors): %s wall, %s CPU\n", syncWall.Round(time.Millisecond), syncCPU.Round(time.Millisecond))
	fmt.Fprintf(&sb, "- Integration subprocesses during idle (claude agents --json polls): %d launches, %d ms CPU (children), %.3f%% of one core\n",
		ov1.Spawns-ov0.Spawns, childCPU.Milliseconds(), 100*childCPU.Seconds()/idleWall.Seconds())
	fmt.Fprintf(&sb, "- Agent SDK bridge launches: %d (started only on demand)\n", ov1.BridgeLaunches)
	report := sb.String()
	fmt.Print(report)
	if *out != "" {
		_ = os.WriteFile(*out, []byte(report), 0o644)
	}
	return 0
}

func pass(ok bool) string {
	if ok {
		return "pass"
	}
	return "MISS"
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
func mib(kb int64) float64       { return float64(kb) / 1024 }

func fmtDur(ds []time.Duration) string {
	var p []string
	for _, d := range ds {
		p = append(p, fmt.Sprintf("%.1f ms", ms(d)))
	}
	return strings.Join(p, ", ")
}

func rssKB() int64 {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			f := strings.Fields(l)
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return 0
}

// statTimes returns utime+stime (self) and cutime+cstime (waited children).
func statTimes() (self, children time.Duration) {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
	// fields after ")": state(0) ... utime(11) stime(12) cutime(13) cstime(14)
	tick := 100.0
	v := func(i int) time.Duration {
		n, _ := strconv.ParseFloat(f[i], 64)
		return time.Duration(n / tick * float64(time.Second))
	}
	return v(11) + v(12), v(13) + v(14)
}

func cpuSelf() time.Duration     { s, _ := statTimes(); return s }
func cpuChildren() time.Duration { _, c := statTimes(); return c }

func cpuName() string {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "model name") {
			return strings.TrimSpace(l[strings.Index(l, ":")+1:])
		}
	}
	return "unknown CPU"
}
