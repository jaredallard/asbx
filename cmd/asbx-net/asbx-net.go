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

// Package main implements asbx-net. It connects programs in the
// container, which has no network of its own when network_allowlist is
// set, to the destinations the host allows, through the host.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"git.rgst.io/jaredallard/asbx/internal/netbridge"
	"git.rgst.io/jaredallard/asbx/internal/stdiobridge"
)

// usage is how asbx-net is run.
const usage = `usage: asbx-net <command>

  proxy                 serve HTTP and SOCKS5 proxy clients on ` + netbridge.ProxyAddr + `
  connect <host> <port> connect stdio to host:port, for ssh's ProxyCommand
  bridge                relay to the host, which asbx runs with docker exec`

// dial connects to host on port through the bridge in SocketEnv.
func dial(ctx context.Context, host string, port int) (net.Conn, error) {
	return netbridge.Dial(ctx, os.Getenv(netbridge.SocketEnv), host, port)
}

// run runs the command in args.
func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}

	switch args[0] {
	case "bridge":
		return stdiobridge.Bridge(ctx, stdiobridge.Stdio(), netbridge.Socket)
	case "proxy":
		if os.Getenv(netbridge.SocketEnv) == "" {
			return netbridge.ErrUnavailable
		}

		l, err := net.Listen("tcp", netbridge.ProxyAddr)
		if err != nil {
			return err
		}

		return netbridge.ServeProxy(ctx, l, dial, func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "asbx-net: "+format+"\n", args...)
		})
	case "connect":
		if len(args) != 3 {
			return fmt.Errorf("%s", usage)
		}

		port, err := strconv.Atoi(args[2])
		if err != nil {
			return fmt.Errorf("invalid port %q", args[2])
		}

		return netbridge.Connect(ctx, dial, os.Stdin, os.Stdout, args[1], port)
	default:
		return fmt.Errorf("%s", usage)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)

	err := run(ctx, os.Args[1:])
	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
