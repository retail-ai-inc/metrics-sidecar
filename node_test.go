package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tcpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

// 127.0.0.1:8080 LISTEN, 10.0.0.2:40000 -> 10.0.0.9:6379 ESTABLISHED, 10.0.0.2:40001 -> 10.0.0.9:6379 TIME_WAIT
const podTCP = tcpHeader +
	"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1001 1 0000000000000000 100 0 0 10 0\n" +
	"   1: 0200000A:9C40 0900000A:18EB 01 00000000:00000000 00:00000000 00000000     0        0 1002 1 0000000000000000 20 4 30 10 -1\n" +
	"   2: 0200000A:9C41 0900000A:18EB 06 00000000:00000000 00:00000000 00000000     0        0 0 3 0000000000000000\n"

// [::ffff:10.0.0.2]:8080 <- [::ffff:10.0.0.7]:51000 ESTABLISHED (inbound)
const podTCP6 = "  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
	"   0: 0000000000000000FFFF00000200000A:1F90 0000000000000000FFFF00000700000A:C738 01 00000000:00000000 00:00000000 00000000     0        0 2001 1 0000000000000000 20 4 30 10 -1\n"

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "sys/net/ipv4/ip_local_port_range"), "32768\t60999\n")

	// pod A (systemd cgroup driver): pause + app container, IPv4 and IPv6 files
	writeFile(t, filepath.Join(root, "100/cgroup"), "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podaaaaaaaa_1111_2222_3333_444444444444.slice/cri-containerd-abc.scope\n")
	writeFile(t, filepath.Join(root, "100/net/tcp"), podTCP)
	writeFile(t, filepath.Join(root, "100/net/tcp6"), podTCP6)
	writeFile(t, filepath.Join(root, "101/cgroup"), "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podaaaaaaaa_1111_2222_3333_444444444444.slice/cri-containerd-def.scope\n")

	// pod B (cgroupfs driver): IPv4 only
	writeFile(t, filepath.Join(root, "200/cgroup"), "12:memory:/kubepods/besteffort/podbbbbbbbb-1111-2222-3333-444444444444/xyz\n")
	writeFile(t, filepath.Join(root, "200/net/tcp"), tcpHeader)

	// a host process outside any Pod
	writeFile(t, filepath.Join(root, "1/cgroup"), "0::/init.scope\n")
	return root
}

func TestPodUIDFromCgroup(t *testing.T) {
	cases := map[string]string{
		"0::/kubepods.slice/kubepods-pod12345678_abcd_ef01_2345_6789abcdef01.slice/cri-containerd-x.scope": "12345678-abcd-ef01-2345-6789abcdef01",
		"11:cpu:/kubepods/burstable/pod12345678-abcd-ef01-2345-6789abcdef01/0123":                          "12345678-abcd-ef01-2345-6789abcdef01",
		"0::/system.slice/containerd.service":                                                              "",
	}
	for in, want := range cases {
		if got := podUIDFromCgroup([]byte(in)); got != want {
			t.Errorf("podUIDFromCgroup(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCollectNodeMetrics(t *testing.T) {
	procRoot = fakeProc(t)
	defer func() { procRoot = "/proc" }()

	pods := map[string]podInfo{
		"aaaaaaaa-1111-2222-3333-444444444444": {Namespace: "monaka", Name: "monaka-1", App: "monaka"},
		"bbbbbbbb-1111-2222-3333-444444444444": {Namespace: "gulab", Name: "gulab-1", App: "gulab"},
		"cccccccc-1111-2222-3333-444444444444": {Namespace: "gulab", Name: "gone", App: "gulab"},
	}
	out, err := collectNodeMetrics(context.Background(), pods)
	if err != nil {
		t.Fatal(err)
	}

	a := `namespace="monaka",pod_name="monaka-1",app="monaka"`
	for _, want := range []string{
		`port_total{` + a + `} 28232`,
		`port_used{` + a + `,remote_addr="0.0.0.0 [0:unknown]",state="LISTEN"} 1`,
		`port_used{` + a + `,remote_addr="10.0.0.9 [6379:redis]",state="ESTABLISHED"} 1`,
		`port_used{` + a + `,remote_addr="10.0.0.9 [6379:redis]",state="TIME_WAIT"} 1`,
		`port_usage{` + a + `} 0.010626`, // 3 / 28232, tcp6 not counted
		`port_total{namespace="gulab",pod_name="gulab-1",app="gulab"} 28232`,
		`port_collector_pods{result="collected"} 2`,
		`port_collector_pods{result="missing"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, `remote_addr="OTHER"`) {
		t.Errorf("tcp6 connections must not be counted:\n%s", out)
	}
	if strings.Count(out, "# TYPE port_used gauge") != 1 {
		t.Errorf("expected one TYPE line per metric family:\n%s", out)
	}
}

func TestNodeResponseBudgetCompactsDestinationsAndPreservesTotals(t *testing.T) {
	previous := procRoot
	procRoot = fakeProc(t)
	t.Cleanup(func() { procRoot = previous })
	pods := map[string]podInfo{
		"aaaaaaaa-1111-2222-3333-444444444444": {Namespace: "test", Name: "busy", App: "app"},
	}
	full, err := collectNodeMetrics(context.Background(), pods)
	if err != nil {
		t.Fatal(err)
	}
	budget := len(full) - 1
	compact, err := collectNodeMetricsWithBudget(context.Background(), pods, budget)
	if err != nil {
		t.Fatal(err)
	}
	labels := `namespace="test",pod_name="busy",app="app"`
	for _, want := range []string{
		`port_total{` + labels + `} 28232`,
		`port_usage{` + labels + `} 0.010626`,
		`port_used{` + labels + `,remote_addr="OTHER",state="ESTABLISHED"} 1`,
		`port_collector_detail_limited{` + labels + `} 1`,
		`port_collector_pods{result="collected"} 1`,
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("missing %q in compact response:\n%s", want, compact)
		}
	}
	if len(compact) > budget {
		t.Fatalf("response size %d exceeds budget %d", len(compact), budget)
	}
}

func TestNodeResponseBudgetPreservesOtherPodsAndReportsOmissions(t *testing.T) {
	previous := procRoot
	procRoot = fakeProc(t)
	t.Cleanup(func() { procRoot = previous })
	uidA, uidB := "aaaaaaaa-1111-2222-3333-444444444444", "bbbbbbbb-1111-2222-3333-444444444444"
	b := podInfo{Namespace: "test", Name: "healthy", App: "app"}
	healthy, err := collectNodeMetrics(context.Background(), map[string]podInfo{uidB: b})
	if err != nil {
		t.Fatal(err)
	}
	limited, err := collectNodeMetricsWithBudget(context.Background(), map[string]podInfo{
		uidA: {Namespace: "test", Name: "busy", App: "app"}, uidB: b,
	}, len(healthy))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(limited, `port_total{namespace="test",pod_name="healthy",app="app"}`) || !strings.Contains(limited, `port_collector_pods{result="response_limited"} 1`) {
		t.Fatalf("healthy Pod or omission diagnostic lost:\n%s", limited)
	}
	if len(limited) > len(healthy) {
		t.Fatal("response budget exceeded")
	}
}

func TestNodePodReadFailureDoesNotDiscardHealthyPods(t *testing.T) {
	previous := procRoot
	procRoot = fakeProc(t)
	t.Cleanup(func() { procRoot = previous })
	writeFile(t, filepath.Join(procRoot, "100/net/tcp"), "invalid table\n")
	out, err := collectNodeMetrics(context.Background(), map[string]podInfo{
		"aaaaaaaa-1111-2222-3333-444444444444": {Namespace: "test", Name: "broken"},
		"bbbbbbbb-1111-2222-3333-444444444444": {Namespace: "test", Name: "healthy"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `pod_name="healthy"`) || !strings.Contains(out, `port_collector_pods{result="missing"} 1`) {
		t.Fatalf("Pod read failure affected healthy data:\n%s", out)
	}
}
