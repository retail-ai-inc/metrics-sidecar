// MIT License

// Copyright (c) The RAI Authors

// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:

// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.

// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/procfs"
)

// procRoot is the procfs mount point. In node mode the collector runs with
// hostPID, so this is the host's process table.
var procRoot = "/proc"

var portNameMap map[uint64]string = map[uint64]string{
	7:     "echo",
	20:    "ftp-data",
	21:    "ftp",
	22:    "ssh",
	23:    "telnet",
	25:    "smtp",
	53:    "dns",
	66:    "oracle-sql-net",
	67:    "dhcp",
	68:    "dhcp",
	69:    "tftp",
	80:    "http",
	88:    "kerberos",
	110:   "pop3",
	143:   "imap",
	443:   "https",
	464:   "kerberos",
	465:   "smtp-ssl",
	523:   "ibm-db2",
	587:   "smtp",
	993:   "imap-ssl",
	995:   "pop3-ssl",
	1080:  "socks-proxy",
	1194:  "openvpn",
	1433:  "sql-server-2000",
	1944:  "sql-server-7",
	2483:  "oracle-db",
	2484:  "oracle-db",
	3128:  "http-proxy",
	3306:  "mysql",
	3389:  "rdp",
	5432:  "postgres",
	6379:  "redis",
	6665:  "irc",
	6669:  "irc",
	6881:  "bit-torrent",
	6999:  "bit-torrent",
	8080:  "http-proxy",
	11211: "memcached",
	26257: "cockroach-db",
	27017: "mongo-db",
}

var stateArray []string = []string{
	"",
	"ESTABLISHED",
	"SYN_SENT",
	"SYN_RECV",
	"FIN_WAIT1",
	"FIN_WAIT2",
	"TIME_WAIT",
	"CLOSE",
	"CLOSE_WAIT",
	"LAST_ACK",
	"LISTEN",
	"CLOSING",
	"NEW_SYN_RECV",
}

func getPodName() string {
	hostname, err := os.Hostname()
	if err != nil {
		log.Println("Failed to get pod name.")
		return ""
	}
	return hostname
}

func getPortTotalCount() (int, error) {
	procFS, err := procfs.NewFS(procRoot)
	if err != nil {
		return 0, fmt.Errorf("open procfs: %w", err)
	}

	portsArr, err := procFS.SysctlStrings("net/ipv4/ip_local_port_range")
	if err != nil {
		return 0, fmt.Errorf("read local port range: %w", err)
	}
	if len(portsArr) != 2 {
		return 0, fmt.Errorf("invalid local port range")
	}

	firstPort, err := strconv.Atoi(portsArr[0])
	if err != nil {
		return 0, fmt.Errorf("invalid first local port: %w", err)
	}
	lastPort, err := strconv.Atoi(portsArr[1])
	if err != nil {
		return 0, fmt.Errorf("invalid last local port: %w", err)
	}
	if firstPort < 1 || lastPort > 65535 || firstPort > lastPort {
		return 0, fmt.Errorf("invalid local port range")
	}
	return lastPort - firstPort + 1, nil
}

func getPortUsed(ctx context.Context) (map[string]map[string]int, int, error) {
	netTCP, err := readTCPConnections(ctx, filepath.Join(procRoot, "net/tcp"))
	if err != nil {
		return nil, 0, fmt.Errorf("read TCP connections: %w", err)
	}

	return groupConnections(ctx, netTCP, maxRemoteDestinations)
}

func collectSidecarMetrics(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	podName := getPodName()

	// total port count
	portTotalCount, err := getPortTotalCount()
	if err != nil {
		return "", err
	}
	portTotalOutputFormat := `
# HELP port_total Total Local Port Count
# TYPE port_total gauge
port_total{pod_name="%s"} %d
# HELP port_used Used Local Port Count
# TYPE port_used gauge`
	var output strings.Builder
	fmt.Fprintf(&output, portTotalOutputFormat, podName, portTotalCount)

	// used port count for every remote addr
	portUsedStatistics, overflow, err := getPortUsed(ctx)
	if err != nil {
		return "", err
	}
	portUsedCount := 0
	portUsedOutputFormat := `
port_used{pod_name="%s",remote_addr="%s",state="%s"} %d`
	for remoteAddr, m := range portUsedStatistics {
		for state, v := range m {
			portUsedCount += v
			fmt.Fprintf(&output, portUsedOutputFormat, podName, remoteAddr, state, v)
		}
	}

	// port usage percentage
	portUsage := float32(portUsedCount) * 100 / float32(portTotalCount)
	portUsageOutputFormat := `
# HELP port_usage Local Port Usage Percentage
# TYPE port_usage gauge
port_usage{pod_name="%s"} %f`
	fmt.Fprintf(&output, portUsageOutputFormat, podName, portUsage)
	fmt.Fprintf(&output, "\n# HELP port_collector_overflow_connections Connections aggregated because the destination budget was exceeded\n# TYPE port_collector_overflow_connections gauge\nport_collector_overflow_connections{pod_name=%q} %d\n", podName, overflow)
	return output.String(), ctx.Err()
}

func main() {
	cfg, err := loadServerConfig()
	if err != nil {
		log.Fatal(err)
	}
	var collect metricsCollector

	// MODE=sidecar (default): runs inside an app Pod and reports that Pod only.
	// MODE=node: runs as a DaemonSet with hostPID and reports every Pod on the node.
	switch mode := os.Getenv("MODE"); mode {
	case "", "sidecar":
		collect = collectSidecarMetrics
	case "node":
		nodeName := os.Getenv("NODE_NAME")
		if "" == nodeName {
			log.Fatal("NODE_NAME is required in node mode.")
		}
		pods, err := newPodCache(nodeName, os.Getenv("POD_SELECTOR"))
		if err != nil {
			log.Fatal(err)
		}
		go pods.run(30 * time.Second)
		collect = func(ctx context.Context) (string, error) {
			snapshot, err := pods.snapshot()
			if err != nil {
				return "", err
			}
			output, err := collectNodeMetrics(ctx, snapshot.pods)
			if err != nil {
				return "", err
			}
			return output + snapshot.discoveryMetrics(time.Now()), nil
		}
	default:
		log.Fatalf("Unknown MODE %q, expected sidecar or node.", mode)
	}

	server := newMetricsServer(cfg.address, newMetricsHandler(collect, cfg.token, 5*time.Second, 10*time.Second))
	if cfg.certFile != "" {
		err = server.ListenAndServeTLS(cfg.certFile, cfg.keyFile)
	} else {
		err = server.ListenAndServe()
	}
	log.Fatal(err)
}
