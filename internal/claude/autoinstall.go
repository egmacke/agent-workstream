package claude

import (
	"context"
	"fmt"
	"time"

	"github.com/egmacke/agent-workstream/internal/core"
)

// Installing and updating agent-workstream on SSH hosts from the dashboard.
// With auto-install on (the default), a host that has no agent-workstream, or
// an older one, is provisioned by itself: adding a host in Settings is
// enough. See Provision for what is copied.

// InstallStatus is the latest install or update on a host.
type InstallStatus struct {
	Running bool       `json:"running"`
	Auto    bool       `json:"auto,omitempty"` // started by the dashboard, not a click
	Steps   []string   `json:"steps,omitempty"`
	Error   string     `json:"error,omitempty"`
	Warning string     `json:"warning,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

// autoInstallEvery limits automatic attempts per host.
const autoInstallEvery = 15 * time.Minute

func (m *Manager) provisionOptions() ProvisionOptions {
	return ProvisionOptions{SSHPath: m.cfg.SSHPath, DistDir: m.cfg.DistDir, BridgeDir: m.cfg.BridgeDir, NodePath: m.cfg.NodePath, Version: m.cfg.Version}
}

// InstallRemote installs or updates agent-workstream on an SSH environment's
// host, then connects to it.
func (m *Manager) InstallRemote(ctx context.Context, envID string) (ProvisionResult, error) {
	env, ok := m.envByID(envID)
	if !ok || env.Kind != "ssh" || env.SSH == nil {
		return ProvisionResult{}, fmt.Errorf("%w: no enabled ssh environment %q", ErrNotAllowed, envID)
	}
	return m.install(ctx, env, m.runner(env), false)
}

func (m *Manager) install(ctx context.Context, env core.Environment, r *sshRunner, auto bool) (ProvisionResult, error) {
	r.mu.Lock()
	if r.install.Running {
		r.mu.Unlock()
		return ProvisionResult{}, fmt.Errorf("%w: an install on this host is already running", ErrConflict)
	}
	now := time.Now()
	r.install = InstallStatus{Running: true, Auto: auto, At: &now}
	r.installTried = now
	r.mu.Unlock()
	m.Notify()
	o := m.provisionOptions()
	o.Progress = func(s string) {
		r.mu.Lock()
		r.install.Steps = append(r.install.Steps, s)
		r.mu.Unlock()
		m.Notify()
	}
	res, err := Provision(ctx, *env.SSH, o)
	r.mu.Lock()
	r.install.Running = false
	r.install.Warning = res.Warning
	if err != nil {
		r.install.Error = err.Error()
	}
	connected := r.cmd != nil && r.hello != nil
	r.mu.Unlock()
	m.Notify()
	if err != nil {
		m.log.Warn("installing agent-workstream on host failed", "env", env.ID, "auto", auto, "err", err)
		m.st.Audit("remote.install.failed", env.ID+": "+Truncate(err.Error(), 200))
		return res, err
	}
	m.st.Audit("remote.install", fmt.Sprintf("%s changed=%v auto=%v", env.ID, res.Changed, auto))
	if connected {
		if res.Changed {
			// The running node restarts into the new binary once idle.
			_, _ = r.call(ctx, map[string]any{"op": "update"}, 10*time.Second)
		}
		return res, nil
	}
	if err := r.ensure(ctx, true); err != nil {
		return res, fmt.Errorf("installed, but connecting failed: %w", err)
	}
	return res, nil
}

// maybeAutoInstall provisions a host by itself, at most every 15 minutes.
func (m *Manager) maybeAutoInstall(envID string, r *sshRunner, why string) {
	env, ok := m.envByID(envID)
	if !ok || env.SSH == nil || env.SSH.NoAutoInstall {
		return
	}
	r.mu.Lock()
	skip := r.install.Running || time.Since(r.installTried) < autoInstallEvery || r.closed
	r.mu.Unlock()
	if skip {
		return
	}
	m.log.Info("installing agent-workstream on host", "env", envID, "why", why)
	go func() {
		ctx, cancel := context.WithTimeout(m.runCtx, 20*time.Minute)
		defer cancel()
		_, _ = m.install(ctx, env, r, true)
	}()
}

// remoteConnectFailed installs agent-workstream when the host lacks it.
func (m *Manager) remoteConnectFailed(envID string, r *sshRunner, err error) {
	if MissingNode(err.Error()) {
		m.maybeAutoInstall(envID, r, "agent-workstream is not installed on the host")
	}
}

// remoteVersionCheck updates a host whose node is older than this dashboard.
func (m *Manager) remoteVersionCheck(envID string, r *sshRunner, h NodeHello) {
	if m.cfg.Version == "" || h.Version == m.cfg.Version || h.UpdatePending {
		return
	}
	m.maybeAutoInstall(envID, r, "host runs agent-workstream "+h.Version+", this dashboard "+m.cfg.Version)
}
