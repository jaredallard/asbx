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

// Package sandbox builds the docker run command that isolates a coding
// agent in a container with access to only the working directory. The
// parts specific to an agent are added by its Agent.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	_ "embed"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"git.rgst.io/jaredallard/asbx/internal/clipbridge"
	"git.rgst.io/jaredallard/asbx/internal/config"
	"git.rgst.io/jaredallard/asbx/internal/docker"
	"git.rgst.io/jaredallard/asbx/internal/image"
	"git.rgst.io/jaredallard/asbx/internal/netbridge"
	"git.rgst.io/jaredallard/asbx/internal/opbridge"
	"git.rgst.io/jaredallard/asbx/internal/stdiobridge"
	"git.rgst.io/jaredallard/asbx/internal/term"
	"git.rgst.io/jaredallard/asbx/internal/urlbridge"
	"go.rgst.io/jaredallard/cmdexec/v2"
)

const (
	// imageRepository is the repository of the image the sandbox runs.
	imageRepository = "ghcr.io/jaredallard/asbx"

	// Entrypoint is the command the sandbox runs, with the agent's name
	// and then its arguments.
	Entrypoint = "/opt/asbx/entrypoint.sh"

	// ReadOnlyHostDir is where host files are mounted read-only for the
	// entrypoint to copy into place.
	ReadOnlyHostDir = "/mnt/readonly_host_mnt"

	// sshAuthSock is where the ssh-agent socket is inside the container.
	// Docker for Mac and OrbStack expose the host's agent at this same
	// path in their VM, though it doesn't exist on the host itself.
	sshAuthSock = "/run/host-services/ssh-auth.sock"
)

// podmanSeccompProfile is the seccomp profile the container runs with
// when Podman is enabled: moby's default profile with the syscalls
// Podman needs to create user namespaces and mount in them allowed. See
// tools/gen-seccomp-podman, which generates it.
//
//go:generate go run ../../tools/gen-seccomp-podman embed/seccomp-podman.json
//go:embed embed/seccomp-podman.json
var podmanSeccompProfile []byte

// imageTag is the tag of the image the sandbox runs. Releases set it to
// their own tag with -ldflags, so asbx runs the image released with it,
// whose entrypoint and asbx-op match it, rather than :latest. It's
// rebuilt daily, so it's resolved to a verified digest on every run.
var imageTag = "latest"

// localTag is the tag of the image mise's local task builds from a
// checkout. It's never pushed, so there's no signature to verify, and
// it's run as docker has it.
const localTag = "local"

// version returns the version of asbx, which is the tag of the image it
// runs. Builds that aren't releases are "dev", with the commit they were
// built from when it's known.
func version() string {
	if imageTag != "latest" {
		return imageTag
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}

	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && len(setting.Value) >= 7 {
			return "dev (" + setting.Value[:7] + ")"
		}
	}

	return "dev"
}

// Agent is a coding agent that runs inside the sandbox.
type Agent interface {
	// Name returns the agent's name, as the user knows it. It's also
	// the command the entrypoint sets up for and runs.
	Name() string

	// ProtectedPaths returns the paths, relative to the working
	// directory, that the agent runs code from when it runs on the host,
	// such as its project settings.
	ProtectedPaths() []string

	// Configure adds what the agent needs to run, such as its
	// configuration and protected paths, to run.
	Configure(ctx context.Context, host *Host, run *docker.Run) error

	// Secrets returns the secrets the agent needs for host, which are
	// read from 1Password after the banner is shown.
	Secrets(host *Host) []Secret

	// NetworkAllowlist returns the network_allowlist entries for what
	// the agent needs to connect to for host, such as its API, which are
	// allowed whenever network_allowlist is set.
	NetworkAllowlist(host *Host) []string
}

// authToken returns the token that cli's "auth token" command prints,
// or false when cli isn't installed or logged in. cli's own errors
// aren't shown, since not being logged in isn't one for asbx.
func authToken(ctx context.Context, cli string) (string, bool) {
	out, err := cmdexec.CommandContext(ctx, cli, "auth", "token").Output()
	token := strings.TrimRight(string(out), "\n")
	if err != nil || token == "" {
		return "", false
	}

	return token, true
}

// forgejo passes the host's Forgejo token and fj configuration into the
// container, if fj is logged in. The entrypoint removes the token from
// the configuration, it comes from FORGEJO_TOKEN instead.
func forgejo(ctx context.Context, run *docker.Run) error {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}

	path := filepath.Join(configDir, "fj", "config.json")
	if _, err := os.Stat(path); err != nil {
		return nil
	}

	token, ok := authToken(ctx, "fj")
	if !ok {
		return nil
	}

	run.Secret("FORGEJO_TOKEN", token)
	run.Mount(path, ReadOnlyHostDir+"/fj-config.json", true)

	return nil
}

// github passes the host's GitHub token into the container as GH_TOKEN,
// which gh prefers over its own configuration, if gh is logged in.
func github(ctx context.Context, run *docker.Run) {
	token, ok := authToken(ctx, "gh")
	if !ok {
		return
	}

	run.Secret("GH_TOKEN", token)
}

// extraMounts mounts each of paths read-only at the same path inside
// the container.
func extraMounts(run *docker.Run, paths []string) error {
	for _, path := range paths {
		if path == "" {
			continue
		}

		if _, err := os.Stat(path); err != nil || !filepath.IsAbs(path) {
			return fmt.Errorf("EXTRA_MOUNTS entry %q must be an absolute path that exists", path)
		}

		run.Mount(path, path, true)
	}

	return nil
}

// sshAgent forwards the host's ssh-agent into the container, at
// sshAuthSock.
func sshAgent(host *Host, run *docker.Run, goos string) {
	hostSock := sshAuthSock
	if goos != "darwin" {
		hostSock = os.Getenv("SSH_AUTH_SOCK")

		info, err := os.Stat(hostSock) //nolint:gosec // Why: the user's own ssh-agent socket.
		if err != nil || info.Mode()&fs.ModeSocket == 0 {
			host.Warn("no ssh-agent found at SSH_AUTH_SOCK, git over SSH and commit signing won't work")
			return
		}
	}

	run.Env("SSH_AUTH_SOCK=" + sshAuthSock)
	run.Mount(hostSock, sshAuthSock, false)
}

// opBridge lets op in the container read the refs in entries through
// the host's op. The bridge itself is started by Run, alongside the
// container.
func opBridge(run *docker.Run, entries []string) error {
	allow, err := opbridge.ParseAllowlist(entries)
	if err != nil {
		return err
	}

	if allow.Empty() {
		return nil
	}

	if _, err := cmdexec.LookPath("op"); err != nil {
		return errors.New("op_allowed_secret_refs is set but op isn't installed on this host, install the 1Password CLI")
	}

	run.Env(opbridge.SocketEnv + "=" + opbridge.Socket)

	return nil
}

// hostClipboard returns the host's clipboard, for the container's
// clipboard tools to use through the bridge, or nil when mode doesn't
// forward it or the host has no clipboard tool.
func hostClipboard(mode string) clipbridge.Clipboard {
	if mode != config.ClipboardCopy && mode != config.ClipboardCopyPaste {
		return nil
	}

	cb, err := clipbridge.Detect(runtime.GOOS)
	if err != nil {
		return nil
	}

	return cb
}

// clipboardBridge lets the clipboard tools in the container use the
// host's, as far as mode allows. The bridge itself is started by Run,
// alongside the container. The host lacking a clipboard tool is a
// warning rather than an error, since mode is on by default.
func clipboardBridge(host *Host, run *docker.Run, mode string) {
	if mode != config.ClipboardCopy && mode != config.ClipboardCopyPaste {
		return
	}

	if hostClipboard(mode) == nil {
		host.Warn("clipboard is %s but no clipboard tool was found on this host, install %s", mode, "wl-clipboard, xclip or xsel")
		return
	}

	run.Env(clipbridge.SocketEnv + "=" + clipbridge.Socket)
}

// hostOpener returns what opens URLs on the host, for xdg-open in the
// container to use through the bridge, or nil when enabled is false or
// the host has nothing to open them with.
func hostOpener(enabled bool) urlbridge.Opener {
	if !enabled {
		return nil
	}

	opener, err := urlbridge.Detect(runtime.GOOS)
	if err != nil {
		return nil
	}

	return opener
}

// urlBridge lets xdg-open in the container open URLs in the host's
// browser, when enabled. The bridge itself is started by Run, alongside
// the container. The host lacking xdg-open is a warning rather than an
// error, since enabled is on by default.
func urlBridge(host *Host, run *docker.Run, enabled bool) {
	if !enabled {
		return
	}

	if hostOpener(enabled) == nil {
		host.Warn("open_urls_enabled is set but xdg-open wasn't found on this host, install %s", "xdg-utils")
		return
	}

	run.Env(urlbridge.SocketEnv + "=" + urlbridge.Socket)
}

// networkAllowlist returns the allowlist the container's network is
// limited to, the user's entries and paths and what agent needs, or nil
// when neither network_allowlist nor network_path_allowlist is set.
func networkAllowlist(host *Host, agent Agent) (*netbridge.Allowlist, error) {
	if !host.Config.NetworkRestricted() {
		return nil, nil //nolint:nilnil // Why: nil is no allowlist, not an error.
	}

	allow, err := netbridge.ParseAllowlist(slices.Concat(host.Config.NetworkAllowed(), agent.NetworkAllowlist(host)))
	if err != nil {
		return nil, err
	}

	paths := host.Config.NetworkPaths()

	// Sorted, so that the same bad entry is always reported first.
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		rules := make([]netbridge.PathRule, 0, len(paths[name]))
		for _, rule := range paths[name] {
			rules = append(rules, netbridge.PathRule{Pattern: rule.Path, ReadOnly: rule.ReadOnly})
		}

		if err := allow.AddPaths(name, rules); err != nil {
			return nil, err
		}
	}

	return allow, nil
}

// caBundle is the container's bundle of the certificate authorities it
// trusts, which the network_path_allowlist CA is added to.
const caBundle = "/etc/ssl/certs/ca-certificates.crt"

// proxyURL is the proxy in the container that programs connect
// through when network_allowlist is set.
const proxyURL = "http://" + netbridge.ProxyAddr

// networkBridge runs the container without a network of its own, so
// that it can only connect through the bridge to the host, which only
// connects to what network_allowlist allows. The bridge itself is
// started by Run, alongside the container.
func networkBridge(host *Host, run *docker.Run) {
	run.Arg("--network", "none")
	run.Env(netbridge.SocketEnv + "=" + netbridge.Socket)

	// Both cases, since programs disagree on which they read.
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		run.Env(name + "=" + proxyURL)
		run.Env(strings.ToLower(name) + "=" + proxyURL)
	}

	// socks5h, so the proxy resolves hostnames, there's no DNS here.
	run.Env("ALL_PROXY=socks5h://" + netbridge.ProxyAddr)
	run.Env("all_proxy=socks5h://" + netbridge.ProxyAddr)
	run.Env("NO_PROXY=localhost,127.0.0.1,::1")
	run.Env("no_proxy=localhost,127.0.0.1,::1")

	// Node only uses the proxy variables when told to.
	run.Env("NODE_USE_ENV_PROXY=1")

	// The entrypoint adds the network_path_allowlist CA to the system's
	// bundle, which these point the programs that don't read it, or only
	// read it when they start, at.
	if len(host.Config.NetworkPaths()) > 0 {
		for _, name := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE"} {
			run.Env(name + "=" + caBundle)
		}
	}

	if host.Config.PodmanEnabled {
		host.Warn("with network_allowlist, containers Podman runs can only connect through %s, with --network host", proxyURL)
	}
}

// writePodmanSeccompProfile writes podmanSeccompProfile into the user's
// cache directory, for docker to read, and returns its path. The file
// is named after the profile's checksum, so versions of asbx don't
// overwrite each other's.
func writePodmanSeccompProfile() (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}

	dir := filepath.Join(cacheDir, "asbx")
	path := filepath.Join(dir, fmt.Sprintf("seccomp-podman-%08x.json", crc32.ChecksumIEEE(podmanSeccompProfile)))
	if data, err := os.ReadFile(path); err == nil && bytes.Equal(data, podmanSeccompProfile) { //nolint:gosec // Why: asbx's own cache file.
		return path, nil
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}

	// Written beside it then renamed, so a run started at the same time
	// never reads part of it.
	f, err := os.CreateTemp(dir, ".seccomp-podman-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // Why: it's already gone once renamed.

	if _, err := f.Write(podmanSeccompProfile); err != nil {
		f.Close() //nolint:errcheck,gosec // Why: the write already failed.
		return "", err
	}

	if err := f.Close(); err != nil {
		return "", err
	}

	return path, os.Rename(f.Name(), path)
}

// podman lets the agent run containers with rootless Podman, in user
// namespaces nested in the container. That needs no more capabilities,
// only a seccomp profile that allows the syscalls to create and mount in
// them. Docker's /proc masks stay in place. id names the volume its
// images and containers are kept in.
func podman(run *docker.Run, id string) error {
	profile, err := writePodmanSeccompProfile()
	if err != nil {
		return fmt.Errorf("failed to write the seccomp profile for podman: %w", err)
	}

	run.Arg("--security-opt", "seccomp="+profile)

	// pasta, Podman's rootless networking, creates a tap device.
	run.Arg("--device", "/dev/net/tun")

	// Podman's storage can't be on the container's own overlayfs.
	run.Volume("asbx-" + id + "-containers:/home/ubuntu/.local/share/containers")

	run.Env("ASBX_PODMAN=1")
	run.Env("DOCKER_HOST=unix:///run/user/1000/podman/podman.sock")

	return nil
}

// protectRepository mounts the files in the working directory that
// could result in execution on the host read-only, including those of
// each of agents.
func protectRepository(host *Host, run *docker.Run, agents []Agent) error {
	paths := []string{projectConfigFile}

	// A symlinked .git isn't followed, so the agent can't point it
	// somewhere for us to create hooks in.
	gitDir := filepath.Join(host.WorkDir, ".git")
	if info, err := os.Lstat(gitDir); err == nil && info.IsDir() {
		// Created so it's protected before the agent can add hooks.
		if err := os.MkdirAll(filepath.Join(gitDir, "hooks"), 0o750); err != nil {
			return err
		}

		paths = append(paths, ".git/config", ".git/hooks")
	}

	// Every agent's, not only the running one's, since the host may run
	// any of them in the working directory afterwards. docker refuses to
	// mount a path twice.
	for _, agent := range agents {
		paths = append(paths, agent.ProtectedPaths()...)
	}

	slices.Sort(paths)
	host.protectPaths(run, slices.Compact(paths)...)

	return nil
}

// configure adds the options from the host's configuration that aren't
// specific to an agent, and protects the files of each of agents.
func configure(ctx context.Context, host *Host, run *docker.Run, agents []Agent) error {
	cfg := host.Config

	if err := opBridge(run, cfg.OPAllowedSecretRefs); err != nil {
		return err
	}

	clipboardBridge(host, run, cfg.Clipboard)
	urlBridge(host, run, cfg.OpenURLsEnabled)

	if cfg.ForgejoEnabled {
		if err := forgejo(ctx, run); err != nil {
			return err
		}
	}

	if cfg.GitHubEnabled {
		github(ctx, run)
	}

	if err := extraMounts(run, cfg.ExtraMounts); err != nil {
		return err
	}

	sshAgent(host, run, runtime.GOOS)

	switch {
	case cfg.NetworkRestricted():
		networkBridge(host, run)
	case cfg.NetworkHost:
		run.Arg("--network", "host")
	default:
		run.Arg("--add-host", "host.docker.internal:host-gateway")
	}

	return protectRepository(host, run, agents)
}

// Build returns the docker run arguments that run agent in a sandbox
// for host. known are every agent asbx can run, whose files are
// protected whichever runs, and may include agent.
// The secrets from 1Password aren't added, [Run] reads them.
func Build(ctx context.Context, host *Host, agent Agent, known []Agent) (*docker.Run, error) {
	run := &docker.Run{}
	run.Arg("--rm", "-it")
	run.Env("TERM")
	run.Env("COLORTERM")
	run.Mount(filepath.Join(host.Home, ".gitconfig"), ReadOnlyHostDir+"/.gitconfig", true)

	// Tools mise installs persist in volumes per working directory.
	id := host.ID()
	run.Volume("asbx-" + id + "-mise-shims:/home/ubuntu/.local/share/mise")
	run.Volume("asbx-" + id + "-mise-state:/home/ubuntu/.local/state/mise")
	run.Volume("asbx-" + id + "-mise-cache:/home/ubuntu/.cache/mise")

	// Named so the op bridge can find it. The random suffix lets more
	// than one run in the same directory.
	run.SetName("asbx-" + id + "-" + strings.ToLower(rand.Text()[:8]))

	// Checked before anything is started, so a bad entry fails first.
	if _, err := networkAllowlist(host, agent); err != nil {
		return nil, err
	}

	agents := append([]Agent{agent}, known...)
	if err := configure(ctx, host, run, agents); err != nil {
		return nil, err
	}

	if host.Config.PodmanEnabled {
		if err := podman(run, id); err != nil {
			return nil, err
		}
	}

	if err := agent.Configure(ctx, host, run); err != nil {
		return nil, err
	}

	// The working directory is at the same path inside the container,
	// so paths, and agents' per-directory state, match the host's.
	run.Volume(host.PWD + ":" + host.PWD)
	run.Arg("--workdir", host.PWD)

	// NewHost had the user trust the working directory, so the agent
	// doesn't need to ask, and its own record of the answer wouldn't
	// outlive the container. It's the path the agent sees.
	run.Env("ASBX_TRUSTED_DIR=" + host.PWD)
	run.Arg(
		"--cap-drop", "ALL",
		"--cap-add", "CHOWN",
		"--cap-add", "DAC_OVERRIDE",
		"--cap-add", "FOWNER",
		"--cap-add", "SETGID",
		"--cap-add", "SETUID",
	)

	return run, nil
}

// resolveImage returns the image the sandbox runs, verified as for
// [image.Resolver.Resolve], showing the user at t when it's pulled and
// anything they're warned about. The image built locally isn't.
func resolveImage(ctx context.Context, t *term.Terminal) (string, error) {
	if imageTag == localTag {
		return imageRepository + ":" + localTag, nil
	}

	resolver, err := image.New()
	if err != nil {
		return "", err
	}

	resolver.Pulling = func(string) { step(t, "pulling image") }

	return resolver.Resolve(ctx, imageRepository, imageTag, func(format string, args ...any) {
		warn(t, fmt.Sprintf(format, args...))
	})
}

// Run runs agent in a sandbox for host with args, attached to the
// terminal, until it exits. known are as for [Build]. A non-zero exit is
// returned as a [docker.ExitError].
func Run(ctx context.Context, host *Host, agent Agent, known []Agent, args []string) error {
	host.Args = args

	run, err := Build(ctx, host, agent, known)
	if err != nil {
		return err
	}

	secrets, err := secretsFor(host, agent)
	if err != nil {
		return err
	}

	allow, err := opbridge.ParseAllowlist(host.Config.OPAllowedSecretRefs)
	if err != nil {
		return err
	}

	network, err := networkAllowlist(host, agent)
	if err != nil {
		return err
	}

	// The banner is shown first, so the user knows what's starting while
	// the image is pulled, and when 1Password asks to be unlocked, or to
	// create a secret.
	t := term.New()
	announce(t, host, agent, run, allow, network, secrets)

	// Before the secrets, so an image that can't be verified fails before
	// 1Password is asked for anything.
	ref, err := resolveImage(ctx, t)
	if err != nil {
		return err
	}

	if err := addSecrets(ctx, t, run, secrets...); err != nil {
		return err
	}

	cb := hostClipboard(host.Config.Clipboard)
	opener := hostOpener(host.Config.OpenURLsEnabled)

	// Only for the container and this host to know, so it's made after
	// the banner, which lists the secrets, and never written anywhere.
	var tlsConfig *tls.Config
	if !allow.Empty() || cb != nil || opener != nil || network != nil {
		session, err := stdiobridge.NewSession()
		if err != nil {
			return err
		}

		run.Secret(stdiobridge.KeyEnv, session.Env())
		tlsConfig = session.ServerConfig()
	}

	// Serves the hosts network_path_allowlist limits, so their requests
	// can be read. Its key never leaves this process; the container only
	// gets its certificate, to trust.
	var ca *netbridge.CA
	if network != nil && network.PathHosts() > 0 {
		ca, err = netbridge.NewCA(network.InterceptDomains())
		if err != nil {
			return err
		}

		run.Env(netbridge.CAEnv + "=" + ca.Env())
	}

	starting(t, agent.Name())

	cmd := append([]string{Entrypoint, agent.Name()}, args...)

	// The bridges run for as long as the container does.
	bridgeCtx, stopBridges := context.WithCancel(ctx)

	var wg sync.WaitGroup
	if !allow.Empty() {
		wg.Go(func() {
			opbridge.Run(bridgeCtx, run.Name(), tlsConfig, allow)
		})
	}

	if cb != nil {
		wg.Go(func() {
			clipbridge.Run(bridgeCtx, run.Name(), host.Config.Clipboard, tlsConfig, cb)
		})
	}

	if opener != nil {
		wg.Go(func() {
			urlbridge.Run(bridgeCtx, run.Name(), tlsConfig, opener)
		})
	}

	if network != nil {
		wg.Go(func() {
			netbridge.Run(bridgeCtx, run.Name(), tlsConfig, network, ca)
		})
	}

	err = docker.Exec(ctx, run, ref, cmd)
	stopBridges()
	wg.Wait()

	goodbye(t, err)

	return err
}
