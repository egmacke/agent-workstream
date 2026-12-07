package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/egmacke/agent-workstream/internal/release"
	"github.com/egmacke/agent-workstream/internal/update"
)

// updateStatus reports the running version and the newest published release.
func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request) {
	if s.Updates == nil {
		writeJSON(w, 200, update.Status{Current: s.Version, Release: release.IsReleaseTag(s.Version)})
		return
	}
	writeJSON(w, 200, s.Updates.Status())
}

// updateCheck asks the release server now, whatever the schedule says.
func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	if s.Updates == nil {
		fail(w, errors.New("update checks are not available"))
		return
	}
	writeJSON(w, 200, s.Updates.Check(r.Context()))
}

// updateInstall starts `agent-workstream upgrade` outside this service, so the
// service restart it ends with does not kill the upgrade half-way. Its output
// goes to upgrade.log in the data directory.
func (s *Server) updateInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, err)
		return
	}
	if !release.IsReleaseTag(req.Version) {
		fail(w, fmt.Errorf("%q is not a release tag", req.Version))
		return
	}
	run, err := exec.LookPath("systemd-run")
	if err != nil {
		fail(w, errors.New("systemd-run is not available here; run `agent-workstream upgrade` in a terminal"))
		return
	}
	logPath := filepath.Join(s.Paths["data"], "upgrade.log")
	args := []string{"--user", "--collect", "--quiet",
		"--unit=agent-workstream-upgrade-" + strconv.FormatInt(time.Now().Unix(), 10),
		"-p", "EnvironmentFile=-" + s.Paths["env"],
		"-p", "StandardOutput=append:" + logPath, "-p", "StandardError=append:" + logPath}
	if base := os.Getenv(update.EnvBaseURL); base != "" {
		args = append(args, "--setenv="+update.EnvBaseURL+"="+base)
	}
	args = append(args, s.SelfExe, "upgrade", "--version", req.Version)
	if out, err := exec.CommandContext(r.Context(), run, args...).CombinedOutput(); err != nil {
		fail(w, fmt.Errorf("could not start the upgrade: %v: %s", err, out))
		return
	}
	s.Log.Info("upgrade started", "to", req.Version, "log", logPath)
	writeJSON(w, 200, map[string]string{"log": logPath})
}
