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
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"git.rgst.io/jaredallard/asbx/internal/stdiobridge"
	"gotest.tools/v3/assert"
)

// testHostAddr is the host's own address in tests, as a LAN IP would be.
const testHostAddr = "192.168.1.20"

// testDialer returns a dialer for allow that resolves hostnames with
// hosts, has [testHostAddr] as its own address, and fails to connect.
// Every hostname it resolves is added to resolved, when it isn't nil.
func testDialer(t *testing.T, entries []string, hosts map[string][]string, resolved ...*[]string) *dialer {
	t.Helper()

	allow, err := ParseAllowlist(entries)
	assert.NilError(t, err)

	return &dialer{
		allow: allow,
		hostAddrs: func() ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(testHostAddr)}, nil
		},
		resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			for _, r := range resolved {
				*r = append(*r, host)
			}

			addrs, ok := hosts[host]
			if !ok {
				return nil, errors.New("no such host")
			}

			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}

			return out, nil
		},
		dial: func(_ context.Context, addr netip.AddrPort) (net.Conn, error) {
			return nil, errors.New("not dialing in this test: " + addr.String())
		},
	}
}

// TestTarget verifies where the dialer connects for each destination,
// and which it refuses.
func TestTarget(t *testing.T) {
	d := testDialer(t, []string{
		"example.com",
		"*.wild.test",
		"local.test",
		"10.0.0.0/8",
		"127.0.0.1:8080",
		"rebind.test",
		"ssh.test:22",
		"lan.test",
		"listed-mixed.test",
	}, map[string][]string{
		"lan.test":          {testHostAddr},
		"listed-mixed.test": {testHostAddr, "198.51.100.8"},
		"example.com":       {"93.184.216.34"},
		"a.wild.test":       {"::ffff:203.0.113.9"},
		"local.test":        {"127.0.0.1", "::1"},
		"mixed.test":        {"8.8.8.8", "10.1.2.3"},
		"rebind.test":       {"169.254.169.254", "198.51.100.7"},
		"other.test":        {"8.8.8.8"},
		"ssh.test":          {"198.51.100.22"},
		"metadata.test":     {"169.254.169.254"},
	})

	tests := []struct {
		host    string
		port    int
		want    string
		refused bool
	}{
		{host: "example.com", port: 443, want: "93.184.216.34:443"},
		{host: "Example.COM.", port: 443, want: "93.184.216.34:443"},
		{host: "a.wild.test", port: 443, want: "203.0.113.9:443"},
		{host: "other.test", port: 443, refused: true},
		{host: "unresolvable.test", port: 443, refused: true},
		// Not listed by name, so it isn't resolved into the CIDR.
		{host: "mixed.test", port: 443, refused: true},
		// The host's own address is refused for a name, like loopback.
		{host: "lan.test", port: 443, refused: true},
		{host: "listed-mixed.test", port: 443, want: "198.51.100.8:443"},
		{host: "10.9.9.9", port: 5432, want: "10.9.9.9:5432"},
		{host: "11.0.0.1", port: 443, refused: true},
		{host: "[::ffff:10.0.0.1]", port: 22, want: "10.0.0.1:22"},
		{host: "local.test", port: 443, refused: true},
		{host: "local.test", port: 8080, want: "127.0.0.1:8080"},
		{host: "rebind.test", port: 443, want: "198.51.100.7:443"},
		{host: "metadata.test", port: 80, refused: true},
		{host: "ssh.test", port: 22, want: "198.51.100.22:22"},
		{host: "ssh.test", port: 443, refused: true},
		{host: "host.docker.internal", port: 8080, want: "127.0.0.1:8080"},
		{host: "host.docker.internal", port: 9090, refused: true},
		{host: "example.com", port: 0},
		{host: "", port: 443},
		{host: "bad host", port: 443},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			got, err := d.target(t.Context(), tt.host, tt.port)
			if tt.want != "" {
				assert.NilError(t, err)
				assert.Equal(t, got.String(), tt.want)

				return
			}

			assert.Assert(t, err != nil)

			var refusedErr *RefusedError
			assert.Equal(t, errors.As(err, &refusedErr), tt.refused, "%v", err)
		})
	}
}

// TestTargetHostDockerInternalByName verifies that host.docker.internal
// can be allowed by name rather than by a loopback CIDR.
func TestTargetHostDockerInternalByName(t *testing.T) {
	d := testDialer(t, []string{"host.docker.internal:5432"}, nil)

	got, err := d.target(t.Context(), "host.docker.internal", 5432)
	assert.NilError(t, err)
	assert.Equal(t, got.String(), "127.0.0.1:5432")
}

// TestTargetDoesntResolveUnlisted verifies that a hostname no domain
// entry allows is refused without being resolved, even when an IP or
// CIDR entry could contain its IPs, so that the container can't send
// data out in DNS queries.
func TestTargetDoesntResolveUnlisted(t *testing.T) {
	for _, entries := range [][]string{nil, {"example.com"}, {"10.0.0.0/8", "0.0.0.0/0"}} {
		var resolved []string
		d := testDialer(t, entries, map[string][]string{"secret.attacker.test": {"10.1.2.3"}}, &resolved)

		_, err := d.target(t.Context(), "secret.attacker.test", 443)

		var refusedErr *RefusedError
		assert.Assert(t, errors.As(err, &refusedErr), "%v: %v", entries, err)
		assert.Equal(t, len(resolved), 0, "%v: resolved %v", entries, resolved)
	}
}

// TestHandleSlowDial verifies that connecting can take longer than the
// container has to send its request.
func TestHandleSlowDial(t *testing.T) {
	if testing.Short() {
		t.Skip("waits longer than requestTimeout")
	}

	addr := echoServer(t)

	d := testDialer(t, []string{"127.0.0.1"}, nil)
	dial := newDialer(d.allow, nil).dial
	d.dial = func(ctx context.Context, a netip.AddrPort) (net.Conn, error) {
		time.Sleep(requestTimeout + time.Second)
		return dial(ctx, a)
	}

	conn := pipe(t, d)
	assert.NilError(t, handshakeDial(conn, "127.0.0.1", int(addr.Port())))
}

// echoServer listens on loopback and echoes what each connection sends
// until the test ends, and returns its address.
func echoServer(t *testing.T) netip.AddrPort {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	t.Cleanup(func() { l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()

	return netip.MustParseAddrPort(l.Addr().String())
}

// pipe returns the container's end of a stream that d serves on the
// host's, inside TLS with a new session's keys.
func pipe(t *testing.T, d *dialer) *tls.Conn {
	t.Helper()

	session, err := stdiobridge.NewSession()
	assert.NilError(t, err)

	clientConfig, err := stdiobridge.ClientConfig(session.Env())
	assert.NilError(t, err)

	host, container := net.Pipe()
	t.Cleanup(func() {
		host.Close()
		container.Close()
	})

	go func() {
		conn := tls.Server(host, session.ServerConfig())
		defer conn.Close()

		d.handle(t.Context(), conn)
	}()

	conn := tls.Client(container, clientConfig)
	assert.NilError(t, conn.HandshakeContext(t.Context()))

	return conn
}

// TestHandleRelays verifies that an allowed destination is connected to
// and relayed in both directions, including the container closing its
// side for writing.
func TestHandleRelays(t *testing.T) {
	addr := echoServer(t)

	// Loopback has to be allowed by CIDR, a domain resolving to it isn't
	// enough.
	d := testDialer(t, []string{"echo.test", "127.0.0.1/32"}, map[string][]string{
		"echo.test": {"127.0.0.1"},
	})
	d.dial = newDialer(d.allow, nil).dial

	conn := pipe(t, d)
	assert.NilError(t, handshakeDial(conn, "echo.test", int(addr.Port())))

	_, err := conn.Write([]byte("hello"))
	assert.NilError(t, err)
	assert.NilError(t, conn.CloseWrite())

	got, err := io.ReadAll(conn)
	assert.NilError(t, err)
	assert.Equal(t, string(got), "hello")
}

// TestHandleRefused verifies that a destination the allowlist doesn't
// allow is answered with a [RefusedError] and never connected to.
func TestHandleRefused(t *testing.T) {
	d := testDialer(t, []string{"example.com"}, map[string][]string{"evil.test": {"8.8.8.8"}})

	err := handshakeDial(pipe(t, d), "evil.test", 443)

	var refusedErr *RefusedError
	assert.Assert(t, errors.As(err, &refusedErr), "%v", err)
	assert.ErrorContains(t, err, "evil.test:443 isn't in network_allowlist")
}

// TestHandleDialFails verifies that failing to connect to an allowed
// destination isn't reported as being refused.
func TestHandleDialFails(t *testing.T) {
	d := testDialer(t, []string{"example.com"}, map[string][]string{"example.com": {"93.184.216.34"}})

	err := handshakeDial(pipe(t, d), "example.com", 443)
	assert.ErrorContains(t, err, "not dialing in this test")

	var refusedErr *RefusedError
	assert.Assert(t, !errors.As(err, &refusedErr))
}

// TestDialThroughBridge verifies that [Dial], in the container, reaches
// an allowed destination through a bridge to the host.
func TestDialThroughBridge(t *testing.T) {
	addr := echoServer(t)

	session, err := stdiobridge.NewSession()
	assert.NilError(t, err)
	t.Setenv(stdiobridge.KeyEnv, session.Env())

	allow, err := ParseAllowlist([]string{"127.0.0.1"})
	assert.NilError(t, err)

	d := newDialer(allow, nil)
	socket := filepath.Join(t.TempDir(), "net.sock")
	host, container := net.Pipe()

	go func() {
		_ = stdiobridge.ServeConn(t.Context(), host, session.ServerConfig(), func(conn *tls.Conn) {
			d.handle(t.Context(), conn)
		})
	}()

	go func() {
		_ = stdiobridge.Bridge(t.Context(), container, socket)
	}()

	conn, err := Dial(t.Context(), socket, "127.0.0.1", int(addr.Port()))
	assert.NilError(t, err)
	defer conn.Close()

	_, err = conn.Write([]byte("ping"))
	assert.NilError(t, err)

	got := make([]byte, 4)
	_, err = io.ReadFull(conn, got)
	assert.NilError(t, err)
	assert.Equal(t, string(got), "ping")

	_, err = Dial(t.Context(), socket, "10.0.0.1", 80)

	var refusedErr *RefusedError
	assert.Assert(t, errors.As(err, &refusedErr), "%v", err)
}

// TestDialUnavailable verifies that Dial without a bridge says so.
func TestDialUnavailable(t *testing.T) {
	_, err := Dial(t.Context(), "", "example.com", 443)
	assert.ErrorIs(t, err, ErrUnavailable)
}
