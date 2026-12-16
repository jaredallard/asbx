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

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v4"
	"gotest.tools/v3/assert"
)

// configFiles returns each of contents as a configuration file, named in
// order.
func configFiles(contents ...string) []File {
	var files []File
	for i, content := range contents {
		path := string(rune('a'+i)) + ".yaml"
		files = append(files, File{Path: path, Data: []byte(content)})
	}

	return files
}

// defaults returns [Default] changed by change, so that a case shows
// only how it differs from the defaults.
func defaults(change func(*Config)) Config {
	cfg := Default()
	change(&cfg)

	return cfg
}

// TestReadFile verifies that a configuration file is read with the path
// it was read from.
func TestReadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	assert.NilError(t, os.WriteFile(path, []byte("network_host: true\n"), 0o600))

	got, err := ReadFile(path)
	assert.NilError(t, err)
	assert.DeepEqual(t, got, File{Path: path, Data: []byte("network_host: true\n")})
}

// TestReadFileMissing verifies that a configuration file that doesn't
// exist is read as empty rather than treated as an error.
func TestReadFileMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")

	got, err := ReadFile(path)
	assert.NilError(t, err)
	assert.Equal(t, got.Path, path)
	assert.Equal(t, len(got.Data), 0)
}

// TestLoad verifies that configuration files are decoded and merged,
// with later files overriding the options they set.
func TestLoad(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  Config
	}{
		{
			name:  "Empty",
			files: []string{"", "# only a comment\n"},
			want:  defaults(func(*Config) {}),
		},
		{
			name:  "Comments",
			files: []string{"# a comment\n\nnetwork_host: true # trailing\n"},
			want:  defaults(func(c *Config) { c.NetworkHost = true }),
		},
		{
			name: "AllOptions",
			files: []string{`
agent: codex
forgejo_enabled: true
github_enabled: true
clipboard: copy_paste
open_urls_enabled: true
network_host: true
podman_enabled: true
op_allowed_secret_refs:
  - op://x/y/*
  - op://x/z/w
extra_mounts: [/a, /b]
extra_secret_env_vars:
  GITHUB_TOKEN: op://a b/c:d/e
claude:
  oauth_token_secret_ref: op://f/g
  litellm_token_secret_ref: 'op://"h"/i'
  mirror_managed_settings: true
  mirror_projects: true
  home: asbx
codex:
  api_key_secret_ref: op://j/k
`},
			want: Config{
				Agent:               "codex",
				ForgejoEnabled:      true,
				GitHubEnabled:       true,
				Clipboard:           ClipboardCopyPaste,
				OpenURLsEnabled:     true,
				NetworkHost:         true,
				PodmanEnabled:       true,
				OPAllowedSecretRefs: []string{"op://x/y/*", "op://x/z/w"},
				ExtraMounts:         []string{"/a", "/b"},
				ExtraSecretEnvVars:  map[string]string{"GITHUB_TOKEN": "op://a b/c:d/e"},
				Claude: Claude{
					OAuthTokenSecretRef:   "op://f/g",
					LiteLLMTokenSecretRef: `op://"h"/i`,
					MirrorManagedSettings: true,
					MirrorProjects:        true,
					Home:                  ClaudeHomeASBX,
				},
				Codex: Codex{APIKeySecretRef: "op://j/k"},
			},
		},
		{
			name: "LaterFileOverrides",
			files: []string{
				"network_host: true\nforgejo_enabled: false\n",
				"network_host: false\n",
			},
			want: defaults(func(c *Config) { c.ForgejoEnabled = false }),
		},
		{
			name:  "DefaultsTurnedOff",
			files: []string{"forgejo_enabled: false\ngithub_enabled: false\nopen_urls_enabled: false\n"},
			want: defaults(func(c *Config) {
				c.ForgejoEnabled, c.GitHubEnabled, c.OpenURLsEnabled = false, false, false
			}),
		},
		{
			name: "LaterNestedOptionOverrides",
			files: []string{
				"claude:\n  mirror_projects: true\n  oauth_token_secret_ref: op://a/b/c\n",
				"claude:\n  oauth_token_secret_ref: op://d/e/f\n",
			},
			want: defaults(func(c *Config) {
				c.Claude.MirrorProjects = true
				c.Claude.OAuthTokenSecretRef = "op://d/e/f"
			}),
		},
		{
			name:  "LaterClaudeHomeOverrides",
			files: []string{"claude:\n  home: asbx\n", "claude:\n  home: project\n"},
			want:  defaults(func(c *Config) { c.Claude.Home = ClaudeHomeProject }),
		},
		{
			name:  "LaterAgentOverrides",
			files: []string{"agent: claude\n", "agent: codex\n"},
			want:  defaults(func(c *Config) { c.Agent = "codex" }),
		},
		{
			name: "LaterListReplaces",
			files: []string{
				"extra_mounts: [/a, /b]\n",
				"extra_mounts: [/c]\n",
			},
			want: defaults(func(c *Config) { c.ExtraMounts = []string{"/c"} }),
		},
		{
			name: "SecretsMergeByName",
			files: []string{
				"extra_secret_env_vars:\n  A: op://a/a/a\n  B: op://b/b/b\n",
				"extra_secret_env_vars:\n  B: ''\n  C: op://c/c/c\n",
			},
			want: defaults(func(c *Config) {
				c.ExtraSecretEnvVars = map[string]string{"A": "op://a/a/a", "B": "", "C": "op://c/c/c"}
			}),
		},
		{
			name: "EmptyValuesUnset",
			files: []string{
				"extra_mounts: [/a]\nextra_secret_env_vars: {A: op://a/a/a}\nclaude:\n  oauth_token_secret_ref: op://a/b/c\n",
				"extra_mounts: null\nextra_secret_env_vars: ~\nclaude:\n  oauth_token_secret_ref: ''\n",
			},
			want: defaults(func(c *Config) { c.Claude.OAuthTokenSecretRef = "" }),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(configFiles(tt.files...)...)
			assert.NilError(t, err)
			assert.DeepEqual(t, *got, tt.want)
		})
	}
}

// TestLoadMissingFiles verifies that configuration files that don't
// exist, read as empty, leave the defaults.
func TestLoadMissingFiles(t *testing.T) {
	got, err := Load(File{Path: "missing.yaml"})
	assert.NilError(t, err)
	assert.DeepEqual(t, *got, Default())
}

// TestExampleRefs verifies that the example configuration's 1Password
// refs are the defaults, which asbx offers to create, so the two can't
// drift apart.
func TestExampleRefs(t *testing.T) {
	got, err := Load(File{Path: "config.example.yaml", Data: Example})
	assert.NilError(t, err)

	want := Default()
	assert.Equal(t, got.Claude.OAuthTokenSecretRef, want.Claude.OAuthTokenSecretRef)
	assert.Equal(t, got.Codex.APIKeySecretRef, want.Codex.APIKeySecretRef)
}

// TestLoadErrors verifies that malformed configuration is rejected
// with the file and line it was found on.
func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "UnknownOption",
			content: "network_host: true\nnetwork_hots: true\n",
			want:    "line 2: field network_hots not found",
		},
		{
			// The old KEY=value names aren't accepted as YAML keys.
			name:    "OldOptionName",
			content: "NETWORK_HOST: true\n",
			want:    "line 1: field NETWORK_HOST not found",
		},
		{
			// Replaced by op_allowed_secret_refs, so it's an error rather
			// than silently doing nothing.
			name:    "RemovedServiceAccountOption",
			content: "OP_SERVICE_ACCOUNT_TOKEN_SECRET_REF: op://a/b/c\n",
			want:    "line 1: field OP_SERVICE_ACCOUNT_TOKEN_SECRET_REF not found",
		},
		{
			name:    "UnknownNestedOption",
			content: "claude:\n  mirror_project: true\n",
			want:    "line 2: field mirror_project not found",
		},
		{
			name:    "UnknownCodexOption",
			content: "codex:\n  api_key: op://a/b/c\n",
			want:    "line 2: field api_key not found",
		},
		{
			name:    "OldFormat",
			content: "NETWORK_HOST=true\n",
			want:    "cannot construct !!str `NETWORK...` into config.Config",
		},
		{
			name:    "Malformed",
			content: "extra_mounts: [/a\n",
			want:    "line 2: did not find expected ',' or ']'",
		},
		{
			name:    "ListForScalar",
			content: "claude:\n  oauth_token_secret_ref: [op://a/b/c]\n",
			want:    "line 2: cannot construct !!seq into string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(configFiles(tt.content)...)
			assert.ErrorContains(t, err, "a.yaml: ")
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// TestLoadInvalidValue verifies that a value that doesn't decode as its
// option's type, such as a non-boolean network_host, is rejected.
func TestLoadInvalidValue(t *testing.T) {
	_, err := Load(configFiles("network_host: maybe\n")...)

	var loadErr *yaml.LoadErrors
	assert.Assert(t, errors.As(err, &loadErr), "Load() = %v, want *yaml.LoadErrors", err)
}

// TestLoadClipboard verifies that the clipboard option defaults to
// copy, accepts each mode and rejects anything else.
func TestLoadClipboard(t *testing.T) {
	cfg, err := Load()
	assert.NilError(t, err)
	assert.Equal(t, cfg.Clipboard, ClipboardCopy)

	for _, mode := range []string{ClipboardOff, ClipboardCopy, ClipboardCopyPaste} {
		cfg, err := Load(configFiles("clipboard: " + mode + "\n")...)
		assert.NilError(t, err)
		assert.Equal(t, cfg.Clipboard, mode)
	}

	_, err = Load(configFiles("clipboard: paste\n")...)
	assert.ErrorContains(t, err, `invalid clipboard "paste"`)
}

// TestLoadOpenURLs verifies that opening URLs is on by default, since
// agents log in with it, and that a file can turn it off.
func TestLoadOpenURLs(t *testing.T) {
	cfg, err := Load()
	assert.NilError(t, err)
	assert.Equal(t, cfg.OpenURLsEnabled, true)

	cfg, err = Load(configFiles("open_urls_enabled: false\n")...)
	assert.NilError(t, err)
	assert.Equal(t, cfg.OpenURLsEnabled, false)
}

// TestLoadNetworkAllowlist verifies that the network is unrestricted
// unless network_allowlist is set, that an empty list still restricts
// it, that a later file replaces or unsets it, and that it can't be
// combined with network_host.
func TestLoadNetworkAllowlist(t *testing.T) {
	tests := []struct {
		name       string
		files      []string
		restricted bool
		want       []string
	}{
		{name: "Unset", files: []string{""}},
		{name: "Null", files: []string{"network_allowlist: null\n"}},
		{name: "Empty", files: []string{"network_allowlist: []\n"}, restricted: true, want: []string{}},
		{
			name:       "List",
			files:      []string{"network_allowlist: [github.com, '*.npmjs.org', 10.0.0.0/8]\n"},
			restricted: true,
			want:       []string{"github.com", "*.npmjs.org", "10.0.0.0/8"},
		},
		{
			name:       "LaterFileReplaces",
			files:      []string{"network_allowlist: [a.com, b.com]\n", "network_allowlist: [c.com]\n"},
			restricted: true,
			want:       []string{"c.com"},
		},
		{
			name:       "LaterFileKeeps",
			files:      []string{"network_allowlist: [a.com]\n", "network_host: false\n"},
			restricted: true,
			want:       []string{"a.com"},
		},
		{
			name:  "LaterFileUnsets",
			files: []string{"network_allowlist: [a.com]\n", "network_allowlist: ~\n"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(configFiles(tt.files...)...)
			assert.NilError(t, err)
			assert.Equal(t, cfg.NetworkRestricted(), tt.restricted)
			assert.DeepEqual(t, cfg.NetworkAllowed(), tt.want)
		})
	}

	_, err := Load(configFiles("network_host: true\n", "network_allowlist: []\n")...)
	assert.ErrorContains(t, err, "network_host can't be set with network_allowlist")
}

// TestLoadNetworkPathAllowlist verifies that rules are a path or a map
// with path and read_only, that hosts merge across files and can be
// removed, that it limits the network by itself, and that bad rules are
// errors.
func TestLoadNetworkPathAllowlist(t *testing.T) {
	tests := []struct {
		name       string
		files      []string
		restricted bool
		want       map[string][]PathRule
		err        string
	}{
		{name: "Unset", files: []string{""}, want: map[string][]PathRule{}},
		{name: "Empty", files: []string{"network_path_allowlist: {}\n"}, restricted: true, want: map[string][]PathRule{}},
		{
			name: "Rules",
			files: []string{`network_path_allowlist:
  github.com:
    - /a/b/**
    - {path: /a/b.git/**, read_only: true}
`},
			restricted: true,
			want: map[string][]PathRule{"github.com": {
				{Path: "/a/b/**"},
				{Path: "/a/b.git/**", ReadOnly: true},
			}},
		},
		{
			name: "MergedByHost",
			files: []string{
				"network_path_allowlist: {a.com: [/a], b.com: [/b]}\n",
				"network_path_allowlist: {b.com: [/c], c.com: [/d]}\n",
			},
			restricted: true,
			want: map[string][]PathRule{
				"a.com": {{Path: "/a"}},
				"b.com": {{Path: "/c"}},
				"c.com": {{Path: "/d"}},
			},
		},
		{
			name: "HostRemoved",
			files: []string{
				"network_path_allowlist: {a.com: [/a], b.com: [/b]}\n",
				"network_path_allowlist: {a.com: ~, b.com: []}\n",
			},
			restricted: true,
			want:       map[string][]PathRule{},
		},
		{
			name: "Unsets",
			files: []string{
				"network_path_allowlist: {a.com: [/a]}\n",
				"network_path_allowlist: ~\n",
			},
			want: map[string][]PathRule{},
		},
		{
			name:  "UnknownField",
			files: []string{"network_path_allowlist: {a.com: [{path: /a, readonly: true}]}\n"},
			err:   "readonly",
		},
		{
			name:  "Relative",
			files: []string{"network_path_allowlist: {a.com: [a/b]}\n"},
			err:   `invalid network_path_allowlist path "a/b" for a.com`,
		},
		{
			name:  "NetworkHost",
			files: []string{"network_host: true\nnetwork_path_allowlist: {a.com: [/a]}\n"},
			err:   "network_host can't be set",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(configFiles(tt.files...)...)
			if tt.err != "" {
				assert.ErrorContains(t, err, tt.err)
				return
			}

			assert.NilError(t, err)
			assert.Equal(t, cfg.NetworkRestricted(), tt.restricted)
			assert.DeepEqual(t, cfg.NetworkPaths(), tt.want)
		})
	}
}
