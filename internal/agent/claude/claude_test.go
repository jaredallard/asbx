package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.rgst.io/jaredallard/asbx/internal/config"
	"git.rgst.io/jaredallard/asbx/internal/docker"
	"git.rgst.io/jaredallard/asbx/internal/netbridge"
	"git.rgst.io/jaredallard/asbx/internal/sandbox"
	"gotest.tools/v3/assert"
)

// mountedClaudeEntries returns the names of the ~/.claude entries args
// mounts.
func mountedClaudeEntries(args []string) []string {
	prefix := "target=" + sandbox.ReadOnlyHostDir + "/.claude/"

	var names []string
	for _, arg := range args {
		if _, target, ok := strings.Cut(arg, prefix); ok {
			names = append(names, strings.TrimSuffix(target, ",readonly"))
		}
	}

	return names
}

// TestMountConfig verifies that ~/.claude is mounted without the
// entries that hold other projects' sessions, memory or history, and
// that dotfiles are included.
func TestMountConfig(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude")
	for _, name := range []string{"projects", "plans"} {
		assert.NilError(t, os.MkdirAll(filepath.Join(dir, name), 0o750))
	}
	for _, name := range []string{"settings.json", ".credentials.json", "history.jsonl"} {
		assert.NilError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}

	run := &docker.Run{}
	assert.NilError(t, mountConfig(home, run))
	assert.DeepEqual(t, mountedClaudeEntries(run.Args()), []string{".credentials.json", "settings.json"})
}

// TestMountConfigMissing verifies that a missing ~/.claude isn't an
// error.
func TestMountConfigMissing(t *testing.T) {
	run := &docker.Run{}
	assert.NilError(t, mountConfig(t.TempDir(), run))
	assert.Equal(t, len(mountedClaudeEntries(run.Args())), 0)
}

// TestManagedSettingsPathUnsupported verifies that mirroring managed
// settings is refused on operating systems Claude Code has no managed
// settings path for.
func TestManagedSettingsPathUnsupported(t *testing.T) {
	_, err := managedSettingsPath("plan9")
	assert.ErrorContains(t, err, "isn't supported on plan9")
}

// newProjectHost returns a Host whose working directory has a Claude
// Code project directory with its memory symlinked to target.
func newProjectHost(t *testing.T, target string) (host *sandbox.Host, memory string) {
	t.Helper()

	host = &sandbox.Host{
		Home:      t.TempDir(),
		PWD:       "/work/my.repo",
		ConfigDir: t.TempDir(),
		Config:    &config.Config{},
	}

	dir := filepath.Join(host.Home, ".claude", "projects", "-work-my-repo")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("MkdirAll(%q) = %v", dir, err)
	}

	memory = filepath.Join(dir, "memory")
	if err := os.Symlink(target, memory); err != nil {
		t.Fatalf("Symlink(%q, %q) = %v", target, memory, err)
	}

	return host, memory
}

// TestMirrorProjectsPinsMemoryLink verifies that a symlinked memory
// directory is mounted at its target and pinned the first time it's
// seen, and that a changed target is refused afterwards so the agent
// can't redirect what the host reads.
func TestMirrorProjectsPinsMemoryLink(t *testing.T) {
	target := t.TempDir()
	host, memory := newProjectHost(t, target)

	// The temporary directory can itself be behind a symlink (/var on
	// macOS), and it's the resolved path that's mounted.
	resolved, err := filepath.EvalSymlinks(target)
	assert.NilError(t, err)

	run := &docker.Run{}
	assert.NilError(t, mirrorProjects(host, run))
	assert.Assert(t, slices.Contains(run.Args(), resolved+":"+target), "mirrorProjects() args = %q", run.Args())

	pin, err := os.ReadFile(filepath.Join(host.ConfigDir, "memory-links", "-work-my-repo"))
	assert.NilError(t, err)
	assert.Equal(t, string(pin), target+"\n")

	// Pinned to the same target, it's still allowed.
	assert.NilError(t, mirrorProjects(host, &docker.Run{}))

	assert.NilError(t, os.Remove(memory))
	assert.NilError(t, os.Symlink(t.TempDir(), memory))

	err = mirrorProjects(host, &docker.Run{})
	assert.ErrorContains(t, err, "but was pinned to "+target)
}

// TestMirrorProjectsRelativeMemoryLink verifies that a memory symlink
// to a relative path is refused, since it would resolve differently in
// the container.
func TestMirrorProjectsRelativeMemoryLink(t *testing.T) {
	host, _ := newProjectHost(t, "../elsewhere")

	err := mirrorProjects(host, &docker.Run{})
	assert.ErrorContains(t, err, "must be a symlink to an absolute path")
}

// newHomeHost returns a Host whose claude.home is home, with mirroring
// the working directory's projects turned on, which only host uses.
func newHomeHost(t *testing.T, home string) *sandbox.Host {
	t.Helper()

	return &sandbox.Host{
		Home:      t.TempDir(),
		PWD:       "/work/my.repo",
		ConfigDir: t.TempDir(),
		Config: &config.Config{Claude: config.Claude{
			Home:           home,
			MirrorProjects: true,
		}},
	}
}

// TestConfigureHomeHost verifies that, by default, the host's ~/.claude
// is mounted for the entrypoint to copy, and the working directory's
// projects are mirrored.
func TestConfigureHomeHost(t *testing.T) {
	for _, home := range []string{"", config.ClaudeHomeHost} {
		host := newHomeHost(t, home)
		assert.NilError(t, os.MkdirAll(filepath.Join(host.Home, ".claude"), 0o750))
		assert.NilError(t, os.WriteFile(filepath.Join(host.Home, ".claude", "settings.json"), nil, 0o600))

		run := &docker.Run{}
		assert.NilError(t, New().Configure(t.Context(), host, run))

		args := run.Args()
		assert.DeepEqual(t, mountedClaudeEntries(args), []string{"settings.json"})
		assert.Assert(t, slices.Contains(args, "ASBX_CLAUDE_HOME=host"), "Configure() args = %q", args)
		assert.Assert(t, !slices.ContainsFunc(args, isConfigDirEnv), "Configure() args = %q", args)
		assert.Assert(t, slices.ContainsFunc(args, func(arg string) bool {
			return strings.Contains(arg, "target="+containerHome+"/projects/-work-my-repo")
		}), "Configure() args = %q", args)
	}
}

// TestConfigureHomeProject verifies that, when claude.home is project,
// Claude Code's state is kept in a volume for the working directory,
// and nothing from the host's ~/.claude is mounted.
func TestConfigureHomeProject(t *testing.T) {
	host := newHomeHost(t, config.ClaudeHomeProject)
	assert.NilError(t, os.MkdirAll(filepath.Join(host.Home, ".claude"), 0o750))
	assert.NilError(t, os.WriteFile(filepath.Join(host.Home, ".claude", "settings.json"), nil, 0o600))

	run := &docker.Run{}
	assert.NilError(t, New().Configure(t.Context(), host, run))

	args := run.Args()
	assert.Equal(t, len(mountedClaudeEntries(args)), 0)
	assert.Assert(t, slices.Contains(args, "asbx-"+host.ID()+"-claude:"+containerHome), "Configure() args = %q", args)
	assert.Assert(t, slices.Contains(args, "ASBX_CLAUDE_HOME=project"), "Configure() args = %q", args)
	assert.Assert(t, slices.ContainsFunc(args, isConfigDirEnv), "Configure() args = %q", args)
	assert.Assert(t, !slices.ContainsFunc(args, func(arg string) bool {
		return strings.Contains(arg, "/projects/")
	}), "Configure() mirrored projects, args = %q", args)
}

// TestConfigureHomeASBX verifies that, when claude.home is asbx, Claude
// Code's state is kept in a directory asbx owns, only readable by the
// user, and nothing from the host's ~/.claude is mounted.
func TestConfigureHomeASBX(t *testing.T) {
	host := newHomeHost(t, config.ClaudeHomeASBX)

	run := &docker.Run{}
	assert.NilError(t, New().Configure(t.Context(), host, run))

	dir := filepath.Join(host.Home, ".local", "share", "asbx", "claude")
	info, err := os.Stat(dir)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o700))

	args := run.Args()
	assert.Equal(t, len(mountedClaudeEntries(args)), 0)
	assert.Assert(t, slices.Contains(args, "type=bind,source="+dir+",target="+containerHome), "Configure() args = %q", args)
	assert.Assert(t, slices.Contains(args, "ASBX_CLAUDE_HOME=asbx"), "Configure() args = %q", args)
	assert.Assert(t, slices.ContainsFunc(args, isConfigDirEnv), "Configure() args = %q", args)
}

// TestConfigureHomeInvalid verifies that an unknown claude.home is
// refused rather than falling back to one of the others.
func TestConfigureHomeInvalid(t *testing.T) {
	err := New().Configure(t.Context(), newHomeHost(t, "shared"), &docker.Run{})
	assert.ErrorContains(t, err, `claude.home must be host, project or asbx, not "shared"`)
}

// isConfigDirEnv reports whether arg sets CLAUDE_CONFIG_DIR to Claude
// Code's configuration directory in the container.
func isConfigDirEnv(arg string) bool {
	return arg == "CLAUDE_CONFIG_DIR="+containerHome
}

// TestRemoteControl verifies that Remote Control is recognized from the
// remote-control command or the --remote-control flag, but not from
// their aliases, other flags or the prompt.
func TestRemoteControl(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"command", []string{"remote-control"}, true},
		{"command with flags", []string{"remote-control", "--spawn", "worktree", "--name", "x"}, true},
		{"flag", []string{"--remote-control"}, true},
		{"flag with name", []string{"--remote-control=name"}, true},
		{"flag after others", []string{"--model", "opus", "--remote-control"}, true},
		{"no args", nil, false},
		{"prompt", []string{"-p", "hi"}, false},
		{"command alias", []string{"rc"}, false},
		{"flag alias", []string{"--rc"}, false},
		{"name prefix flag", []string{"--remote-control-session-name-prefix", "x"}, false},
		{"after --", []string{"--", "--remote-control"}, false},
		{"prompt named remote-control", []string{"-p", "remote-control"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, remoteControl(tt.args), tt.want)
		})
	}
}

// managedSettings are managed settings that route Claude Code through
// a LiteLLM gateway.
const managedSettings = `{
  "attribution": {"commit": "", "pr": ""},
  "companyAnnouncements": ["hello <world> & co"],
  "policyHelper": {"path": "/opt/rgst-managed/claude-litellm-policy", "timeoutMs": 60000},
  "env": {
    "ANTHROPIC_BASE_URL": "https://litellm.example.com",
    "RGST_LITELLM_PROXY": "1",
    "API_TIMEOUT_MS": "600000"
  }
}`

// unmarshal returns data decoded into an any, for comparing JSON
// regardless of its formatting.
func unmarshal(t *testing.T, data []byte) any {
	t.Helper()

	var v any
	assert.NilError(t, json.Unmarshal(data, &v))

	return v
}

// TestWithoutGateway verifies that only the gateway's env vars and its
// policy helper are removed from the managed settings, and everything
// else is kept.
func TestWithoutGateway(t *testing.T) {
	got, err := withoutGateway([]byte(managedSettings))
	assert.NilError(t, err)

	want := unmarshal(t, []byte(managedSettings)).(map[string]any)
	delete(want, "policyHelper")
	env := want["env"].(map[string]any)
	delete(env, "ANTHROPIC_BASE_URL")
	delete(env, "RGST_LITELLM_PROXY")

	assert.DeepEqual(t, unmarshal(t, got), any(want))
}

// TestWithoutGatewayNoEnv verifies that managed settings without env
// are kept, other than the policy helper.
func TestWithoutGatewayNoEnv(t *testing.T) {
	got, err := withoutGateway([]byte(`{"attribution": {"commit": ""}, "policyHelper": {"path": "/x"}}`))
	assert.NilError(t, err)
	assert.DeepEqual(t, unmarshal(t, got), unmarshal(t, []byte(`{"attribution": {"commit": ""}}`)))
}

// TestRemoteControlSettings verifies that the managed settings without
// the gateway are written only readable by the user, and that the same
// settings reuse the same file.
func TestRemoteControlSettings(t *testing.T) {
	src := filepath.Join(t.TempDir(), "managed-settings.json")
	assert.NilError(t, os.WriteFile(src, []byte(managedSettings), 0o600))

	dir := filepath.Join(t.TempDir(), "asbx")
	path, err := remoteControlSettings(src, dir)
	assert.NilError(t, err)
	assert.Equal(t, filepath.Dir(path), dir)

	info, err := os.Stat(path)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))

	data, err := os.ReadFile(path)
	assert.NilError(t, err)
	want, err := withoutGateway([]byte(managedSettings))
	assert.NilError(t, err)
	assert.Equal(t, string(data), string(want))

	again, err := remoteControlSettings(src, dir)
	assert.NilError(t, err)
	assert.Equal(t, again, path)
}

// secretEnvs returns the env vars of secrets.
func secretEnvs(secrets []sandbox.Secret) []string {
	var envs []string
	for _, secret := range secrets {
		envs = append(envs, secret.Env)
	}

	return envs
}

// TestSecretsRemoteControl verifies that Remote Control sessions get
// neither the LiteLLM key nor the OAuth token, and other sessions get
// both.
func TestSecretsRemoteControl(t *testing.T) {
	cfg := config.Default()
	host := &sandbox.Host{Config: &cfg}
	assert.DeepEqual(t, secretEnvs(New().Secrets(host)), []string{"LITELLM_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"})

	host.Args = []string{"remote-control", "--name", "x"}
	assert.Equal(t, len(New().Secrets(host)), 0)
}

// TestGatewayHosts verifies that the gateway's host, with its port when
// it has one, is read from the managed settings, and that env vars that
// aren't URLs are skipped.
func TestGatewayHosts(t *testing.T) {
	got, err := gatewayHosts([]byte(managedSettings))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"litellm.example.com"})

	got, err = gatewayHosts([]byte(`{"env": {"ANTHROPIC_BASE_URL": "http://10.0.0.5:4000/v1"}}`))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"10.0.0.5:4000"})

	// Other env vars that aren't strings don't stop it being read.
	got, err = gatewayHosts([]byte(`{"env": {"ANTHROPIC_BASE_URL": "https://litellm.corp", "API_TIMEOUT_MS": 600000, "X": true}}`))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"litellm.corp"})

	got, err = gatewayHosts([]byte(`{"env": {"ANTHROPIC_BASE_URL": 1}}`))
	assert.NilError(t, err)
	assert.Equal(t, len(got), 0)

	got, err = gatewayHosts([]byte(`{"attribution": {}}`))
	assert.NilError(t, err)
	assert.Equal(t, len(got), 0)

	_, err = gatewayHosts([]byte(`not json`))
	assert.Assert(t, err != nil)
}

// TestNetworkAllowlist verifies that Claude Code's endpoints are always
// allowed, and that they're valid network_allowlist entries.
func TestNetworkAllowlist(t *testing.T) {
	cfg := config.Default()
	host := &sandbox.Host{Config: &cfg}

	got := New().NetworkAllowlist(host)
	assert.DeepEqual(t, got, endpoints)

	_, err := netbridge.ParseAllowlist(got)
	assert.NilError(t, err)
}
