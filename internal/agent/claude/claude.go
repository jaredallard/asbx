// Copyright (C) 2026 asbx contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.
//
// SPDX-License-Identifier: GPL-3.0

// Package claude runs Claude Code in the sandbox.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"git.rgst.io/jaredallard/asbx/internal/config"
	"git.rgst.io/jaredallard/asbx/internal/docker"
	"git.rgst.io/jaredallard/asbx/internal/sandbox"
)

// private are the entries in ~/.claude that hold other projects'
// sessions, memory or history, so they aren't mounted.
var private = map[string]bool{
	"projects":        true,
	"history.jsonl":   true,
	"file-history":    true,
	"paste-cache":     true,
	"session-env":     true,
	"sessions":        true,
	"shell-snapshots": true,
	"jobs":            true,
	"plans":           true,
	"backups":         true,
	"debug":           true,
	"daemon":          true,
	"daemon.log":      true,
	"feedback":        true,
	"ide":             true,
}

// containerHome is Claude Code's configuration directory in the
// container.
const containerHome = "/home/ubuntu/.claude"

// Agent implements [sandbox.Agent] for Claude code.
type Agent struct{}

var _ sandbox.Agent = (*Agent)(nil)

// managedSettingsPath returns where Claude Code reads its managed
// settings from for the given GOOS.
func managedSettingsPath(goos string) (string, error) {
	switch goos {
	case "darwin":
		return "/Library/Application Support/ClaudeCode/managed-settings.json", nil
	case "linux":
		return "/etc/claude-code/managed-settings.json", nil
	case "windows":
		return `C:\Program Files\ClaudeCode\managed-settings.json`, nil
	default:
		return "", fmt.Errorf("claude.mirror_managed_settings isn't supported on %s", goos)
	}
}

// gatewayEnv are the managed settings' env vars that route Claude Code
// through the LiteLLM gateway, which Remote Control refuses to run
// behind.
var gatewayEnv = []string{"ANTHROPIC_BASE_URL", "RGST_LITELLM_PROXY"}

// gatewayHelper is the managed setting that runs the command adding the
// LiteLLM key to every request. Without the gateway, that would send the
// key to Anthropic, and it reads it with op when LITELLM_API_KEY isn't
// set, which the sandbox refuses.
const gatewayHelper = "policyHelper"

// remoteControl reports whether args run Claude Code with Remote
// Control, through the remote-control command or the --remote-control
// flag. Their aliases aren't recognized.
func remoteControl(args []string) bool {
	if len(args) > 0 && args[0] == "remote-control" {
		return true
	}

	for _, arg := range args {
		// Everything after it is the prompt.
		if arg == "--" {
			return false
		}

		if name, _, _ := strings.Cut(arg, "="); name == "--remote-control" {
			return true
		}
	}

	return false
}

// withoutGateway returns the managed settings data without
// gatewayHelper and the env vars in gatewayEnv. Everything else is kept
// as it was.
func withoutGateway(data []byte) ([]byte, error) {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, err
	}

	delete(settings, gatewayHelper)

	if raw, ok := settings["env"]; ok {
		var env map[string]json.RawMessage
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("env: %w", err)
		}

		for _, name := range gatewayEnv {
			delete(env, name)
		}

		raw, err := json.Marshal(env)
		if err != nil {
			return nil, err
		}

		settings["env"] = raw
	}

	return json.MarshalIndent(settings, "", "  ")
}

// remoteControlSettings writes the managed settings at path, without
// the gateway, into dir, only readable by the user, and returns the
// file's path. It's named after its checksum, so a file another run has
// mounted is never rewritten.
func remoteControlSettings(path, dir string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // Why: the host's managed settings.
	if err != nil {
		return "", err
	}

	data, err = withoutGateway(data)
	if err != nil {
		return "", fmt.Errorf("failed to remove the gateway from %s: %w", path, err)
	}

	out := filepath.Join(dir, fmt.Sprintf("managed-settings-remote-control-%08x.json", crc32.ChecksumIEEE(data)))
	if existing, err := os.ReadFile(out); err == nil && bytes.Equal(existing, data) { //nolint:gosec // Why: asbx's own cache file.
		return out, nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	// Written to a temporary file and renamed into place, so another run
	// reading or mounting out never sees it partly written.
	tmp, err := os.CreateTemp(dir, filepath.Base(out)+".*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // Why: gone once renamed.

	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // Why: it already failed.
		return "", err
	}

	if err := tmp.Close(); err != nil {
		return "", err
	}

	return out, os.Rename(tmp.Name(), out) //nolint:gosec // Why: asbx's own cache file.
}

// mountConfig mounts the host's Claude configuration for the
// entrypoint to copy, except for the private parts of it.
func mountConfig(home string, run *docker.Run) error {
	run.Mount(filepath.Join(home, ".claude.json"), sandbox.ReadOnlyHostDir+"/.claude.json", true)

	dir := filepath.Join(home, ".claude")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if private[entry.Name()] {
			continue
		}

		run.Mount(filepath.Join(dir, entry.Name()), sandbox.ReadOnlyHostDir+"/.claude/"+entry.Name(), true)
	}

	return nil
}

// Name returns "claude".
func (a *Agent) Name() string {
	return "claude"
}

// ProtectedPaths returns Claude Code's project settings and MCP
// servers, which it runs commands from.
func (a *Agent) ProtectedPaths() []string {
	return []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json"}
}

// Configure adds Claude Code's configuration to run.
func (a *Agent) Configure(_ context.Context, host *sandbox.Host, run *docker.Run) error {
	cfg := host.Config.Claude

	if cfg.MirrorManagedSettings {
		path, err := managedSettingsPath(runtime.GOOS)
		if err != nil {
			return err
		}

		if _, err := os.Stat(path); err != nil {
			host.Warn("claude.mirror_managed_settings is enabled but %s doesn't exist", path)
		} else {
			// Remote Control won't run behind a gateway, so it's left out of
			// the settings for Remote Control sessions only.
			if remoteControl(host.Args) {
				cacheDir, err := os.UserCacheDir()
				if err != nil {
					return err
				}

				path, err = remoteControlSettings(path, filepath.Join(cacheDir, "asbx"))
				if err != nil {
					return err
				}

				host.Note("the LiteLLM gateway is disabled for this Remote Control session")
			}

			run.Mount(path, "/etc/claude-code/managed-settings.json", true)
		}
	}

	// Unset, as a later file can leave it, is the default.
	home := cfg.Home
	if home == "" {
		home = config.ClaudeHomeHost
	}

	// The entrypoint only copies the host's configuration in for host.
	run.Env("ASBX_CLAUDE_HOME=" + home)

	switch home {
	case config.ClaudeHomeHost:
		if err := mountConfig(host.Home, run); err != nil {
			return err
		}

		if cfg.MirrorProjects {
			return mirrorProjects(host, run)
		}

		return nil
	case config.ClaudeHomeProject:
		run.Volume(projectVolume(host) + ":" + containerHome)
		host.Note("claude's state is kept in the %s volume", projectVolume(host))
	case config.ClaudeHomeASBX:
		dir := asbxHome(host.Home)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}

		run.Mount(dir, containerHome, false)
		host.Note("claude's state is kept in %s, shared by every project using it", dir)
	default:
		return fmt.Errorf("claude.home must be %s, %s or %s, not %q",
			config.ClaudeHomeHost, config.ClaudeHomeProject, config.ClaudeHomeASBX, home)
	}

	// Claude Code keeps its global state in ~/.claude.json, outside of
	// ~/.claude, unless it's given a configuration directory, so it's
	// kept with the rest.
	run.Env("CLAUDE_CONFIG_DIR=" + containerHome)

	return nil
}

// projectVolume returns the name of the volume Claude Code's state is
// kept in for host's working directory, when claude.home is project.
func projectVolume(host *sandbox.Host) string {
	return "asbx-" + host.ID() + "-claude"
}

// asbxHome returns the directory, owned by asbx, Claude Code's state is
// kept in for the user whose home directory is home, when claude.home
// is asbx.
func asbxHome(home string) string {
	return filepath.Join(home, ".local", "share", "asbx", "claude")
}

// Secrets returns Claude Code's OAuth token and LiteLLM key. The user
// is offered to create the token's item when it's the default. Remote
// Control sessions get neither: it needs the login from /login, which
// the token would take precedence over, and won't use the gateway.
func (a *Agent) Secrets(host *sandbox.Host) []sandbox.Secret {
	if remoteControl(host.Args) {
		return nil
	}

	cfg := host.Config.Claude

	return []sandbox.Secret{
		{
			Env:  "LITELLM_API_KEY",
			Ref:  cfg.LiteLLMTokenSecretRef,
			Name: "LiteLLM API Key",
			Help: "create a virtual key at https://litellm.koi-insen.ts.net/ui/api-keys/",
		},
		{
			Env:  "CLAUDE_CODE_OAUTH_TOKEN",
			Ref:  cfg.OAuthTokenSecretRef,
			Name: "Claude OAuth Token",
			Help: "create a new token with 'claude setup-token'",
			Instructions: "Run 'claude setup-token' in another terminal and " +
				"sign in.",
			Create: cfg.OAuthTokenSecretRef == config.Default().Claude.OAuthTokenSecretRef,
		},
	}
}

// endpoints are what Claude Code connects to: the API, logging in and
// Remote Control, and its feature flags and telemetry.
var endpoints = []string{
	"anthropic.com:443",
	"*.anthropic.com:443",
	"claude.ai:443",
	"*.claude.ai:443",
	"claude.com:443",
	"*.claude.com:443",
}

// gatewayHosts returns the hosts, with their ports when they have one,
// of the gatewayEnv URLs that the managed settings data sets, which
// Claude Code connects to instead of the API.
func gatewayHosts(data []byte) ([]string, error) {
	// Other env vars may not be strings, such as API_TIMEOUT_MS, so only
	// the gateway's are decoded as strings.
	var settings struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, err
	}

	var hosts []string
	for _, name := range gatewayEnv {
		var value string
		if raw, ok := settings.Env[name]; !ok || json.Unmarshal(raw, &value) != nil {
			continue
		}

		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			continue
		}

		hosts = append(hosts, u.Host)
	}

	return hosts, nil
}

// NetworkAllowlist returns what Claude Code connects to, including the
// gateway the managed settings route it through, when they're mirrored
// and it isn't a Remote Control session, which doesn't use it.
func (a *Agent) NetworkAllowlist(host *sandbox.Host) []string {
	allow := slices.Clone(endpoints)
	if !host.Config.Claude.MirrorManagedSettings || remoteControl(host.Args) {
		return allow
	}

	path, err := managedSettingsPath(runtime.GOOS)
	if err != nil {
		return allow
	}

	// Configure has already warned when it doesn't exist.
	data, err := os.ReadFile(path) //nolint:gosec // Why: the host's managed settings.
	if err != nil {
		return allow
	}

	hosts, err := gatewayHosts(data)
	if err != nil {
		host.Warn("couldn't read the gateway from %s, it isn't added to network_allowlist: %v", path, err)
		return allow
	}

	return append(allow, hosts...)
}

// New returns a new instance of [Agent].
func New() *Agent {
	return &Agent{}
}
