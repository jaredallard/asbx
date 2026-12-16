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
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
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

// PathRule is a path a host with path rules may be requested on.
type PathRule struct {
	// Pattern is the path, where * matches within a segment and **
	// matches any number of segments.
	Pattern string

	// ReadOnly allows only requests that read, see [readOnlyAllows].
	ReadOnly bool
}

// pathEntry is an HTTPS host the container may only request some paths
// from.
type pathEntry struct {
	domainEntry

	// rules are the paths allowed, with their patterns as
	// [doublestar.Match] patterns where only * and ** are special.
	rules []PathRule
}

// httpsPort is the port of a path entry that doesn't name one.
const httpsPort = 443

// Allowlist is the domains and IP ranges the container may connect to,
// and the HTTPS hosts it may only request some paths from. The zero
// value allows nothing.
type Allowlist struct {
	domains  []domainEntry
	prefixes []prefixEntry
	paths    []pathEntry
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

// AddPaths allows the container to request only rules' paths from
// host, a domain or *.domain, as for [ParseAllowlist], on port 443
// unless it ends in :port. The container is then only allowed those
// paths on host, even when another entry allows all of it.
func (a *Allowlist) AddPaths(host string, rules []PathRule) error {
	entry, err := parsePathEntry(host, rules)
	if err != nil {
		return fmt.Errorf("invalid network_path_allowlist entry %q: %w", host, err)
	}

	a.paths = append(a.paths, entry)

	return nil
}

// parsePathEntry parses host and rules, as for [Allowlist.AddPaths].
func parsePathEntry(host string, rules []PathRule) (pathEntry, error) {
	host, port, err := splitPort(strings.TrimSpace(host))
	if err != nil {
		return pathEntry{}, err
	}

	if port == anyPort {
		port = httpsPort
	}

	domain := normalizeHost(host)
	name, wildcard := strings.CutPrefix(domain, "*.")
	if _, err := netip.ParseAddr(host); err == nil || !validDomain(name) {
		return pathEntry{}, errors.New("must be a domain or *.domain")
	}

	if len(rules) == 0 {
		return pathEntry{}, errors.New("has no paths")
	}

	entry := pathEntry{domainEntry: domainEntry{name: name, wildcard: wildcard, port: port}}
	for _, rule := range rules {
		if !strings.HasPrefix(rule.Pattern, "/") || path.Clean(rule.Pattern) != rule.Pattern {
			return pathEntry{}, fmt.Errorf("path %q must start with / and have no empty, . or .. segments", rule.Pattern)
		}

		// Requests with ; in their paths are refused, see [canonicalPath].
		if strings.Contains(rule.Pattern, ";") {
			return pathEntry{}, fmt.Errorf("path %q can't contain ;", rule.Pattern)
		}

		pattern := globPattern(rule.Pattern)
		if !doublestar.ValidatePattern(pattern) {
			return pathEntry{}, fmt.Errorf("path %q isn't a valid pattern", rule.Pattern)
		}

		entry.rules = append(entry.rules, PathRule{Pattern: pattern, ReadOnly: rule.ReadOnly})
	}

	return entry, nil
}

// globPattern returns p as a [doublestar.Match] pattern where only *
// and ** are special, so that ?, [ and { in paths match literally.
func globPattern(p string) string {
	var b strings.Builder
	for _, r := range p {
		if strings.ContainsRune(`?[{\`, r) {
			b.WriteByte('\\')
		}

		b.WriteRune(r)
	}

	return b.String()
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

// canonicalHost returns host, as the container sent it, normalized and
// without the brackets around an IPv6 address, so that every check of
// it sees the same name. Brackets around anything else are refused:
// they'd otherwise be a way of writing a host that one check doesn't
// recognize and the next does.
func canonicalHost(host string) (string, error) {
	if inner, ok := strings.CutPrefix(host, "["); ok {
		inner, ok = strings.CutSuffix(inner, "]")
		if addr, err := netip.ParseAddr(inner); !ok || err != nil || !addr.Is6() {
			return "", fmt.Errorf("asbx: %q isn't a hostname or IP", host)
		}

		host = inner
	}

	if strings.ContainsAny(host, "[]") {
		return "", fmt.Errorf("asbx: %q isn't a hostname or IP", host)
	}

	host = normalizeHost(host)
	if host == "" {
		return "", errors.New("asbx: no host to connect to")
	}

	return host, nil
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

// matches reports whether e allows host, which has been normalized, on
// port.
func (e domainEntry) matches(host string, port int) bool {
	if !portMatches(e.port, port) {
		return false
	}

	if e.wildcard {
		return strings.HasSuffix(host, "."+e.name)
	}

	return host == e.name
}

// AllowsDomain reports whether a domain or path entry allows host on
// port. IP entries don't match hostnames: a hostname has to be allowed
// by a domain entry before it's resolved at all.
func (a *Allowlist) AllowsDomain(host string, port int) bool {
	host = normalizeHost(host)
	for _, entry := range a.domains {
		if entry.matches(host, port) {
			return true
		}
	}

	_, limited := a.pathRules(host, port)

	return limited
}

// pathRules returns the paths that host on port may be requested on,
// from every path entry that matches it, and whether any does. When one
// does, only those paths are allowed, whatever else allows host.
func (a *Allowlist) pathRules(host string, port int) ([]PathRule, bool) {
	host = normalizeHost(host)

	var rules []PathRule
	limited := false
	for _, entry := range a.paths {
		if entry.matches(host, port) {
			rules = append(rules, entry.rules...)
			limited = true
		}
	}

	return rules, limited
}

// InterceptDomains returns the domains that path entries match, as
// X.509 name constraints: example.com for itself and its subdomains, and
// .example.com for only its subdomains.
func (a *Allowlist) InterceptDomains() []string {
	domains := make([]string, 0, len(a.paths))
	for _, entry := range a.paths {
		domain := entry.name
		if entry.wildcard {
			domain = "." + domain
		}

		if !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
	}

	return domains
}

// PathHosts returns the number of hosts limited to some paths.
func (a *Allowlist) PathHosts() int {
	return len(a.paths)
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
