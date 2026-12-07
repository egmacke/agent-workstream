package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/egmacke/agent-workstream/internal/mcpserver"
)

// apiFile holds the dashboard's local address and API token for the MCP
// server; it is written at start-up, readable only by this user.
func apiFile() string { return filepath.Join(defaultPaths()["data"], "api.json") }

type apiInfo struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func writeAPIFile(url, token string) error {
	b, _ := json.Marshal(apiInfo{URL: url, Token: token})
	p := apiFile()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// mcpCmd runs agent-workstream's MCP server on stdio. Add it to Claude Code with
//
//	claude mcp add --scope user agent-workstream -- agent-workstream mcp
func mcpCmd(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	url := fs.String("url", os.Getenv("AGENT_WORKSTREAM_URL"), "dashboard URL (default: the running dashboard's, from "+apiFile()+")")
	token := fs.String("token", os.Getenv("AGENT_WORKSTREAM_TOKEN"), "local API token (default: from "+apiFile()+")")
	_ = fs.Parse(args)
	if *url == "" || *token == "" {
		var info apiInfo
		b, err := os.ReadFile(apiFile())
		if err == nil {
			err = json.Unmarshal(b, &info)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workstream mcp: cannot find the dashboard; start `agent-workstream serve` first:", err)
			return 1
		}
		if *url == "" {
			*url = info.URL
		}
		if *token == "" {
			*token = info.Token
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := &mcpserver.Server{URL: *url, Token: *token, Version: version}
	if err := s.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream mcp:", err)
		return 1
	}
	return 0
}
