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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"gotest.tools/v3/assert"
)

// startProxy serves the proxy on loopback until the test ends, dialing
// "allowed.test" as target and refusing everything else, and returns its
// address.
func startProxy(t *testing.T, target string) string {
	t.Helper()

	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		if host != "allowed.test" {
			return nil, &RefusedError{Msg: fmt.Sprintf("asbx: %s:%d isn't in network_allowlist", host, port)}
		}

		var d net.Dialer
		return d.DialContext(ctx, "tcp", target)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)

	go func() {
		_ = ServeProxy(t.Context(), l, dial, testLogf(t))
	}()

	return l.Addr().String()
}

// testLogf returns a [testing.T.Logf] that drops what's logged once the
// test is over, which would panic: the proxy's connections can outlive
// the test.
func testLogf(t *testing.T) func(format string, args ...any) {
	t.Helper()

	var mu sync.Mutex
	done := false
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		done = true
	})

	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			t.Logf(format, args...)
		}
	}
}

// newServer returns an HTTP server that answers with the path it was
// asked for.
func newServer(t *testing.T) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "path=%s proxy-auth=%q", r.URL.Path, r.Header.Get("Proxy-Authorization"))
	}))
	t.Cleanup(srv.Close)

	return srv
}

// proxiedClient returns an HTTP client that uses proxy, for http:// and
// https:// alike.
func proxiedClient(t *testing.T, proxy string) *http.Client {
	t.Helper()

	proxyURL, err := url.Parse(proxy)
	assert.NilError(t, err)

	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
}

// get returns the status code and body of a GET of rawURL with client.
func get(t *testing.T, client *http.Client, rawURL string) (code int, body string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, http.NoBody)
	assert.NilError(t, err)

	resp, err := client.Do(req)
	assert.NilError(t, err)
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	assert.NilError(t, err)

	return resp.StatusCode, string(data)
}

// TestProxyHTTPForward verifies that a plain http:// request is
// forwarded to an allowed host, without the proxy's own headers, and
// that a refused host gets a 403 that says why.
func TestProxyHTTPForward(t *testing.T) {
	srv := newServer(t)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	proxy := startProxy(t, srv.Listener.Addr().String())

	client := proxiedClient(t, "http://user:pass@"+proxy)

	code, body := get(t, client, "http://allowed.test:"+port+"/hello")
	assert.Equal(t, code, http.StatusOK)
	assert.Equal(t, body, `path=/hello proxy-auth=""`)

	code, body = get(t, client, "http://denied.test/")
	assert.Equal(t, code, http.StatusForbidden)
	assert.Equal(t, body, "asbx: denied.test:80 isn't in network_allowlist\n")
}

// TestProxyHTTPConnect verifies that CONNECT tunnels to an allowed host,
// which is how https:// is proxied, and refuses the rest.
func TestProxyHTTPConnect(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "secure")
	}))
	t.Cleanup(srv.Close)

	proxy := startProxy(t, srv.Listener.Addr().String())

	client := proxiedClient(t, "http://"+proxy)
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = "example.com" // httptest's certificate is for it.

	code, body := get(t, client, "https://allowed.test/")
	assert.Equal(t, code, http.StatusOK)
	assert.Equal(t, body, "secure")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://denied.test/", http.NoBody)
	assert.NilError(t, err)

	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}

	assert.ErrorContains(t, err, "Forbidden")
}

// socksConnect does a SOCKS5 CONNECT to host on port through the proxy
// at proxy, and returns the connection and the proxy's reply code.
func socksConnect(t *testing.T, proxy, host string, port int) (conn net.Conn, code byte) {
	t.Helper()

	conn, err := net.Dial("tcp", proxy)
	assert.NilError(t, err)
	t.Cleanup(func() { conn.Close() })

	_, err = conn.Write([]byte{socks5Version, 1, 0x00})
	assert.NilError(t, err)

	method := make([]byte, 2)
	_, err = io.ReadFull(conn, method)
	assert.NilError(t, err)
	assert.DeepEqual(t, method, []byte{socks5Version, 0x00})

	req := []byte{socks5Version, 0x01, 0x00, socksDomain, byte(len(host))}
	req = append(req, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(port)) //nolint:gosec // Why: a test port.
	_, err = conn.Write(req)
	assert.NilError(t, err)

	reply := make([]byte, 10)
	_, err = io.ReadFull(conn, reply)
	assert.NilError(t, err)

	return conn, reply[1]
}

// TestProxySOCKS5 verifies that a SOCKS5 CONNECT to an allowed host is
// relayed, and that a refused one gets the reply for not being allowed.
func TestProxySOCKS5(t *testing.T) {
	addr := echoServer(t)
	proxy := startProxy(t, addr.String())

	conn, code := socksConnect(t, proxy, "allowed.test", int(addr.Port()))
	assert.Equal(t, code, byte(socksSucceeded))

	_, err := conn.Write([]byte("socks"))
	assert.NilError(t, err)

	got := make([]byte, 5)
	_, err = io.ReadFull(conn, got)
	assert.NilError(t, err)
	assert.Equal(t, string(got), "socks")

	_, code = socksConnect(t, proxy, "denied.test", 443)
	assert.Equal(t, code, byte(socksNotAllowed))
}

// TestConnect verifies that Connect relays stdio to the destination.
func TestConnect(t *testing.T) {
	addr := echoServer(t)

	dial := func(ctx context.Context, host string, port int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	}

	ours, theirs := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Connect(t.Context(), dial, theirs, theirs, "127.0.0.1", int(addr.Port()))
	}()

	_, err := ours.Write([]byte("ssh"))
	assert.NilError(t, err)

	got := make([]byte, 3)
	_, err = io.ReadFull(ours, got)
	assert.NilError(t, err)
	assert.Equal(t, string(got), "ssh")

	ours.Close()
	assert.NilError(t, <-done)
}

// TestConnectClosesOut verifies that Connect closes out when the
// destination closes, so that ssh sees EOF, even though in is still
// open.
func TestConnectClosesOut(t *testing.T) {
	dial := func(context.Context, string, int) (net.Conn, error) {
		ours, theirs := net.Pipe()
		go func() {
			_, _ = theirs.Write([]byte("bye"))
			theirs.Close()
		}()

		return ours, nil
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Connect(t.Context(), dial, inR, outW, "example.com", 22)
	}()

	// ReadAll only returns once out is closed.
	got, err := io.ReadAll(outR)
	assert.NilError(t, err)
	assert.Equal(t, string(got), "bye")

	// ssh exiting closes in.
	inW.Close()
	assert.NilError(t, <-done)
}

// flakyListener fails its first fails Accepts, as running out of file
// descriptors would, and then accepts from its Listener.
type flakyListener struct {
	net.Listener
	fails atomic.Int32
}

// Accept implements net.Listener.
func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, errors.New("accept: too many open files")
	}

	return l.Listener.Accept()
}

// TestServeProxyRetriesAccept verifies that the proxy keeps serving
// after Accept fails, rather than stopping for the rest of the session.
func TestServeProxyRetriesAccept(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)

	l := &flakyListener{Listener: inner}
	l.fails.Store(3)

	dial := func(_ context.Context, host string, port int) (net.Conn, error) {
		return nil, &RefusedError{Msg: fmt.Sprintf("asbx: %s:%d isn't in network_allowlist", host, port)}
	}

	done := make(chan error, 1)
	go func() {
		done <- ServeProxy(t.Context(), l, dial, testLogf(t))
	}()

	_, code := socksConnect(t, inner.Addr().String(), "denied.test", 443)
	assert.Equal(t, code, byte(socksNotAllowed))

	inner.Close()
	assert.ErrorIs(t, <-done, net.ErrClosed)
}
