package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"github.com/egmacke/agent-tracker/internal/app"
	"github.com/egmacke/agent-tracker/internal/claude"
	"github.com/egmacke/agent-tracker/internal/store"
	"github.com/egmacke/agent-tracker/internal/vault"
)

// secretMode is AGENT_TRACKER_SECRETS (keyring, file or auto). Commands
// run from a terminal fall back to the service's env file so they choose
// the same store as the service.
func secretMode(paths map[string]string) string {
	if v, ok := os.LookupEnv("AGENT_TRACKER_SECRETS"); ok {
		return v
	}
	b, _ := os.ReadFile(paths["env"])
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "AGENT_TRACKER_SECRETS="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

// openVault picks the credential store.
func openVault(paths map[string]string) (vault.Vault, error) {
	return vault.Open(secretMode(paths), filepath.Join(paths["config"], "secret.key"))
}

// openStoreWithVault opens the database with credentials sealed and
// seals any left in plain text by an older version.
func openStoreWithVault(paths map[string]string, log *slog.Logger) (*store.Store, error) {
	st, err := store.Open(paths["db"])
	if err != nil {
		return nil, err
	}
	v, err := openVault(paths)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("secret store: %w", err)
	}
	st.Vault = v
	if n, err := st.MigrateSecrets(); err != nil {
		log.Warn("could not seal stored credentials", "err", err)
	} else if n > 0 {
		log.Info("sealed credentials stored in plain text by an older version", "count", n, "backend", v.Backend())
	}
	return st, nil
}

var providerHelp = map[string]string{
	"shortcut": `Shortcut API token: Shortcut > Settings > Your account > API Tokens.
  Tokens act with your own permissions; Shortcut has no read-only tokens.`,
	"github": `GitHub fine-grained token: github.com/settings/personal-access-tokens.
  Repository access: only this workspace's repositories.
  Read-only:  Pull requests (read), Contents (read), Metadata (read), Actions (read).
  For writes: Pull requests (read and write), Actions (read and write), Contents (read and write) to merge.
  Leave empty to keep using the GitHub CLI's token (gh auth token), if this workspace does.`,
	"notion": `Notion internal integration secret: notion.so/profile/integrations.
  Capabilities: Read content; add Update content and Insert comments for writes.
  Share each projects database with the integration.`,
}

func setupCmd(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	db := fs.String("db", "", "database path (default: XDG data dir)")
	wsID := fs.String("workspace", "", "workspace to configure (default: the first non-demo one)")
	_ = fs.Parse(args)
	paths := defaultPaths()
	if *db != "" {
		paths["db"] = *db
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := openStoreWithVault(paths, log)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-tracker setup:", err)
		return 1
	}
	defer st.Close()
	if err := seed(st, false, false); err != nil {
		fmt.Fprintln(os.Stderr, "agent-tracker setup:", err)
		return 1
	}
	wss, _ := st.Workspaces()
	id := *wsID
	if id == "" {
		for _, w := range wss {
			if !w.Demo {
				id = w.ID
				break
			}
		}
	}
	ws, ok := st.Workspace(id)
	if !ok || ws.Demo {
		fmt.Fprintf(os.Stderr, "agent-tracker setup: no workspace %q (demo workspaces need no credentials)\n", id)
		return 2
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintln(os.Stderr, "agent-tracker setup: run this in a terminal (tokens are read without echo), or use the dashboard's setup dialog")
		return 2
	}
	cm := claude.New(claude.Config{Host: "setup"}, st, log)
	a := app.New(app.Config{}, st, cm, log)
	in := bufio.NewReader(os.Stdin)
	yes := func(q string, def bool) bool {
		d := "y/N"
		if def {
			d = "Y/n"
		}
		fmt.Printf("%s [%s]: ", q, d)
		l, _ := in.ReadString('\n')
		l = strings.ToLower(strings.TrimSpace(l))
		if l == "" {
			return def
		}
		return strings.HasPrefix(l, "y")
	}

	fmt.Printf("Setting up credentials for workspace %q (%s).\nThey are stored in: %s\n\n", ws.Name, ws.ID, st.SecretBackend())
	have := st.SecretSet(ws.ID)
	input := map[string]app.SetupInput{}
	for _, p := range app.Sources {
		on := map[string]bool{"shortcut": ws.Shortcut.Enabled, "github": ws.GitHub.Enabled, "notion": ws.Notion.Enabled}[p]
		state := "no token stored"
		if have[p] {
			state = "token stored"
		}
		if !yes(fmt.Sprintf("Use %s? (%s)", p, state), on || have[p]) {
			continue
		}
		fmt.Println("  " + providerHelp[p])
		fmt.Printf("  %s token (input hidden; empty keeps the current one): ", p)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-tracker setup:", err)
			return 1
		}
		allow := yes(fmt.Sprintf("  Allow the dashboard to make changes in %s (comment, change state, review, merge)?", p),
			app.WritesAllowed(ws, p))
		input[p] = app.SetupInput{Token: strings.TrimSpace(string(b)), AllowWrites: allow}
		for i := range b {
			b[i] = 0
		}
	}
	res, err := a.Setup(context.Background(), ws.ID, input)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-tracker setup:", err)
		return 1
	}
	failed := false
	for _, r := range res {
		if r.Error != "" {
			failed = true
			fmt.Printf("  %-9s NOT saved: %s\n", r.Provider, r.Error)
			continue
		}
		extra := ""
		if r.Who.Scopes != "" {
			extra = " (scopes: " + r.Who.Scopes + ")"
		}
		fmt.Printf("  %-9s ok, acting as %s%s\n", r.Provider, r.Who.Login, extra)
	}
	fmt.Println("\nA running dashboard uses the new credentials on its next sync.")
	if failed {
		return 1
	}
	return 0
}
