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
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"git.rgst.io/jaredallard/asbx/internal/stdiobridge"
)

// requestTimeout is how long the container has to send its request.
const requestTimeout = 10 * time.Second

// dialTimeout is how long the host tries to connect for.
const dialTimeout = 30 * time.Second

// hostDockerInternal is the name containers reach the host by. The host
// connects to it as loopback, which is what it is from there.
const hostDockerInternal = "host.docker.internal"

// hostLoopback is what [hostDockerInternal] connects to.
var hostLoopback = netip.MustParseAddr("127.0.0.1")

// dialer connects to the destinations that allow allows, for the
// container.
type dialer struct {
	allow *Allowlist

	// resolve returns the IPs of host.
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)

	// dial connects to addr over TCP.
	dial func(ctx context.Context, addr netip.AddrPort) (net.Conn, error)

	// hostAddrs returns the IPs of the host's own network interfaces.
	hostAddrs func() ([]netip.Addr, error)

	// ca serves the hosts that allow limits to some paths, so that their
	// requests can be read. It's nil when there are none.
	ca *CA

	// rootCAs are what the real certificates of the hosts that allow
	// limits to some paths are verified against, nil for the system's.
	rootCAs *x509.CertPool
}

// newDialer returns the [dialer] that uses the host's resolver and
// network, and ca for the hosts that allow limits to some paths.
func newDialer(allow *Allowlist, ca *CA) *dialer {
	return &dialer{
		allow: allow,
		ca:    ca,
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, "tcp", addr.String())
		},
		hostAddrs: interfaceAddrs,
	}
}

// interfaceAddrs returns the IPs of the host's network interfaces.
func interfaceAddrs() ([]netip.Addr, error) {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}

	addrs := make([]netip.Addr, 0, len(ifAddrs))
	for _, a := range ifAddrs {
		prefix, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}

		addrs = append(addrs, prefix.Addr().Unmap())
	}

	return addrs, nil
}

// refused returns the error for host on port not being allowed, with
// why when it's not just being missing from the allowlist.
func refused(host string, port int, why string) error {
	msg := fmt.Sprintf("asbx: %s isn't in network_allowlist", net.JoinHostPort(host, strconv.Itoa(port)))
	if why != "" {
		msg = fmt.Sprintf("asbx: %s %s", net.JoinHostPort(host, strconv.Itoa(port)), why)
	}

	return &RefusedError{Msg: msg}
}

// internal reports whether addr is on the host itself or its link,
// such as loopback or a cloud metadata service, rather than out on a
// network. The host is who connects, so a domain resolving to one would
// otherwise reach the host's own services.
func internal(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsUnspecified()
}

// target returns the address to connect to for host on port, or an
// error if the allowlist doesn't allow it:
//
//   - An IP is allowed when an IP or CIDR entry contains it.
//   - [hostDockerInternal] is the host's loopback, allowed when it's
//     listed by name or a CIDR entry contains loopback.
//   - Any other hostname has to match a domain entry, or it's refused
//     without being resolved. Resolving it would send it to DNS servers
//     the allowlist doesn't list, which the container could send data
//     out through. Once it matches, an IP of it that an IP or CIDR
//     entry contains is allowed, otherwise its first IP that isn't
//     [internal] or one of the host's own.
//
// The IP returned is the one connected to, so the hostname is resolved
// only once.
func (d *dialer) target(ctx context.Context, host string, port int) (netip.AddrPort, error) {
	if port < 1 || port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("asbx: invalid port %d", port)
	}

	host, err := canonicalHost(host)
	if err != nil {
		return netip.AddrPort{}, err
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if !d.allow.AllowsAddr(addr, port) {
			return netip.AddrPort{}, refused(host, port, "")
		}

		return netip.AddrPortFrom(addr, uint16(port)), nil //nolint:gosec // Why: checked to be a port above.
	}

	if host == hostDockerInternal {
		if !d.allow.AllowsDomain(host, port) && !d.allow.AllowsAddr(hostLoopback, port) {
			return netip.AddrPort{}, refused(host, port, "")
		}

		return netip.AddrPortFrom(hostLoopback, uint16(port)), nil //nolint:gosec // Why: see above.
	}

	if !validDomain(host) {
		return netip.AddrPort{}, fmt.Errorf("asbx: %q isn't a hostname", host)
	}

	if !d.allow.AllowsDomain(host, port) {
		return netip.AddrPort{}, refused(host, port, "")
	}

	addrs, err := d.resolve(ctx, host)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("asbx: resolving %s: %w", host, err)
	}

	for _, addr := range addrs {
		if addr = addr.Unmap(); d.allow.AllowsAddr(addr, port) {
			return netip.AddrPortFrom(addr, uint16(port)), nil //nolint:gosec // Why: see above.
		}
	}

	own, err := d.hostAddrs()
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("asbx: listing the host's addresses: %w", err)
	}

	for _, addr := range addrs {
		if addr = addr.Unmap(); !internal(addr) && !slices.Contains(own, addr) {
			return netip.AddrPortFrom(addr, uint16(port)), nil //nolint:gosec // Why: see above.
		}
	}

	return netip.AddrPort{}, refused(host, port, "resolves to an address on the host, such as loopback, allow it by IP or CIDR")
}

// handle serves one stream from the container: it reads its request,
// connects to its destination if it's allowed, answers, and then
// relays the connection until either end closes it.
func (d *dialer) handle(ctx context.Context, conn *tls.Conn) {
	if err := conn.SetDeadline(time.Now().Add(requestTimeout)); err != nil {
		return
	}

	var req request
	if err := readLine(conn, &req); err != nil {
		return
	}

	// Connecting has its own timeout, [dialTimeout], which is longer.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	// Every check below sees the same host, however the container wrote
	// it, so that none of them can be told apart from the others.
	host, err := canonicalHost(req.Host)
	if err != nil {
		_ = respond(conn, err) //nolint:errcheck // Why: it's refused either way.
		return
	}
	req.Host = host

	// Only some paths are allowed, so the requests have to be read.
	if rules, limited := d.allow.pathRules(req.Host, req.Port); limited {
		d.handleLimited(ctx, conn, req, rules)
		return
	}

	// The container can't be trusted to have checked, so it's checked
	// here, where the container can't change the answer.
	remote, err := d.connect(ctx, req)

	if err := respond(conn, err); err != nil || remote == nil {
		if remote != nil {
			remote.Close() //nolint:errcheck,gosec // Why: the container already went away.
		}

		return
	}
	defer remote.Close()

	splice(conn, remote)
}

// handleLimited serves a stream to a host that allow limits to rules,
// once it's answered req, by reading its requests and only sending on
// those rules allow.
func (d *dialer) handleLimited(ctx context.Context, conn net.Conn, req request, rules []PathRule) {
	tctx, cancel := context.WithTimeout(ctx, dialTimeout)
	addr, err := d.target(tctx, req.Host, req.Port)
	cancel()

	if err == nil && d.ca == nil {
		err = fmt.Errorf("asbx: %s is limited by network_path_allowlist, but there's no CA to serve it with", req.Host)
	}

	if err := respond(conn, err); err != nil {
		return
	}

	// handle made req.Host canonical, and target checked it's a hostname.
	d.intercept(ctx, conn, req.Host, req.Port, addr, rules)
}

// respond answers the container's request on conn with err, nil when
// it's connected, and returns an error when it couldn't, or err isn't
// nil, so there's nothing left to do with conn.
func respond(conn net.Conn, err error) error {
	if err := conn.SetWriteDeadline(time.Now().Add(requestTimeout)); err != nil {
		return err
	}

	var resp response
	if err != nil {
		resp.Err = err.Error()
		_, resp.Refused = err.(*RefusedError) //nolint:errorlint // Why: only ever returned unwrapped.
	}

	if werr := writeLine(conn, resp); werr != nil {
		return werr
	}

	if err != nil {
		return err
	}

	return conn.SetDeadline(time.Time{})
}

// connect connects to req's destination, if it's allowed, within
// [dialTimeout], resolving it included.
func (d *dialer) connect(ctx context.Context, req request) (net.Conn, error) {
	// What connect connects to is spliced, unread, so it must never be a
	// host network_path_allowlist limits, whatever handle decided.
	host, err := canonicalHost(req.Host)
	if err != nil {
		return nil, err
	}

	if _, limited := d.allow.pathRules(host, req.Port); limited {
		return nil, refused(host, req.Port, "is limited by network_path_allowlist, so it can only be connected to through it")
	}

	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	addr, err := d.target(ctx, host, req.Port)
	if err != nil {
		return nil, err
	}

	conn, err := d.dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("asbx: connecting to %s: %w", net.JoinHostPort(req.Host, strconv.Itoa(req.Port)), err)
	}

	return conn, nil
}

// Run serves the bridge in container until ctx is canceled, connecting
// it to the destinations that allow allows. The container's streams are
// inside TLS, as tlsConfig describes it. ca serves the hosts allow
// limits to some paths, and is only needed when there are any.
func Run(ctx context.Context, container string, tlsConfig *tls.Config, allow *Allowlist, ca *CA) {
	d := newDialer(allow, ca)
	stdiobridge.RunConn(ctx, container, []string{"asbx-net", "bridge"}, tlsConfig, func(conn *tls.Conn) {
		d.handle(ctx, conn)
	})
}
