package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
)

const maxRemoteDestinations = 1024
const maxTCPTableBytes = 16 << 20

type tcpConnection struct {
	RemAddr net.IP
	RemPort uint64
	St      uint64
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Read only the IPv4 fields used by the collector, with a hard byte limit.
// The procfs library's general TCP reader permits up to 4 GiB per table.
func readTCPConnections(ctx context.Context, path string) ([]tcpConnection, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseTCPConnections(ctx, f)
}

func parseTCPConnections(ctx context.Context, r io.Reader) ([]tcpConnection, error) {
	limited := &io.LimitedReader{R: contextReader{ctx: ctx, r: r}, N: maxTCPTableBytes + 1}
	scanner := bufio.NewScanner(limited)
	if !scanner.Scan() || !strings.HasPrefix(strings.TrimSpace(scanner.Text()), "sl ") {
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("missing TCP table header")
	}
	var conns []tcpConnection
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 {
			return nil, fmt.Errorf("invalid TCP table row")
		}
		addr, port, ok := strings.Cut(fields[2], ":")
		if !ok || len(addr) != 8 || len(port) != 4 {
			return nil, fmt.Errorf("invalid TCP remote address")
		}
		ip, err := strconv.ParseUint(addr, 16, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid TCP remote IP: %w", err)
		}
		remotePort, err := strconv.ParseUint(port, 16, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid TCP remote port: %w", err)
		}
		state, err := strconv.ParseUint(fields[3], 16, 8)
		if err != nil {
			return nil, fmt.Errorf("invalid TCP state: %w", err)
		}
		conns = append(conns, tcpConnection{
			RemAddr: net.IPv4(byte(ip), byte(ip>>8), byte(ip>>16), byte(ip>>24)),
			RemPort: remotePort, St: state,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if limited.N == 0 {
		return nil, fmt.Errorf("TCP table exceeds %d bytes", maxTCPTableBytes)
	}
	return conns, ctx.Err()
}

// groupConnections groups TCP connections by "remote addr" and "state".
// Connections whose remote port is a temporary port are counted together as OTHER.
func groupConnections(ctx context.Context, conns []tcpConnection, limit int) (map[string]map[string]int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if limit < 0 {
		return nil, 0, fmt.Errorf("destination limit must not be negative")
	}
	// The TCP input is byte-bounded. Rank destinations by current connection
	// count so a late-arriving busy destination cannot be hidden by table order.
	totals := map[string]int{}
	if limit > 0 {
		for _, c := range conns {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			if c.RemPort < 32768 {
				totals[remoteAddress(c)]++
			}
		}
	}
	destinations := make([]string, 0, len(totals))
	for destination := range totals {
		destinations = append(destinations, destination)
	}
	sort.Slice(destinations, func(i, j int) bool {
		if totals[destinations[i]] != totals[destinations[j]] {
			return totals[destinations[i]] > totals[destinations[j]]
		}
		return destinations[i] < destinations[j]
	})
	if len(destinations) > limit {
		destinations = destinations[:limit]
	}
	portStatistics := map[string]map[string]int{}
	portStatistics["OTHER"] = make(map[string]int)
	for _, destination := range destinations {
		portStatistics[destination] = make(map[string]int)
	}
	overflow := 0
	for _, c := range conns {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		portState := "UNKNOWN"
		if c.St > 0 && c.St < uint64(len(stateArray)) {
			portState = stateArray[c.St]
		}
		if c.RemPort < 32768 {
			remoteAddr := remoteAddress(c)
			if portStatistics[remoteAddr] == nil {
				portStatistics["OTHER"][portState]++
				overflow++
				continue
			}
			portStatistics[remoteAddr][portState] += 1
		} else { // temporary remote ports
			portStatistics["OTHER"][portState] += 1
		}
	}

	return portStatistics, overflow, nil
}

func remoteAddress(c tcpConnection) string {
	name := portNameMap[c.RemPort]
	if name == "" {
		name = "unknown"
	}
	return fmt.Sprintf("%s [%d:%s]", c.RemAddr, c.RemPort, name)
}
