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
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
)

// handshakeTimeout is how long the container has to finish its TLS
// handshake with a host network_path_allowlist limits.
const handshakeTimeout = 10 * time.Second

// headerTimeout is how long the container has to send a request's
// headers.
const headerTimeout = 30 * time.Second

// idleTimeout is how long a connection to a host network_path_allowlist
// limits is kept open between requests.
const idleTimeout = 2 * time.Minute

// discardLog is where the HTTP server and proxy's own logs go, since
// there's nowhere on the host to show them while the agent runs.
var discardLog = log.New(io.Discard, "", 0)

// intercept serves the container's HTTPS requests to host on port, a
// host network_path_allowlist limits to rules, on conn. It's served
// with a certificate from d's [CA], so that the requests can be read:
// each is checked against rules and, if they allow it, sent on to addr,
// the IP host was resolved to, over TLS that verifies host's real
// certificate.
func (d *dialer) intercept(ctx context.Context, conn net.Conn, host string, port int, addr netip.AddrPort, rules []PathRule) {
	tlsConn := tls.Server(conn, &tls.Config{
		MinVersion: tls.VersionTLS12,

		// Only HTTP/1.1, which net/http serves on a connection it didn't
		// accept itself.
		NextProtos: []string{"http/1.1"},

		// For host, which the container asked to connect to, whatever
		// name it sends.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return d.ca.Certificate(host)
		},
	})

	hsCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := tlsConn.HandshakeContext(hsCtx)
	cancel()

	if err != nil {
		return
	}

	hostport := host
	if port != httpsPort {
		hostport = net.JoinHostPort(host, strconv.Itoa(port))
	}

	transport := &http.Transport{
		// Connections are made from the host directly, as they are for
		// every other destination.
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.dial(ctx, addr)
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
			RootCAs:    d.rootCAs,
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: handshakeTimeout,
		IdleConnTimeout:     idleTimeout,
	}
	defer transport.CloseIdleConnections()

	target := &url.URL{Scheme: "https", Host: hostport}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// The Host header is target's, whatever the container sent.
			r.SetURL(target)
		},
		Transport: transport,
		ErrorLog:  discardLog,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, fmt.Sprintf("asbx: %s: %v", hostport, err), http.StatusBadGateway)
		},
	}

	srv := &http.Server{
		Handler:           &pathHandler{host: hostport, rules: rules, next: proxy},
		ReadHeaderTimeout: headerTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          discardLog,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	_ = srv.Serve(newConnListener(ctx, tlsConn)) //nolint:errcheck // Why: it only ends when the connection does.
}

// pathHandler sends on the requests to host that rules allow, and
// refuses the rest.
type pathHandler struct {
	host  string
	rules []PathRule
	next  http.Handler
}

// ServeHTTP implements http.Handler.
func (h *pathHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if why := h.refuse(r); why != "" {
		http.Error(w, fmt.Sprintf("asbx: %s %s%s %s", r.Method, h.host, r.URL.EscapedPath(), why), http.StatusForbidden)
		return
	}

	h.next.ServeHTTP(w, r)
}

// refuse returns why r isn't allowed, or "" when it is.
func (h *pathHandler) refuse(r *http.Request) string {
	p := r.URL.Path
	if !canonicalPath(p, r.URL.EscapedPath()) {
		return "isn't a canonical path, which network_path_allowlist requires"
	}

	readOnly := false
	for _, rule := range h.rules {
		matched, err := doublestar.Match(rule.Pattern, p)
		if err != nil || !matched {
			continue
		}

		if !rule.ReadOnly || readOnlyAllows(r) {
			return ""
		}

		readOnly = true
	}

	if readOnly {
		return "is read-only in network_path_allowlist"
	}

	return "isn't in network_path_allowlist"
}

// canonicalPath reports whether p, a request's path, and escaped, as it
// was sent, are the only way of writing it: no empty, . or .. segments,
// no escaped / or \, which servers may decode into segments after it
// was matched, and no ;, which starts path parameters that servers such
// as Tomcat drop before resolving .. (so /a/..;/b is /b to them). A
// trailing / is allowed.
func canonicalPath(p, escaped string) bool {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, `\;`) {
		return false
	}

	lower := strings.ToLower(escaped)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return false
	}

	clean := path.Clean(p)
	if p != "/" && strings.HasSuffix(p, "/") {
		clean += "/"
	}

	return clean == p
}

// readOnlyAllows reports whether r only reads: a GET or HEAD, or a git
// fetch, which POSTs to git-upload-pack. Discovering what to push to,
// GET info/refs?service=git-receive-pack, is refused, so that pushing
// fails before it sends anything.
func readOnlyAllows(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return !slices.Contains(r.URL.Query()["service"], "git-receive-pack")
	case http.MethodPost:
		return strings.HasSuffix(r.URL.Path, "/git-upload-pack")
	default:
		return false
	}
}

// connListener is a [net.Listener] that accepts only conn, and then
// blocks until it's closed or ctx is canceled, so that an [http.Server]
// serves it until it's done with it, upgraded connections included.
type connListener struct {
	ctx  context.Context //nolint:containedctx // Why: Accept has no other way to be canceled.
	conn *closeConn
	once sync.Once
}

// newConnListener returns a [connListener] for conn.
func newConnListener(ctx context.Context, conn net.Conn) *connListener {
	return &connListener{ctx: ctx, conn: &closeConn{Conn: conn, done: make(chan struct{})}}
}

// Accept implements net.Listener.
func (l *connListener) Accept() (net.Conn, error) {
	accepted := false
	l.once.Do(func() { accepted = true })

	if accepted {
		return l.conn, nil
	}

	select {
	case <-l.conn.done:
	case <-l.ctx.Done():
		l.conn.Close() //nolint:errcheck,gosec // Why: it's being stopped.
	}

	return nil, net.ErrClosed
}

// Close implements net.Listener. The connection is closed by whoever
// has it.
func (l *connListener) Close() error {
	return nil
}

// Addr implements net.Listener.
func (l *connListener) Addr() net.Addr {
	return l.conn.LocalAddr()
}

// closeConn is a connection that says when it's been closed.
type closeConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

// Close implements net.Conn.
func (c *closeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.done) })

	return err
}
