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
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"gotest.tools/v3/assert"
)

// upstreamRequest is what the upstream server saw of a request.
type upstreamRequest struct {
	host          string
	forwardedFor  string
	requestURI    string
	method        string
	containerSent string
}

// limitedDialer returns a dialer that limits example.com to rules, and
// connects it to an upstream HTTPS server, which the requests it sees
// are added to.
func limitedDialer(t *testing.T, rules []PathRule, seen *[]upstreamRequest) *dialer {
	t.Helper()

	var mu sync.Mutex
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		*seen = append(*seen, upstreamRequest{
			host:          r.Host,
			forwardedFor:  r.Header.Get("X-Forwarded-For"),
			requestURI:    r.RequestURI,
			method:        r.Method,
			containerSent: string(body),
		})
		mu.Unlock()

		fmt.Fprintf(w, "upstream %s %s", r.Method, r.RequestURI)
	}))

	// Failed handshakes are expected, when the upstream isn't trusted.
	upstream.Config.ErrorLog = discardLog
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	d := testDialer(t, nil, map[string][]string{"example.com": {"93.184.216.34"}})
	assert.NilError(t, d.allow.AddPaths("example.com", rules))

	ca, err := NewCA(d.allow.InterceptDomains())
	assert.NilError(t, err)
	d.ca = ca

	// httptest's certificate is for example.com, so it's verified as the
	// real server would be.
	d.rootCAs = x509.NewCertPool()
	d.rootCAs.AddCert(upstream.Certificate())

	addr := upstream.Listener.Addr().String()
	d.dial = func(ctx context.Context, got netip.AddrPort) (net.Conn, error) {
		if got.String() != "93.184.216.34:443" {
			return nil, fmt.Errorf("dialing %s, not what example.com resolved to", got)
		}

		var nd net.Dialer
		return nd.DialContext(ctx, "tcp", addr)
	}

	return d
}

// limitedClient connects to example.com:443 through d, and returns the
// TLS connection the container would make in the tunnel, which trusts
// only d's CA.
func limitedClient(t *testing.T, d *dialer) (*tls.Conn, *bufio.Reader) {
	t.Helper()

	conn := pipe(t, d)
	assert.NilError(t, handshakeDial(conn, "example.com", 443))

	roots := x509.NewCertPool()
	roots.AddCert(d.ca.cert)

	tc := tls.Client(conn, &tls.Config{ServerName: "example.com", RootCAs: roots, MinVersion: tls.VersionTLS12})
	assert.NilError(t, tc.HandshakeContext(t.Context()))
	assert.Equal(t, tc.ConnectionState().NegotiatedProtocol, "")

	return tc, bufio.NewReader(tc)
}

// roundTrip sends a request for method and target, as written on the
// request line, with host as its Host header and body, on conn, and
// returns the response's status and body.
func roundTrip(t *testing.T, conn io.Writer, br *bufio.Reader, method, target, host, body string) (code int, respBody string) {
	t.Helper()

	_, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nX-Forwarded-For: 10.6.6.6\r\nContent-Length: %d\r\n\r\n%s",
		method, target, host, len(body), body)
	assert.NilError(t, err)

	// The method, so that a HEAD response isn't read as having a body.
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	assert.NilError(t, err)
	defer resp.Body.Close()

	got, err := io.ReadAll(resp.Body)
	assert.NilError(t, err)

	return resp.StatusCode, strings.TrimSpace(string(got))
}

// TestIntercept verifies that a host limited to some paths is served
// with the CA's certificate, that only the paths and methods its rules
// allow are sent on, over one kept-alive connection, and that what's
// sent on is to the real host, without what the container claimed.
func TestIntercept(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{
		{Pattern: "/allowed/**"},
		{Pattern: "/ro/**", ReadOnly: true},
		{Pattern: "/one/*"},
	}, &seen)

	conn, br := limitedClient(t, d)

	tests := []struct {
		method string
		target string
		code   int
		body   string
	}{
		{method: "GET", target: "/allowed/x", code: 200, body: "upstream GET /allowed/x"},
		{method: "GET", target: "/allowed", code: 200, body: "upstream GET /allowed"},
		{method: "POST", target: "/allowed/x/y?z=1", code: 200, body: "upstream POST /allowed/x/y?z=1"},
		{method: "GET", target: "/allowed/x/", code: 200, body: "upstream GET /allowed/x/"},
		{method: "GET", target: "/one/x", code: 200, body: "upstream GET /one/x"},
		{method: "GET", target: "/one/x/y", code: 403, body: "asbx: GET example.com/one/x/y isn't in network_path_allowlist"},
		{method: "GET", target: "/other", code: 403, body: "asbx: GET example.com/other isn't in network_path_allowlist"},
		{method: "GET", target: "/allowedx", code: 403},
		{method: "GET", target: "/allowed/../other", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/./x", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed//x", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/a%2Fb", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/a%5cb", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/%2e%2e/other", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/..;/other", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/%2e%2e;/other", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/x;y", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/allowed/x%3By", code: 403, body: "isn't a canonical path"},
		{method: "GET", target: "/ro/r.git/info/refs?service=git-upload-pack", code: 200},
		{method: "HEAD", target: "/ro/r.git/info/refs", code: 200},
		{method: "POST", target: "/ro/r.git/git-upload-pack", code: 200, body: "upstream POST /ro/r.git/git-upload-pack"},
		{
			method: "GET", target: "/ro/r.git/info/refs?service=git-receive-pack", code: 403,
			body: "asbx: GET example.com/ro/r.git/info/refs is read-only in network_path_allowlist",
		},
		{method: "POST", target: "/ro/r.git/git-receive-pack", code: 403, body: "is read-only"},
		{method: "PUT", target: "/ro/r.git/x", code: 403, body: "is read-only"},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			// Each on the same connection, kept alive.
			code, body := roundTrip(t, conn, br, tt.method, tt.target, "example.com", "")
			assert.Equal(t, code, tt.code, body)
			assert.Assert(t, strings.Contains(body, tt.body), "%q doesn't contain %q", body, tt.body)
		})
	}

	// Only what was allowed reached it.
	var reached []string
	for _, r := range seen {
		reached = append(reached, r.method+" "+r.requestURI)
	}

	assert.DeepEqual(t, reached, []string{
		"GET /allowed/x",
		"GET /allowed",
		"POST /allowed/x/y?z=1",
		"GET /allowed/x/",
		"GET /one/x",
		"GET /ro/r.git/info/refs?service=git-upload-pack",
		"HEAD /ro/r.git/info/refs",
		"POST /ro/r.git/git-upload-pack",
	})
}

// TestInterceptRewritesHost verifies that what's sent on is for the real
// host, whatever Host the container sent, without the container's
// X-Forwarded-For, and with its body.
func TestInterceptRewritesHost(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{{Pattern: "/**"}}, &seen)

	conn, br := limitedClient(t, d)

	code, body := roundTrip(t, conn, br, "POST", "/x", "evil.test", "hello")
	assert.Equal(t, code, 200, body)

	assert.Equal(t, len(seen), 1)
	assert.Equal(t, seen[0].host, "example.com")
	assert.Equal(t, seen[0].forwardedFor, "")
	assert.Equal(t, seen[0].containerSent, "hello")
}

// TestInterceptUpstreamFails verifies that failing to reach the real
// host is a 502 inside the tunnel, which was already established.
func TestInterceptUpstreamFails(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{{Pattern: "/**"}}, &seen)
	d.dial = func(context.Context, netip.AddrPort) (net.Conn, error) {
		return nil, errors.New("no route")
	}

	conn, br := limitedClient(t, d)

	code, body := roundTrip(t, conn, br, "GET", "/x", "example.com", "")
	assert.Equal(t, code, http.StatusBadGateway)
	assert.Assert(t, strings.Contains(body, "no route"), body)
}

// TestInterceptUntrustedUpstream verifies that the real host's
// certificate is verified, so a server that isn't it is a 502.
func TestInterceptUntrustedUpstream(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{{Pattern: "/**"}}, &seen)
	d.rootCAs = x509.NewCertPool()

	conn, br := limitedClient(t, d)

	code, body := roundTrip(t, conn, br, "GET", "/x", "example.com", "")
	assert.Equal(t, code, http.StatusBadGateway)
	assert.Assert(t, strings.Contains(body, "certificate"), body)
	assert.Equal(t, len(seen), 0)
}

// TestHandleLimitedBracketedHost verifies that a host limited to some
// paths can't be reached unchecked by writing it another way, such as
// in brackets, which only an IPv6 address can be in.
func TestHandleLimitedBracketedHost(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{{Pattern: "/allowed/**"}}, &seen)

	for _, host := range []string{"[example.com]", "[example.com", "example.com]", "[EXAMPLE.com.]"} {
		err := handshakeDial(pipe(t, d), host, 443)
		assert.ErrorContains(t, err, "isn't a hostname or IP", host)
	}

	// Written another way that's still a hostname, it's intercepted.
	conn := pipe(t, d)
	assert.NilError(t, handshakeDial(conn, "EXAMPLE.com.", 443))

	roots := x509.NewCertPool()
	roots.AddCert(d.ca.cert)

	tc := tls.Client(conn, &tls.Config{ServerName: "example.com", RootCAs: roots, MinVersion: tls.VersionTLS12})
	assert.NilError(t, tc.HandshakeContext(t.Context()))

	code, body := roundTrip(t, tc, bufio.NewReader(tc), "GET", "/other", "example.com", "")
	assert.Equal(t, code, http.StatusForbidden, body)
	assert.Equal(t, len(seen), 0)
}

// TestConnectRefusesLimited verifies that connect, which splices what
// it connects to unread, never connects to a host limited to some
// paths, however it's written.
func TestConnectRefusesLimited(t *testing.T) {
	var seen []upstreamRequest
	d := limitedDialer(t, []PathRule{{Pattern: "/**"}}, &seen)

	for _, host := range []string{"example.com", "EXAMPLE.com."} {
		_, err := d.connect(t.Context(), request{Host: host, Port: 443})

		var refusedErr *RefusedError
		assert.Assert(t, errors.As(err, &refusedErr), "%s: %v", host, err)
		assert.ErrorContains(t, err, "is limited by network_path_allowlist")
	}
}

// TestHandleLimitedRefused verifies that a host limited to some paths
// is still refused when it resolves to the host's own addresses, as any
// other host is, and that there's nothing to serve it with without a CA.
func TestHandleLimitedRefused(t *testing.T) {
	d := testDialer(t, nil, map[string][]string{"local.test": {"127.0.0.1"}, "example.com": {"93.184.216.34"}})
	assert.NilError(t, d.allow.AddPaths("local.test", []PathRule{{Pattern: "/**"}}))
	assert.NilError(t, d.allow.AddPaths("example.com", []PathRule{{Pattern: "/**"}}))

	err := handshakeDial(pipe(t, d), "local.test", 443)

	var refusedErr *RefusedError
	assert.Assert(t, errors.As(err, &refusedErr), "%v", err)

	// Not on a port it's limited on, so not allowed at all.
	err = handshakeDial(pipe(t, d), "example.com", 80)
	assert.Assert(t, errors.As(err, &refusedErr), "%v", err)

	err = handshakeDial(pipe(t, d), "example.com", 443)
	assert.ErrorContains(t, err, "no CA")
}
