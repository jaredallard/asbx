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
