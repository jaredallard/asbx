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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.rgst.io/jaredallard/asbx/internal/stdiobridge"
)

// ErrUnavailable is returned by [Dial] when the bridge isn't enabled.
var ErrUnavailable = errors.New("the asbx network bridge isn't enabled, network_allowlist isn't set")

// DialFunc connects to host on port through the host.
type DialFunc func(ctx context.Context, host string, port int) (net.Conn, error)

// Dial connects to host on port through the host, using the bridge at
// socket. An empty socket means the bridge isn't enabled, which is
// [ErrUnavailable]. A destination network_allowlist doesn't allow is a
// [*RefusedError].
func Dial(ctx context.Context, socket, host string, port int) (net.Conn, error) {
	if socket == "" {
		return nil, ErrUnavailable
	}

	tlsConfig, err := stdiobridge.ClientConfig(os.Getenv(stdiobridge.KeyEnv))
	if err != nil {
		return nil, err
	}

	conn, err := stdiobridge.DialTLS(ctx, socket, tlsConfig)
	if err != nil {
		return nil, err
	}

	if err := handshakeDial(conn, host, port); err != nil {
		conn.Close() //nolint:errcheck,gosec // Why: it already failed.
		return nil, err
	}

	return conn, nil
}

// handshakeDial asks the host on conn to connect to host on port, and
// returns its error if it didn't.
func handshakeDial(conn io.ReadWriter, host string, port int) error {
	if err := writeLine(conn, request{Host: host, Port: port}); err != nil {
		return fmt.Errorf("the asbx bridge didn't answer: %w", err)
	}

	var resp response
	if err := readLine(conn, &resp); err != nil {
		return fmt.Errorf("the asbx bridge didn't answer: %w", err)
	}

	if resp.Refused {
		return &RefusedError{Msg: resp.Err}
	}

	if resp.Err != "" {
		return errors.New(resp.Err)
	}

	return nil
}

// stdioConn is a process's stdin and stdout as one connection. Closing
// it for writing closes stdout, so that what reads it, such as ssh, sees
// EOF when the other end does.
type stdioConn struct {
	io.Reader
	out io.WriteCloser
}

// Write implements io.Writer.
func (c stdioConn) Write(p []byte) (int, error) {
	return c.out.Write(p)
}

// CloseWrite closes stdout.
func (c stdioConn) CloseWrite() error {
	return c.out.Close()
}

// Close closes stdout. Reading stdin ends when what writes it closes it.
func (c stdioConn) Close() error {
	return c.out.Close()
}

// Connect connects in and out to host on port through dial, until
// either end closes, as ssh's ProxyCommand. out is closed when the
// connection is closed for writing.
func Connect(ctx context.Context, dial DialFunc, in io.Reader, out io.WriteCloser, host string, port int) error {
	conn, err := dial(ctx, host, port)
	if err != nil {
		return err
	}
	defer conn.Close()

	splice(stdioConn{Reader: in, out: out}, conn)

	return nil
}

// ServeProxy serves HTTP and SOCKS5 proxy clients on l, connecting them
// through dial, until l is closed or ctx is canceled. logf is told why
// connections failed.
func ServeProxy(ctx context.Context, l net.Listener, dial DialFunc, logf func(format string, args ...any)) error {
	// Unblocks Accept.
	go func() {
		<-ctx.Done()
		l.Close() //nolint:errcheck,gosec // Why: closing is all that's left.
	}()

	// How long to wait before accepting again after an error, such as
	// running out of file descriptors, which doubles up to a second.
	var backoff time.Duration

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if errors.Is(err, net.ErrClosed) {
				return err
			}

			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			logf("accepting a connection, retrying in %v: %v", backoff, err)

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}

			continue
		}

		backoff = 0

		go func() {
			defer conn.Close()

			if err := serveClient(ctx, conn, dial); err != nil {
				logf("%v", err)
			}
		}()
	}
}

// socks5Version is the first byte a SOCKS5 client sends, which no HTTP
// request starts with.
const socks5Version = 0x05

// serveClient serves one proxy client on conn, SOCKS5 or HTTP, as its
// first byte says.
func serveClient(ctx context.Context, conn net.Conn, dial DialFunc) error {
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return nil
	}

	if first[0] == socks5Version {
		return serveSOCKS5(ctx, conn, br, dial)
	}

	return serveHTTP(ctx, conn, br, dial)
}

// The SOCKS5 replies, from RFC 1928.
const (
	socksSucceeded           = 0x00
	socksGeneralFailure      = 0x01
	socksNotAllowed          = 0x02
	socksCommandNotSupported = 0x07
	socksAddrNotSupported    = 0x08
)

// The SOCKS5 address types, from RFC 1928.
const (
	socksIPv4   = 0x01
	socksDomain = 0x03
	socksIPv6   = 0x04
)

// socksReply writes the SOCKS5 reply code to w, with an empty bound
// address, which clients don't use for CONNECT.
func socksReply(w io.Writer, code byte) error {
	_, err := w.Write([]byte{socks5Version, code, 0x00, socksIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

// serveSOCKS5 serves a SOCKS5 client's CONNECT, without authentication.
// br has buffered the start of conn.
func serveSOCKS5(ctx context.Context, conn net.Conn, br *bufio.Reader, dial DialFunc) error {
	var hello [2]byte
	if _, err := io.ReadFull(br, hello[:]); err != nil {
		return nil
	}

	methods := make([]byte, hello[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return nil
	}

	const noAuth, noAcceptable = 0x00, 0xff
	if !slices.Contains(methods, noAuth) {
		_, err := conn.Write([]byte{socks5Version, noAcceptable})
		return err
	}

	if _, err := conn.Write([]byte{socks5Version, noAuth}); err != nil {
		return err
	}

	// VER CMD RSV ATYP
	var head [4]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return nil
	}

	host, err := readSOCKSAddr(br, head[3])
	if err != nil {
		return errors.Join(err, socksReply(conn, socksAddrNotSupported))
	}

	var portBytes [2]byte
	if _, err := io.ReadFull(br, portBytes[:]); err != nil {
		return nil
	}

	const connect = 0x01
	if head[1] != connect {
		return socksReply(conn, socksCommandNotSupported)
	}

	port := int(binary.BigEndian.Uint16(portBytes[:]))
	remote, err := dial(ctx, host, port)
	if err != nil {
		code := byte(socksGeneralFailure)
		if refusedErr := (*RefusedError)(nil); errors.As(err, &refusedErr) {
			code = socksNotAllowed
		}

		return errors.Join(err, socksReply(conn, code))
	}
	defer remote.Close()

	if err := socksReply(conn, socksSucceeded); err != nil {
		return err
	}

	splice(&bufferedConn{Conn: conn, r: br}, remote)

	return nil
}

// readSOCKSAddr reads a SOCKS5 address of type atyp from r.
func readSOCKSAddr(r io.Reader, atyp byte) (string, error) {
	switch atyp {
	case socksIPv4, socksIPv6:
		b := make([]byte, 4)
		if atyp == socksIPv6 {
			b = make([]byte, 16)
		}

		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}

		addr, _ := netip.AddrFromSlice(b)

		return addr.Unmap().String(), nil
	case socksDomain:
		var n [1]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			return "", err
		}

		b := make([]byte, n[0])
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}

		return string(b), nil
	default:
		return "", fmt.Errorf("unsupported SOCKS5 address type %d", atyp)
	}
}

// httpError writes a plain text HTTP error response with msg to w.
func httpError(w io.Writer, code int, msg string) error {
	body := msg + "\n"
	_, err := fmt.Fprintf(w,
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, http.StatusText(code), len(body), body)

	return err
}

// dialError writes the HTTP error response for dial failing with err
// to w: 403 when network_allowlist refused it, 502 otherwise.
func dialError(w io.Writer, err error) error {
	code := http.StatusBadGateway
	if refusedErr := (*RefusedError)(nil); errors.As(err, &refusedErr) {
		code = http.StatusForbidden
	}

	return errors.Join(err, httpError(w, code, err.Error()))
}

// splitHostPort splits hostport into its host and port, which is
// defaultPort when it doesn't have one.
func splitHostPort(hostport string, defaultPort int) (host string, port int, err error) {
	host, portStr, err := net.SplitHostPort(hostport)
	if err != nil {
		if defaultPort == 0 {
			return "", 0, err
		}

		// No port, the host may still be an IPv6 address in brackets.
		return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]"), defaultPort, nil
	}

	port, err = strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}

	return host, port, nil
}

// serveHTTP serves an HTTP proxy client: a CONNECT is tunneled, and a
// plain http:// request is forwarded, one per connection. br has
// buffered the start of conn.
func serveHTTP(ctx context.Context, conn net.Conn, br *bufio.Reader, dial DialFunc) error {
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil
	}

	if req.Method == http.MethodConnect {
		host, port, err := splitHostPort(req.Host, 0)
		if err != nil {
			return errors.Join(err, httpError(conn, http.StatusBadRequest, "asbx: CONNECT needs host:port"))
		}

		remote, err := dial(ctx, host, port)
		if err != nil {
			return dialError(conn, err)
		}
		defer remote.Close()

		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return err
		}

		splice(&bufferedConn{Conn: conn, r: br}, remote)

		return nil
	}

	return forwardHTTP(ctx, conn, req, dial)
}

// forwardHTTP forwards req, a plain http:// request in absolute form,
// and writes its response to conn. The connection is closed after it,
// so there's only ever one request to forward.
func forwardHTTP(ctx context.Context, conn net.Conn, req *http.Request, dial DialFunc) error {
	if req.URL.Scheme != "http" || req.URL.Host == "" {
		return httpError(conn, http.StatusBadRequest, "asbx: only http:// URLs and CONNECT can be proxied")
	}

	host, port, err := splitHostPort(req.URL.Host, 80)
	if err != nil {
		return errors.Join(err, httpError(conn, http.StatusBadRequest, "asbx: invalid host"))
	}

	remote, err := dial(ctx, host, port)
	if err != nil {
		return dialError(conn, err)
	}
	defer remote.Close()

	// Proxy-* headers are for the proxy, not the server.
	for name := range req.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "Proxy-") {
			req.Header.Del(name)
		}
	}

	req.Close = true
	if err := req.Write(remote); err != nil {
		return dialError(conn, fmt.Errorf("asbx: forwarding to %s: %w", req.URL.Host, err))
	}

	resp, err := http.ReadResponse(bufio.NewReader(remote), req)
	if err != nil {
		return dialError(conn, fmt.Errorf("asbx: reading the response from %s: %w", req.URL.Host, err))
	}
	defer resp.Body.Close()

	resp.Close = true

	return resp.Write(conn)
}
