package l4

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/health"
	"github.com/0xharryriddle/claude-platform/edge/maglev"
)

// Node is an L7 node; its index in Controller.Nodes is its stable backend index.
type Node struct {
	Name      string
	IP        netip.Addr
	AdminPort int
}

// Result of one health check.
type Result int

const (
	Up       Result = iota
	Draining        // answering, but refusing new flows: keep existing flows
	Dead            // not answering: purge its flows so clients reconnect
)

// Maps is the part of the data plane the controller writes (*Dataplane).
type Maps interface {
	SetBackend(idx uint32, b Backend) error
	SetTable(t []uint32) error
	PurgeFlows(idx uint32) (int, error)
}

// Controller keeps the data plane's table in step with the L7 nodes' health.
type Controller struct {
	Maps     Maps
	Nodes    []Node
	Check    func(context.Context, Node) Result
	Resolve  func(netip.Addr) (net.HardwareAddr, error)
	Hash     string // "maglev" (default) or "modulo"
	Announce func(up bool) error
	Stats    func() (Stats, error) // optional, for Metrics

	state     []nodeState
	healthy   []string // sorted names in the current table
	version   int
	announced *bool
}

type nodeState struct {
	tr     health.Tracker
	up     bool
	mac    string // last MAC written to the data plane
	last   Result
	purged bool
}

// Tick checks every node once and updates the data plane if the healthy set changed.
func (c *Controller) Tick(ctx context.Context) error {
	if c.state == nil {
		c.state = make([]nodeState, len(c.Nodes))
	}
	for i, n := range c.Nodes {
		st := &c.state[i]
		st.last = c.Check(ctx, n)
		up, changed := st.tr.Observe(st.last == Up)
		if up && !changed {
			c.refreshMAC(i) // a recreated L7 keeps its IP but gets a new MAC
		}
		if changed && up {
			if err := c.useBackend(i); err != nil {
				slog.Warn("backend not usable", "node", n.Name, "err", err)
				st.tr = health.Tracker{} // start again from down
				up = false
			} else {
				st.purged = false
			}
		}
		st.up = up
	}
	healthy := c.healthyNames()
	if c.version == 0 || !slices.Equal(healthy, c.healthy) {
		if err := c.Maps.SetTable(c.table(healthy)); err != nil {
			return fmt.Errorf("set table: %w", err)
		}
		c.healthy = healthy
		c.version++
		slog.Info("table updated", "version", c.version, "healthy", healthy)
	}
	// Once the table no longer points at a dead node, drop its flows so its
	// clients are re-hashed instead of black-holed. Draining nodes keep theirs.
	for i, n := range c.Nodes {
		st := &c.state[i]
		if st.up || st.purged || st.last != Dead {
			continue
		}
		k, err := c.Maps.PurgeFlows(uint32(i))
		if err != nil {
			return fmt.Errorf("purge flows of %s: %w", n.Name, err)
		}
		slog.Info("flows purged", "node", n.Name, "count", k)
		st.purged = true
	}
	want := len(healthy) > 0
	if c.announced == nil || *c.announced != want {
		if err := c.Announce(want); err != nil {
			return fmt.Errorf("announce %v: %w", want, err)
		}
		c.announced = &want
	}
	return nil
}

func (c *Controller) useBackend(i int) error {
	n := c.Nodes[i]
	mac, err := c.Resolve(n.IP)
	if err != nil {
		return err
	}
	if err := c.Maps.SetBackend(uint32(i), Backend{IP: n.IP, MAC: mac}); err != nil {
		return err
	}
	c.state[i].mac = mac.String()
	return nil
}

func (c *Controller) refreshMAC(i int) {
	mac, err := c.Resolve(c.Nodes[i].IP)
	if err != nil || mac.String() == c.state[i].mac {
		return
	}
	slog.Info("backend MAC changed", "node", c.Nodes[i].Name, "from", c.state[i].mac, "to", mac)
	if err := c.useBackend(i); err != nil {
		slog.Warn("rewrite backend", "node", c.Nodes[i].Name, "err", err)
	}
}

func (c *Controller) healthyNames() []string {
	var out []string
	for i, st := range c.state {
		if st.up {
			out = append(out, c.Nodes[i].Name)
		}
	}
	slices.Sort(out)
	return out
}

// table builds the slot → stable index table over the sorted healthy names.
func (c *Controller) table(healthy []string) []uint32 {
	t := make([]uint32, TableSize)
	if len(healthy) == 0 {
		for i := range t {
			t[i] = NoBackend
		}
		return t
	}
	idx := map[string]uint32{}
	for i, n := range c.Nodes {
		idx[n.Name] = uint32(i)
	}
	var owners []int
	if c.Hash == "modulo" {
		owners = maglev.Modulo(len(healthy), TableSize)
	} else {
		owners, _ = maglev.Build(healthy, TableSize) // TableSize is prime, healthy non-empty
	}
	for i, o := range owners {
		t[i] = idx[healthy[o]]
	}
	return t
}

// Run ticks every interval until ctx ends.
func (c *Controller) Run(ctx context.Context, interval time.Duration) {
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		if err := c.Tick(ctx); err != nil {
			slog.Error("tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// Metrics writes the controller's state and data plane counters as text.
// Called from the metrics handler, concurrently with Run: ponytail: it reads
// state without a lock; the values are monotonic counters or small flags.
func (c *Controller) Metrics(w io.Writer) {
	var s Stats
	if c.Stats != nil {
		s, _ = c.Stats()
	}
	for i, n := range c.Nodes {
		up := 0
		if i < len(c.state) && c.state[i].up {
			up = 1
		}
		fmt.Fprintf(w, "edge_l4_backend_up{backend=%q} %d\n", n.Name, up)
		fmt.Fprintf(w, "edge_l4_backend_packets_total{backend=%q} %d\n", n.Name, s.Backends[i].Packets)
		fmt.Fprintf(w, "edge_l4_backend_bytes_total{backend=%q} %d\n", n.Name, s.Backends[i].Bytes)
	}
	fmt.Fprintf(w, "edge_l4_table_version %d\n", c.version)
	fmt.Fprintf(w, "edge_l4_flow_hits_total %d\nedge_l4_flow_misses_total %d\nedge_l4_drops_total %d\n", s.Hits, s.Misses, s.Drops)
}

// CheckHTTP returns a check that calls GET /healthz on the node's admin port:
// 200 is Up, any other status Draining, no answer Dead.
func CheckHTTP(timeout time.Duration) func(context.Context, Node) Result {
	client := &http.Client{Timeout: timeout}
	return func(ctx context.Context, n Node) Result {
		u := "http://" + netip.AddrPortFrom(n.IP, uint16(n.AdminPort)).String() + "/healthz"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return Dead
		}
		resp, err := client.Do(req)
		if err != nil {
			return Dead
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return Up
		}
		return Draining
	}
}

