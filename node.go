package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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
	// Leave room for the discovery health metrics appended by the caller.
	return collectNodeMetricsWithBudget(ctx, pods, (16<<20)-1024)
}

type podMetricSamples struct {
	total, used, usage, overflow, detail string
}

func (s podMetricSamples) size() int {
	return len(s.total) + len(s.used) + len(s.usage) + len(s.overflow) + len(s.detail)
}

func renderPodSamples(labels string, groups map[string]map[string]int, total, overflow, detail int) podMetricSamples {
	var used strings.Builder
	count := 0
	for addr, states := range groups {
		for state, n := range states {
			count += n
			fmt.Fprintf(&used, "port_used{%s,remote_addr=%q,state=%q} %d\n", labels, addr, state, n)
		}
	}
	return podMetricSamples{
		total:    fmt.Sprintf("port_total{%s} %d\n", labels, total),
		used:     used.String(),
		usage:    fmt.Sprintf("port_usage{%s} %f\n", labels, float32(count)*100/float32(total)),
		overflow: fmt.Sprintf("port_collector_overflow_connections{%s} %d\n", labels, overflow),
		detail:   fmt.Sprintf("port_collector_detail_limited{%s} %d\n", labels, detail),
	}
}

func collectNodeMetricsWithBudget(ctx context.Context, pods map[string]podInfo, maxBytes int) (string, error) {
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
	overflow := &metricFamily{name: "port_collector_overflow_connections", help: "Connections aggregated because a destination or response budget was exceeded"}
	detail := &metricFamily{name: "port_collector_detail_limited", help: "Destination detail was reduced by a destination or response budget"}
	families := []*metricFamily{total, used, usage, collector, overflow, detail}
	// Reserve exact family headers and enough room for the worst-case diagnostic
	// counts, so response pressure cannot discard every Pod's metrics with a 503.
	var headers strings.Builder
	for _, family := range families {
		family.writeTo(&headers)
	}
	reserve := headers.Len()
	for _, result := range []string{"collected", "missing", "response_limited"} {
		reserve += len(fmt.Sprintf("port_collector_pods{result=%q} %d\n", result, len(pods)))
	}
	if maxBytes < reserve {
		return "", fmt.Errorf("response budget is too small for collection diagnostics")
	}
	remaining := maxBytes - reserve

	pids, err := findPodPIDs(ctx, pods)
	if err != nil {
		return "", err
	}
	collected, missing, responseLimited := 0, 0, 0
	uids := make([]string, 0, len(pods))
	for uid := range pods {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	for _, uid := range uids {
		p := pods[uid]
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
		podLabels := fmt.Sprintf(`namespace=%q,pod_name=%q,app=%q`, p.Namespace, p.Name, p.App)
		groups, overflowCount, err := groupConnections(ctx, conns, maxRemoteDestinations)
		if err != nil {
			return "", err
		}
		detailLimited := 0
		if overflowCount > 0 {
			detailLimited = 1
		}
		samples := renderPodSamples(podLabels, groups, portTotalCount, overflowCount, detailLimited)
		if samples.size() > remaining {
			// Preserve this Pod's totals by compacting its destinations into OTHER.
			groups, overflowCount, err = groupConnections(ctx, conns, 0)
			if err != nil {
				return "", err
			}
			samples = renderPodSamples(podLabels, groups, portTotalCount, overflowCount, 1)
		}
		if samples.size() > remaining {
			responseLimited++
			continue
		}
		remaining -= samples.size()
		collected++
		total.samples.WriteString(samples.total)
		used.samples.WriteString(samples.used)
		usage.samples.WriteString(samples.usage)
		overflow.samples.WriteString(samples.overflow)
		detail.samples.WriteString(samples.detail)
	}
	collector.add(`result="collected"`, collected)
	collector.add(`result="missing"`, missing)
	collector.add(`result="response_limited"`, responseLimited)

	var b strings.Builder
	for _, f := range families {
		f.writeTo(&b)
	}
	return b.String(), ctx.Err()
}
