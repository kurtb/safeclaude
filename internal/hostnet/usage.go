package hostnet

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	usageTable    = "devvm_per_project"
	usageTimeout  = 2 * time.Second
	maxUsageReply = 4096
)

var (
	capRule      = regexp.MustCompile(`(?m)^\s*tcp-request connection reject if \{ sc0_conn_cur gt ([0-9]+) \}\s*$`)
	tableHeader  = regexp.MustCompile(`^# table: ` + usageTable + `, type: ip, size:([0-9]+), used:([0-9]+)$`)
	currentCount = regexp.MustCompile(`\bconn_cur=([0-9]+)(?:\s|$)`)
)

func connectionCap(config string) (int, error) {
	caps := capRule.FindAllStringSubmatch(config, 3)
	if !utf8.ValidString(config) || len(caps) != 2 || caps[0][1] != caps[1][1] {
		return 0, errors.New("no common HTTP and HTTPS cap in the applied proxy config")
	}
	return strconv.Atoi(caps[0][1])
}

func connectionCount(reply, key string) (int, error) {
	lines := strings.Split(strings.ReplaceAll(reply, "\r", "\n"), "\n")
	header := tableHeader.FindStringSubmatch(lines[0])
	if header == nil {
		return 0, errors.New("could not read the proxy stick table")
	}
	var entries []string
	for _, line := range lines[1:] {
		if line != "" && !tableHeader.MatchString(line) {
			entries = append(entries, line)
		}
	}
	if len(entries) == 0 {
		size, sizeErr := strconv.Atoi(header[1])
		used, usedErr := strconv.Atoi(header[2])
		if sizeErr != nil || usedErr != nil {
			return 0, errors.New("could not read the proxy stick table")
		}
		if used >= size {
			return 0, errors.New("proxy stick table full; this subnet has no tracked entry")
		}
		return 0, nil
	}
	if len(entries) == 1 && slices.Contains(strings.Fields(entries[0]), "key="+key) {
		if match := currentCount.FindStringSubmatch(entries[0]); match != nil {
			return strconv.Atoi(match[1])
		}
	}
	return 0, errors.New("could not read the connection count for this subnet")
}

func proxyUsage(appliedDir, cidr string) (string, error) {
	address, mask, _ := strings.Cut(cidr, "/")
	addr, err := netip.ParseAddr(address)
	// IPv4Network also accepts a dotted netmask or its inverse (host mask).
	is24 := strings.TrimLeft(mask, "0") == "24" || mask == "255.255.255.0" || mask == "0.0.0.255"
	if err != nil || !addr.Is4() || !is24 {
		return "", errors.New("this check only supports /24 bridges")
	}
	subnet := netip.PrefixFrom(addr, 24).Masked()
	config, err := os.ReadFile(filepath.Join(appliedDir, "haproxy.cfg"))
	if err != nil {
		return "", err
	}
	limit, err := connectionCap(string(config))
	if err != nil {
		return "", err
	}
	conn, err := net.DialTimeout("unix", filepath.Join(appliedDir, "usage.sock"), usageTimeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	current, err := queryUsage(conn.(*net.UnixConn), subnet.Addr().String())
	if err != nil {
		return "", err
	}
	summary := fmt.Sprintf("proxy connections in accepting worker: %d/%d active on %s", current, limit, subnet)
	if current >= limit {
		return "WARN  " + summary + " (quota full at sample time; new connections may be rejected)", nil
	}
	return "INFO  " + summary, nil
}

func queryUsage(conn *net.UnixConn, key string) (int, error) {
	if err := conn.SetDeadline(time.Now().Add(usageTimeout)); err != nil {
		return 0, err
	}
	// A missing key can return a blank line. Ask for the table header as
	// well so we can distinguish idle subnets from missing or full tables.
	_, err := fmt.Fprintf(conn, "show table;show table %s key %s\n", usageTable, key)
	if err == nil {
		err = conn.CloseWrite()
	}
	if err != nil {
		return 0, err
	}
	reply, err := io.ReadAll(io.LimitReader(conn, maxUsageReply+1))
	if err != nil {
		return 0, err
	}
	if len(reply) > maxUsageReply {
		return 0, errors.New("unexpected reply from the proxy stats socket")
	}
	for _, b := range reply {
		if b >= utf8.RuneSelf {
			return 0, errors.New("unexpected reply from the proxy stats socket")
		}
	}
	return connectionCount(string(reply), key)
}
