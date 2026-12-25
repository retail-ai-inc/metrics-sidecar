package main

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTCPConnections(t *testing.T) {
	conns, err := parseTCPConnections(context.Background(), strings.NewReader(podTCP))
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 3 || conns[1].RemAddr.String() != "10.0.0.9" || conns[1].RemPort != 6379 || conns[1].St != 1 {
		t.Fatalf("unexpected connections: %+v", conns)
	}
	for _, data := range []string{"", "bad header\n", tcpHeader + "invalid row\n", strings.Replace(podTCP, "0900000A:18EB", "not-an-ip:18EB", 1)} {
		if _, err := parseTCPConnections(context.Background(), strings.NewReader(data)); err == nil {
			t.Fatal("invalid TCP table accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := parseTCPConnections(ctx, strings.NewReader(podTCP)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestTCPTableSizeLimit(t *testing.T) {
	row := strings.Split(podTCP, "\n")[1] + "\n"
	table := tcpHeader + strings.Repeat(row, maxTCPTableBytes/len(row)+1)
	if _, err := parseTCPConnections(context.Background(), strings.NewReader(table)); err == nil {
		t.Fatal("oversized TCP table accepted")
	}
}

func TestDestinationBudgetPreservesTotalsAndUnknownStates(t *testing.T) {
	conns := []tcpConnection{
		{RemAddr: net.ParseIP("10.0.0.1"), RemPort: 80, St: 1},
		{RemAddr: net.ParseIP("10.0.0.2"), RemPort: 80, St: 1},
		{RemAddr: net.ParseIP("10.0.0.1"), RemPort: 80, St: 1},
		{RemAddr: net.ParseIP("10.0.0.3"), RemPort: 40000, St: 255},
	}
	groups, overflow, err := groupConnections(context.Background(), conns, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || overflow != 1 || groups["OTHER"]["UNKNOWN"] != 1 || groups["OTHER"]["ESTABLISHED"] != 1 || groups["10.0.0.1 [80:http]"]["ESTABLISHED"] != 2 {
		t.Fatalf("groups=%v overflow=%d", groups, overflow)
	}
}

func TestDestinationBudgetKeepsBusiestDestinations(t *testing.T) {
	conns := []tcpConnection{{RemAddr: net.ParseIP("10.0.0.1"), RemPort: 80, St: 1}}
	for range 5 {
		conns = append(conns, tcpConnection{RemAddr: net.ParseIP("10.0.0.9"), RemPort: 6379, St: 1})
	}
	groups, overflow, err := groupConnections(context.Background(), conns, 1)
	if err != nil || groups["10.0.0.9 [6379:redis]"]["ESTABLISHED"] != 5 || groups["OTHER"]["ESTABLISHED"] != 1 || overflow != 1 {
		t.Fatalf("busy late destination lost: groups=%v overflow=%d error=%v", groups, overflow, err)
	}
}

func BenchmarkGroupConnectionsHighCardinality(b *testing.B) {
	conns := make([]tcpConnection, 65536)
	for i := range conns {
		conns[i] = tcpConnection{RemAddr: net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)), RemPort: 80, St: 1}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := groupConnections(context.Background(), conns, maxRemoteDestinations); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSidecarCollectionFailureAndExposition(t *testing.T) {
	previous := procRoot
	procRoot = fakeProc(t)
	t.Cleanup(func() { procRoot = previous })
	writeFile(t, filepath.Join(procRoot, "net/tcp"), podTCP)
	out, err := collectSidecarMetrics(context.Background())
	if err != nil || !strings.HasSuffix(out, "\n") || !strings.Contains(out, "10.0.0.9 [6379:redis]") {
		t.Fatalf("collection: %q %v", out, err)
	}
	writeFile(t, filepath.Join(procRoot, "sys/net/ipv4/ip_local_port_range"), "61000 32768\n")
	if _, err := collectSidecarMetrics(context.Background()); err == nil {
		t.Fatal("invalid range accepted")
	}
	writeFile(t, filepath.Join(procRoot, "sys/net/ipv4/ip_local_port_range"), "32768 60999\n")
	writeFile(t, filepath.Join(procRoot, "net/tcp"), "invalid\n")
	if _, err := collectSidecarMetrics(context.Background()); err == nil {
		t.Fatal("read failure reported as successful collection")
	}
}

func TestNodeCollectionCancellationAndPodIdentity(t *testing.T) {
	previous := procRoot
	procRoot = fakeProc(t)
	t.Cleanup(func() { procRoot = previous })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := collectNodeMetrics(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := readPodConns(context.Background(), 100, "wrong-pod"); err == nil {
		t.Fatal("mismatched Pod identity accepted")
	}
}
