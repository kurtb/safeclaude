package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// Run the endpoints inside the stock guests; only the host control uses Go.
const listen = `
import socket, sys
with socket.socket() as sock:
    sock.bind((sys.argv[1], 0))
    sock.listen()
    sock.settimeout(20)
    print(sock.getsockname()[1], flush=True)
    conn, _ = sock.accept()
    with conn:
        conn.sendall(b"devvm\n")
`

// A timeout is consistent with a firewall drop, though a slow guest can
// also time out. Always require a successful host connection afterwards.
const probe = `
import errno, socket, sys
try:
    socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=3).close()
except OSError as exc:
    if isinstance(exc, TimeoutError) or exc.errno in (errno.ECONNREFUSED, errno.EHOSTUNREACH, errno.ENETUNREACH):
        sys.exit(0)
    raise
sys.exit("cross-project connection succeeded")
`

func isolation(ctx context.Context, a, b guest) error {
	var previous string
	for _, vm := range []guest{a, b} {
		bridge, err := output(command(ctx, "incus", "config", "device", "get", string(vm), "eth0", "network"))
		if err != nil {
			return err
		}
		if bridge == previous || bridge != "dvmp-"+string(vm[len(vm)-8:]) {
			return errors.New("expected two distinct project bridges")
		}
		previous = bridge
	}
	for _, vm := range []guest{a, b} {
		if err := stream(vm.exec(ctx, "curl", "-4fsS", "--max-time", "20", "-o", "/dev/null", "https://github.com/robots.txt")); err != nil {
			return err
		}
	}
	if err := direction(ctx, a, b); err != nil {
		return err
	}
	if err := direction(ctx, b, a); err != nil {
		return err
	}
	fmt.Println("Both VMs reached GitHub and denied connections to the other VM's test service.")
	return nil
}

func direction(ctx context.Context, server, client guest) (err error) {
	routes, err := output(server.exec(ctx, "ip", "-j", "-4", "route", "show", "default"))
	if err != nil {
		return err
	}
	var defaults []struct{ PrefSrc netip.Addr }
	if err = json.Unmarshal([]byte(routes), &defaults); err != nil {
		return err
	}
	if len(defaults) == 0 || !defaults[0].PrefSrc.Is4() || !defaults[0].PrefSrc.IsPrivate() {
		return fmt.Errorf("invalid default route on %s", server)
	}
	addr := defaults[0].PrefSrc.String()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	listener := server.exec(ctx, "python3", "-uc", listen, addr)
	stdout, err := listener.StdoutPipe()
	if err != nil {
		return err
	}
	if err = listener.Start(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			cancel()
		}
		err = errors.Join(err, check(listener, listener.Wait()))
	}()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		return fmt.Errorf("no listener port from %s: %v", server, scanner.Err())
	}
	port := scanner.Text()
	if n, parseErr := strconv.ParseUint(port, 10, 16); parseErr != nil || n == 0 {
		return fmt.Errorf("invalid listener port %q", port)
	}
	if err = stream(client.exec(ctx, "python3", "-c", probe, addr, port)); err != nil {
		return err
	}
	// A failed guest connection only proves isolation if the service works.
	return hostControl(ctx, net.JoinHostPort(addr, port))
}

func hostControl(ctx context.Context, address string) (err error) {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4", address)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	if err = conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if line != "devvm\n" {
		return fmt.Errorf("unexpected response from %s", address)
	}
	return nil
}
