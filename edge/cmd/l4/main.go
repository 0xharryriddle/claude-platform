// Command l4 runs the Edge Layer's L4 load balancer on one node: it loads the
// XDP program onto the interface holding --own-ip, health-checks the L7 nodes,
// keeps the Maglev table current and announces the VIP through BIRD while at
// least one L7 is healthy.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/l4"
)

func main() {
	var (
		ownIP    = flag.String("own-ip", "", "this node's address on the PoP network")
		vip      = flag.String("vip", "10.100.0.1:443", "anycast VIP and port")
		l7       = flag.String("l7", "", "L7 nodes: name=ip,...")
		admin    = flag.Int("admin-port", 9901, "L7 admin port (/healthz)")
		hash     = flag.String("hash", "maglev", "maglev or modulo")
		lru      = flag.Bool("lru", true, "keep flows on their L7 with the LRU flow table")
		xdpMode  = flag.String("xdp-mode", "generic", "generic or native")
		metrics  = flag.String("metrics", ":9900", "metrics listen address")
		proto    = flag.String("bird-protocol", "vip", "BIRD protocol announcing the VIP")
		interval = flag.Duration("interval", time.Second, "health check interval")
	)
	flag.Parse()
	if err := run(*ownIP, *vip, *l7, *admin, *hash, *lru, *xdpMode, *metrics, *proto, *interval); err != nil {
		slog.Error("l4", "err", err)
		os.Exit(1)
	}
}

func run(ownIP, vip, l7s string, admin int, hash string, lru bool, xdpMode, metrics, proto string, interval time.Duration) error {
	own, err := netip.ParseAddr(ownIP)
	if err != nil {
		return fmt.Errorf("--own-ip: %w", err)
	}
	vipAP, err := netip.ParseAddrPort(vip)
	if err != nil {
		return fmt.Errorf("--vip: %w", err)
	}
	if hash != "maglev" && hash != "modulo" {
		return fmt.Errorf("--hash must be maglev or modulo")
	}
	nodes, err := parseNodes(l7s, admin)
	if err != nil {
		return err
	}
	ifc, err := interfaceWith(own)
	if err != nil {
		return err
	}
	dp, err := l4.Load()
	if err != nil {
		return err
	}
	defer dp.Close()
	if err := dp.SetConfig(l4.Config{VIP: vipAP, OwnIP: own, OwnMAC: ifc.HardwareAddr, LRU: lru}); err != nil {
		return err
	}
	ctrl := &l4.Controller{
		Maps: dp, Nodes: nodes, Check: l4.CheckHTTP(500 * time.Millisecond),
		Resolve: l4.ResolveMAC, Hash: hash, Stats: dp.Stats,
		Announce: func(up bool) error {
			verb := "disable"
			if up {
				verb = "enable"
			}
			out, err := exec.Command("birdc", verb, proto).CombinedOutput()
			slog.Info("announce", "up", up, "birdc", strings.TrimSpace(string(out)))
			return err
		},
	}
	// The first table is written before attaching, so no packet sees a stale map.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := ctrl.Tick(ctx); err != nil {
		return err
	}
	if err := dp.Attach(ifc.Name, xdpMode == "generic"); err != nil {
		return err
	}
	slog.Info("xdp attached", "iface", ifc.Name, "mode", xdpMode, "hash", hash, "lru", lru)
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { ctrl.Metrics(w) })
	go func() {
		if err := http.ListenAndServe(metrics, mux); err != nil {
			slog.Error("metrics", "err", err)
		}
	}()
	ctrl.Run(ctx, interval)
	return nil
}

func parseNodes(s string, admin int) ([]l4.Node, error) {
	var nodes []l4.Node
	for _, part := range strings.Split(s, ",") {
		name, ip, ok := strings.Cut(strings.TrimSpace(part), "=")
		addr, err := netip.ParseAddr(ip)
		if !ok || name == "" || err != nil {
			return nil, fmt.Errorf("--l7: bad entry %q (want name=ip)", part)
		}
		nodes = append(nodes, l4.Node{Name: name, IP: addr, AdminPort: admin})
	}
	if len(nodes) > l4.MaxBackends {
		return nil, fmt.Errorf("--l7: at most %d nodes", l4.MaxBackends)
	}
	return nodes, nil
}

func interfaceWith(ip netip.Addr) (*net.Interface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, ifc := range ifs {
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr() == ip {
				return &ifc, nil
			}
		}
	}
	return nil, fmt.Errorf("no interface holds %v", ip)
}
