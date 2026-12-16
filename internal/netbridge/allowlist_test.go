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

package netbridge

import (
	"net/netip"
	"testing"

	"gotest.tools/v3/assert"
)

// TestParseAllowlistInvalid verifies that entries that aren't a domain,
// wildcard domain, IP or CIDR, or have a bad port, are errors that name
// the entry.
func TestParseAllowlistInvalid(t *testing.T) {
	for _, entry := range []string{
		"*",
		"*.",
		"foo.*.com",
		"exa mple.com",
		"https://example.com",
		"example.com:0",
		"example.com:65536",
		"example.com:http",
		"10.0.0.0/33",
		"[::1",
		"[::1]x",
		"[::1]:",
		"a..b",
	} {
		t.Run(entry, func(t *testing.T) {
			_, err := ParseAllowlist([]string{entry})
			assert.ErrorContains(t, err, entry)
		})
	}
}

// TestParseAllowlistLen verifies that empty entries are skipped.
func TestParseAllowlistLen(t *testing.T) {
	allow, err := ParseAllowlist([]string{"example.com", "", "  ", "10.0.0.0/8"})
	assert.NilError(t, err)
	assert.Equal(t, allow.Len(), 2)
}

// TestAllowsDomain verifies which hostnames and ports the domain
// entries allow, in particular that a wildcard only matches subdomains
// and that a port limits an entry to it.
func TestAllowsDomain(t *testing.T) {
	allow, err := ParseAllowlist([]string{
		"example.com",
		"*.wild.example.org",
		"ssh.example.net:22",
		"Upper.Example.",
		"10.0.0.0/8",
	})
	assert.NilError(t, err)

	tests := []struct {
		host string
		port int
		want bool
	}{
		{host: "example.com", port: 443, want: true},
		{host: "EXAMPLE.com.", port: 80, want: true},
		{host: "sub.example.com", port: 443, want: false},
		{host: "notexample.com", port: 443, want: false},
		{host: "wild.example.org", port: 443, want: false},
		{host: "a.wild.example.org", port: 443, want: true},
		{host: "a.b.wild.example.org", port: 443, want: true},
		{host: "awild.example.org", port: 443, want: false},
		{host: "ssh.example.net", port: 22, want: true},
		{host: "ssh.example.net", port: 443, want: false},
		{host: "upper.example", port: 443, want: true},
		{host: "10.1.2.3", port: 443, want: false},
	}

	for _, tt := range tests {
		assert.Check(t, allow.AllowsDomain(tt.host, tt.port) == tt.want, "%s:%d", tt.host, tt.port)
	}
}

// TestAllowsAddr verifies which IPs and ports the IP and CIDR entries
// allow, including IPv6 and IPv4-mapped IPv6 addresses.
func TestAllowsAddr(t *testing.T) {
	allow, err := ParseAllowlist([]string{
		"10.0.0.0/8",
		"192.168.1.5:5432",
		"fd00::/8",
		"[::1]:22",
		"[2001:db8::/32]:443",
		"10.1.2.3/8",
		"example.com",
	})
	assert.NilError(t, err)

	tests := []struct {
		addr string
		port int
		want bool
	}{
		{addr: "10.255.0.1", port: 1, want: true},
		{addr: "11.0.0.1", port: 443, want: false},
		{addr: "::ffff:10.0.0.1", port: 443, want: true},
		{addr: "192.168.1.5", port: 5432, want: true},
		{addr: "192.168.1.5", port: 5433, want: false},
		{addr: "192.168.1.6", port: 5432, want: false},
		{addr: "fd12::1", port: 80, want: true},
		{addr: "::1", port: 22, want: true},
		{addr: "::1", port: 23, want: false},
		{addr: "2001:db8::1", port: 443, want: true},
		{addr: "2001:db8::1", port: 80, want: false},
	}

	for _, tt := range tests {
		got := allow.AllowsAddr(netip.MustParseAddr(tt.addr), tt.port)
		assert.Check(t, got == tt.want, "%s:%d", tt.addr, tt.port)
	}
}

// TestZeroAllowlist verifies that the zero value allows nothing.
func TestZeroAllowlist(t *testing.T) {
	var allow Allowlist
	assert.Check(t, !allow.AllowsDomain("example.com", 443))
	assert.Check(t, !allow.AllowsAddr(netip.MustParseAddr("127.0.0.1"), 80))
}

// TestCanonicalHost verifies that hosts are normalized, that brackets
// are only removed from around IPv6 addresses, and that brackets around
// anything else are refused, so that no check can be shown a different
// host than another.
func TestCanonicalHost(t *testing.T) {
	tests := []struct {
		host string
		want string
		err  bool
	}{
		{host: "Example.COM.", want: "example.com"},
		{host: "10.0.0.1", want: "10.0.0.1"},
		{host: "::1", want: "::1"},
		{host: "[::1]", want: "::1"},
		{host: "[::ffff:10.0.0.1]", want: "::ffff:10.0.0.1"},
		{host: "", err: true},
		{host: "[]", err: true},
		{host: "[example.com]", err: true},
		{host: "[example.com", err: true},
		{host: "example.com]", err: true},
		{host: "[EXAMPLE.com.]", err: true},
		{host: "[10.0.0.1]", err: true},
		{host: "[::1", err: true},
		{host: "ex[ample.com", err: true},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			got, err := canonicalHost(tt.host)
			if tt.err {
				assert.Assert(t, err != nil, "got %q", got)
				return
			}

			assert.NilError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

// TestAddPathsInvalid verifies that path entries that aren't a domain or
// wildcard domain, or have a path that isn't clean or absolute, are
// errors that name the host.
func TestAddPathsInvalid(t *testing.T) {
	tests := []struct {
		host  string
		paths []string
		err   string
	}{
		{host: "10.0.0.1", paths: []string{"/a"}, err: "must be a domain"},
		{host: "10.0.0.0/8", paths: []string{"/a"}, err: "must be a domain"},
		{host: "[::1]:443", paths: []string{"/a"}, err: "must be a domain"},
		{host: "*", paths: []string{"/a"}, err: "must be a domain"},
		{host: "exa mple.com", paths: []string{"/a"}, err: "must be a domain"},
		{host: "example.com:0", paths: []string{"/a"}, err: "invalid port"},
		{host: "example.com", err: "has no paths"},
		{host: "example.com", paths: []string{"a/b"}, err: "must start with /"},
		{host: "example.com", paths: []string{"/a/../b"}, err: "must start with /"},
		{host: "example.com", paths: []string{"/a//b"}, err: "must start with /"},
		{host: "example.com", paths: []string{"/a/"}, err: "must start with /"},
		{host: "example.com", paths: []string{"/a;b"}, err: "can't contain ;"},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			var rules []PathRule
			for _, p := range tt.paths {
				rules = append(rules, PathRule{Pattern: p})
			}

			err := (&Allowlist{}).AddPaths(tt.host, rules)
			assert.ErrorContains(t, err, `invalid network_path_allowlist entry "`+tt.host+`"`)
			assert.ErrorContains(t, err, tt.err)
		})
	}
}

// TestPathRules verifies which hosts and ports path entries limit, that
// they win over an entry allowing all of a host, and that the hosts they
// limit are allowed to be resolved.
func TestPathRules(t *testing.T) {
	allow, err := ParseAllowlist([]string{"github.com", "other.test"})
	assert.NilError(t, err)

	assert.NilError(t, allow.AddPaths("github.com", []PathRule{{Pattern: "/a/**"}}))
	assert.NilError(t, allow.AddPaths("GitHub.com", []PathRule{{Pattern: "/b/[x]?", ReadOnly: true}}))
	assert.NilError(t, allow.AddPaths("*.forge.test:8443", []PathRule{{Pattern: "/c/*"}}))

	rules, limited := allow.pathRules("github.com", 443)
	assert.Assert(t, limited)
	assert.DeepEqual(t, rules, []PathRule{
		{Pattern: "/a/**"},
		// Only * and ** are special.
		{Pattern: `/b/\[x]\?`, ReadOnly: true},
	})

	// Port 22 is still allowed by the github.com entry, in full.
	_, limited = allow.pathRules("github.com", 22)
	assert.Assert(t, !limited)
	assert.Assert(t, allow.AllowsDomain("github.com", 22))

	_, limited = allow.pathRules("git.forge.test.", 8443)
	assert.Assert(t, limited)
	assert.Assert(t, allow.AllowsDomain("git.forge.test", 8443))

	_, limited = allow.pathRules("forge.test", 8443)
	assert.Assert(t, !limited)
	assert.Assert(t, !allow.AllowsDomain("forge.test", 8443))
	assert.Assert(t, !allow.AllowsDomain("git.forge.test", 443))

	_, limited = allow.pathRules("other.test", 443)
	assert.Assert(t, !limited)

	assert.DeepEqual(t, allow.InterceptDomains(), []string{"github.com", ".forge.test"})
	assert.Equal(t, allow.PathHosts(), 3)
	assert.Equal(t, allow.Len(), 2)
}
