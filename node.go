package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Matches the Pod UID in both cgroup layouts:
//
//	cgroupfs: /kubepods/burstable/pod1b2c3d4e-..../<container>
//	systemd:  /kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1b2c3d4e_....slice/...
var podUIDRegexp = regexp.MustCompile(`pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})`)

func podUIDFromCgroup(cgroup []byte) string {
	m := podUIDRegexp.FindSubmatch(cgroup)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(string(m[1]), "_", "-")
}

// findPodPIDs walks procRoot and returns one PID per wanted Pod UID. All
// containers in a Pod share one network namespace, so any of its PIDs will do.
func findPodPIDs(ctx context.Context, wanted map[string]podInfo) (map[string]int, error) {
	pids := map[string]int{}
	if len(wanted) == 0 {
		return pids, ctx.Err()
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("read procfs: %w", err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cgroup, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cgroup"))
		if err != nil {
			continue // the process exited
		}
		uid := podUIDFromCgroup(cgroup)
		if _, ok := wanted[uid]; !ok {
			continue
		}
		if _, ok := pids[uid]; !ok {
			pids[uid] = pid
		}
		if len(pids) == len(wanted) {
			break
		}
	}
	return pids, nil
}

// readPodConns reads IPv4 connections from the network namespace of pid, like sidecar mode.
// tcp6 is skipped: our Pods have no IPv6 peers, so it only holds `::` listeners and IPv4-mapped
// inbound connections, which in istio Pods duplicate the envoy side already counted in tcp.
func readPodConns(ctx context.Context, pid int, uid string) ([]tcpConnection, error) {
	checkIdentity := func() error {
		cgroup, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
		if err != nil {
			return err
		}
		if podUIDFromCgroup(cgroup) != uid {
			return fmt.Errorf("process Pod identity changed")
		}
		return nil
	}
	if err := checkIdentity(); err != nil {
		return nil, err
	}
	conns, err := readTCPConnections(ctx, filepath.Join(procRoot, strconv.Itoa(pid), "net/tcp"))
	if err != nil {
		return nil, err
	}
	if err := checkIdentity(); err != nil {
		return nil, err
	}
	return conns, nil
}

type metricFamily struct {
	help, name string
	samples    strings.Builder
}

func (f *metricFamily) add(labels string, value interface{}) {
	fmt.Fprintf(&f.samples, "%s{%s} %v\n", f.name, labels, value)
}

func (f *metricFamily) writeTo(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", f.name, f.help, f.name)
	b.WriteString(f.samples.String())
}

func collectNodeMetrics(ctx context.Context, pods map[string]podInfo) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	portTotalCount, err := getPortTotalCount()
	if err != nil {
		return "", err
	}

	total := &metricFamily{name: "port_total", help: "Total Local Port Count"}
	used := &metricFamily{name: "port_used", help: "Used Local Port Count"}
	usage := &metricFamily{name: "port_usage", help: "Local Port Usage Percentage"}
	collector := &metricFamily{name: "port_collector_pods", help: "Pods on this node by collection result"}
	overflow := &metricFamily{name: "port_collector_overflow_connections", help: "Connections aggregated because the destination budget was exceeded"}

	pids, err := findPodPIDs(ctx, pods)
	if err != nil {
		return "", err
	}
	collected, missing := 0, 0
	for uid, p := range pods {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		pid, ok := pids[uid]
		if !ok {
			missing++
			continue
		}
		conns, err := readPodConns(ctx, pid, uid)
		if err != nil {
			log.Printf("Failed to read connections of %s/%s (pid %d): %v", p.Namespace, p.Name, pid, err)
			missing++
			continue
		}
		collected++

		podLabels := fmt.Sprintf(`namespace=%q,pod_name=%q,app=%q`, p.Namespace, p.Name, p.App)
		portUsedCount := 0
		groups, overflowCount, err := groupConnections(ctx, conns, maxRemoteDestinations)
		if err != nil {
			return "", err
		}
		for remoteAddr, m := range groups {
			for state, v := range m {
				portUsedCount += v
				used.add(fmt.Sprintf(`%s,remote_addr="%s",state="%s"`, podLabels, remoteAddr, state), v)
			}
		}

		total.add(podLabels, portTotalCount)
		overflow.add(podLabels, overflowCount)
		usage.add(podLabels, fmt.Sprintf("%f", float32(portUsedCount)*100/float32(portTotalCount)))
		if total.samples.Len()+used.samples.Len()+usage.samples.Len()+overflow.samples.Len() > 16<<20 {
			return "", fmt.Errorf("node metrics exceed 16 MiB response budget")
		}
	}
	collector.add(`result="collected"`, collected)
	collector.add(`result="missing"`, missing)

	var b strings.Builder
	for _, f := range []*metricFamily{total, used, usage, collector, overflow} {
		f.writeTo(&b)
	}
	return b.String(), ctx.Err()
}
