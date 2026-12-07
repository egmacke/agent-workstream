package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/egmacke/agent-workstream/internal/release"
	"github.com/egmacke/agent-workstream/internal/update"
)

func releaseSource() release.Source {
	return release.Source{BaseURL: os.Getenv(update.EnvBaseURL)}
}

// upgradeCmd installs a newer published release over this one.
//
// The archive is verified against the release's checksums.txt, unpacked to a
// temporary directory and installed by the install script it carries, so an
// upgrade does exactly what a fresh install of that version would: binary,
// Agent SDK bridge, systemd unit and a service restart. Settings in
// ~/.config/agent-workstream/env are kept.
func upgradeCmd(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	check := fs.Bool("check", false, "report whether a newer release exists without installing it")
	target := fs.String("version", "", "install this tag (for example v0.3.0) instead of the latest release")
	force := fs.Bool("force", false, "install even when it means reinstalling or going backwards")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: agent-workstream upgrade [--check] [--version vX.Y.Z] [--force]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := runUpgrade(ctx, *check, *target, *force); err != nil {
		fmt.Fprintln(os.Stderr, "agent-workstream upgrade:", err)
		return 1
	}
	return 0
}

func runUpgrade(ctx context.Context, check bool, tag string, force bool) error {
	platform, err := release.Platform()
	if err != nil {
		return err
	}
	src := releaseSource()
	if tag == "" {
		fmt.Println("Checking for a newer release…")
		tag, err = src.Latest(ctx)
		if errors.Is(err, release.ErrNoRelease) {
			return fmt.Errorf("%s has no published releases yet", release.Repo)
		}
		if err != nil {
			return err
		}
	}
	order, comparable := release.Compare(version, tag)
	switch {
	case comparable && order == 0 && !force:
		fmt.Printf("agent-workstream %s is the latest release.\n", version)
		return nil
	case comparable && order > 0 && !force:
		return fmt.Errorf("agent-workstream %s is newer than %s; to go back anyway: agent-workstream upgrade --version %s --force", version, tag, tag)
	}
	if check {
		fmt.Printf("agent-workstream %s is available (you have %s).\nRelease notes: %s\nInstall it with: agent-workstream upgrade\n", tag, version, src.PageURL(tag))
		return nil
	}
	if !comparable && !force && !release.IsReleaseTag(version) {
		fmt.Printf("This is a source build (%s); installing release %s over it.\n", version, tag)
	}

	tmp, err := os.MkdirTemp("", "agent-workstream-upgrade-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fmt.Printf("Downloading agent-workstream %s (%s)…\n", tag, platform)
	if err := src.Fetch(ctx, tag, platform, tmp); err != nil {
		return err
	}
	script := filepath.Join(tmp, "scripts", "install.sh")
	if _, err := os.Stat(script); err != nil {
		return fmt.Errorf("the %s archive has no scripts/install.sh", tag)
	}
	fmt.Println("Installing…")
	cmd := exec.CommandContext(ctx, "bash", script, "--upgrade")
	cmd.Dir = tmp
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("install script failed: %w", err)
	}
	fmt.Printf("Installed agent-workstream %s.\n", tag)
	return nil
}
