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
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// anyPort is the port of an entry that doesn't name one.
const anyPort = 0

// domainEntry is a domain the container may connect to.
type domainEntry struct {
	// name is the domain, lowercase and without a trailing dot. When
	// wildcard is set, it's the domain whose subdomains match.
	name string

	// wildcard matches the subdomains of name, at any depth, but not
	// name itself.
	wildcard bool

	// port is the only port allowed, or [anyPort].
	port int
}

// prefixEntry is a range of IPs the container may connect to.
type prefixEntry struct {
	prefix netip.Prefix

	// port is the only port allowed, or [anyPort].
	port int
}

// Allowlist is the domains and IP ranges the container may connect to.
// The zero value allows nothing.
type Allowlist struct {
	domains  []domainEntry
	prefixes []prefixEntry
}

// ParseAllowlist parses entries, each one of:
//
//   - a domain, such as example.com, which matches only itself.
//   - a wildcard domain, such as *.example.com, which matches the
//     subdomains of example.com at any depth, but not example.com.
//   - an IP, such as 10.1.2.3 or ::1.
//   - a CIDR, such as 10.0.0.0/8 or fd00::/8.
//
// Each may end in :port to allow only that port, with IPv6 addresses
// and CIDRs in brackets, such as [::1]:22 or [fd00::/8]:443. Empty
// entries are skipped.
func ParseAllowlist(entries []string) (*Allowlist, error) {
	allow := &Allowlist{}
	for _, entry := range entries {
		if err := allow.add(entry); err != nil {
			return nil, fmt.Errorf("invalid network_allowlist entry %q: %w", entry, err)
		}
	}

	return allow, nil
}

// add parses entry, as for [ParseAllowlist], and adds it.
func (a *Allowlist) add(entry string) error {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return nil
	}

	host, port, err := splitPort(entry)
	if err != nil {
		return err
	}

	if strings.Contains(host, "/") {
		prefix, err := netip.ParsePrefix(host)
		if err != nil {
			return err
		}

		a.prefixes = append(a.prefixes, prefixEntry{prefix: prefix.Masked(), port: port})

		return nil
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		a.prefixes = append(a.prefixes, prefixEntry{prefix: netip.PrefixFrom(addr, addr.BitLen()), port: port})

		return nil
	}

	domain := normalizeHost(host)
	if domain == "*" {
		return errors.New("* allows everything, unset network_allowlist instead")
	}

	name, wildcard := strings.CutPrefix(domain, "*.")
	if !validDomain(name) {
		return errors.New("must be a domain, *.domain, IP or CIDR")
	}

	a.domains = append(a.domains, domainEntry{name: name, wildcard: wildcard, port: port})

	return nil
}

// splitPort splits entry into its host and its port, which is
// [anyPort] when it doesn't have one. IPv6 addresses and CIDRs only
// have a port when they're in brackets.
func splitPort(entry string) (host string, port int, err error) {
	if rest, ok := strings.CutPrefix(entry, "["); ok {
		var after string
		host, after, ok = strings.Cut(rest, "]")
		if !ok {
			return "", 0, errors.New("missing ]")
		}

		if after == "" {
			return host, anyPort, nil
		}

		portStr, ok := strings.CutPrefix(after, ":")
		if !ok {
			return "", 0, fmt.Errorf("unexpected %q after ]", after)
		}

		port, err = parsePort(portStr)

		return host, port, err
	}

	// More than one colon is an IPv6 address or CIDR without brackets,
	// which can't have a port.
	if strings.Count(entry, ":") != 1 {
		return entry, anyPort, nil
	}

	host, portStr, _ := strings.Cut(entry, ":")
	port, err = parsePort(portStr)

	return host, port, err
}

// parsePort parses s as a TCP port.
func parsePort(s string) (int, error) {
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", s)
	}

	return port, nil
}

// normalizeHost returns host lowercase and without a trailing dot, so
// that it compares equal to every way of writing it.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// validDomain reports whether name, which has been normalized, is a
// domain: dot separated labels of letters, digits, hyphens and
// underscores.
func validDomain(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}

	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 {
			return false
		}

		for _, r := range label {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			default:
				return false
			}
		}
	}

	return true
}

// portMatches reports whether port is allowed by an entry for want.
func portMatches(want, port int) bool {
	return want == anyPort || want == port
}

// AllowsDomain reports whether a domain entry allows host on port.
// IP entries don't match hostnames: a hostname has to be allowed by a
// domain entry before it's resolved at all.
func (a *Allowlist) AllowsDomain(host string, port int) bool {
	host = normalizeHost(host)
	for _, entry := range a.domains {
		if !portMatches(entry.port, port) {
			continue
		}

		if entry.wildcard {
			if strings.HasSuffix(host, "."+entry.name) {
				return true
			}

			continue
		}

		if host == entry.name {
			return true
		}
	}

	return false
}

// AllowsAddr reports whether an IP or CIDR entry allows addr on port.
func (a *Allowlist) AllowsAddr(addr netip.Addr, port int) bool {
	addr = addr.Unmap()
	for _, entry := range a.prefixes {
		if portMatches(entry.port, port) && entry.prefix.Contains(addr) {
			return true
		}
	}

	return false
}

// Len returns the number of entries.
func (a *Allowlist) Len() int {
	return len(a.domains) + len(a.prefixes)
}
