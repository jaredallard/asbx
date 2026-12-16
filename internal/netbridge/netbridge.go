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

// Package netbridge limits the container's network to the domains and
// IP ranges in network_allowlist.
//
// The container runs without a network. Programs in it connect through
// a proxy, on [ProxyAddr], or ssh's ProxyCommand, both of which open a
// stream to the host over [stdiobridge]. The host checks each
// destination against the [Allowlist] and, if it's allowed, connects to
// it and relays the stream. Nothing the agent does inside the container
// can widen that, since nothing there has a route out.
//
// Each stream starts with one [request] line from the container and one
// [response] line from the host, both JSON. They're read a byte at a
// time, so that neither end reads past them into the relayed bytes.
package netbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
)

// SocketEnv is the environment variable that holds the path of the
// bridge's socket inside the container. It's only set when
// network_allowlist is.
const SocketEnv = "ASBX_NET_SOCKET"

// Socket is where the bridge listens inside the container.
const Socket = "/run/asbx/net.sock"

// ProxyAddr is where the proxy listens inside the container, for HTTP
// and SOCKS5 clients alike.
const ProxyAddr = "127.0.0.1:3128"

// maxLine is the longest request or response line either end reads.
const maxLine = 4 << 10 // 4 KiB.

// request is what the container sends to connect to Host on Port.
type request struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// response is the host's answer to a [request]. Err is empty when it
// connected, after which the stream relays the connection.
type response struct {
	Err string `json:"err,omitempty"`

	// Refused is set when Err is because network_allowlist doesn't allow
	// the destination, rather than the connection failing.
	Refused bool `json:"refused,omitempty"`
}

// RefusedError is returned by [Dial] when network_allowlist doesn't
// allow the destination.
type RefusedError struct {
	Msg string
}

// Error implements error.
func (e *RefusedError) Error() string {
	return e.Msg
}

// writeLine writes v as one JSON line to w.
func writeLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}

	_, err = w.Write(append(data, '\n'))

	return err
}

// readLine reads one JSON line from r into v, a byte at a time, so that
// nothing after it is read.
func readLine(r io.Reader, v any) error {
	var buf bytes.Buffer
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}

		if b[0] == '\n' {
			break
		}

		if buf.Len() >= maxLine {
			return errors.New("line too long")
		}

		buf.WriteByte(b[0])
	}

	return json.Unmarshal(buf.Bytes(), v)
}

// closeWriter is a connection that can be closed for writing only, so
// that the other end reads EOF but can still answer.
type closeWriter interface {
	CloseWrite() error
}

// closeWrite closes the writing side of conn, or all of it when it
// can't close only that.
func closeWrite(conn io.Closer) {
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite() //nolint:errcheck // Why: the other end going away is how it's finished.
		return
	}

	_ = conn.Close() //nolint:errcheck // Why: see above.
}

// splice copies between a and b, in both directions, until both are
// done. Each direction ending closes the writing side it copied to, so
// that the other end sees EOF the way it would have without the relay.
func splice(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(b, a) //nolint:errcheck // Why: either end closing is how it's finished.
		closeWrite(b)
	})

	_, _ = io.Copy(a, b) //nolint:errcheck // Why: see above.
	closeWrite(a)

	wg.Wait()
}

// bufferedConn is a connection whose first bytes were already read
// into r, which is read from first.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

// Read implements io.Reader.
func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// CloseWrite closes the writing side of the connection, when it can.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}

	return c.Close()
}
