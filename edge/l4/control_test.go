package l4

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/maglev"
)

type fakeMaps struct {
	macs   map[uint32]string
	log    []string
	tables [][]uint32
	purged []uint32
}

func (f *fakeMaps) SetBackend(i uint32, b Backend) error {
	if f.macs == nil {
		f.macs = map[uint32]string{}
	}
	f.macs[i] = b.MAC.String()
	f.log = append(f.log, "backend "+strconv.Itoa(int(i)))
	return nil
}
func (f *fakeMaps) SetTable(t []uint32) error {
	f.log = append(f.log, "table")
	f.tables = append(f.tables, slices.Clone(t))
	return nil
}
func (f *fakeMaps) PurgeFlows(i uint32) (int, error) {
	f.purged = append(f.purged, i)
	return 1, nil
}

type harness struct {
	c       *Controller
	maps    *fakeMaps
	results map[string]Result
	ann     []bool
}

func newHarness(hash string) *harness {
	h := &harness{maps: &fakeMaps{}, results: map[string]Result{}}
	nodes := []Node{
		{Name: "l7-c", IP: netip.MustParseAddr("10.1.0.23")},
		{Name: "l7-a", IP: netip.MustParseAddr("10.1.0.21")},
		{Name: "l7-b", IP: netip.MustParseAddr("10.1.0.22")},
	}
	for _, n := range nodes {
		h.results[n.Name] = Up
	}
	h.c = &Controller{
		Maps:    h.maps,
		Nodes:   nodes,
		Check:   func(_ context.Context, n Node) Result { return h.results[n.Name] },
		Resolve: func(netip.Addr) (net.HardwareAddr, error) { return net.HardwareAddr{2, 0, 0, 0, 0, 1}, nil },
		Hash:    hash,
		Announce: func(up bool) error {
			h.ann = append(h.ann, up)
			return nil
		},
	}
	return h
}

func (h *harness) tick(t *testing.T, n int) {
	t.Helper()
	for range n {
		if err := h.c.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *harness) last() []uint32 { return h.maps.tables[len(h.maps.tables)-1] }

// expected maps a table over sorted names to the nodes' stable indices.
func expected(table []int, sorted []string, nodes []Node) []uint32 {
	idx := map[string]uint32{}
	for i, n := range nodes {
		idx[n.Name] = uint32(i)
	}
	out := make([]uint32, len(table))
	for i, b := range table {
		out[i] = idx[sorted[b]]
	}
	return out
}

func TestControllerBuildsTableFromHealthyNodes(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 2)
	want, _ := maglev.Build([]string{"l7-a", "l7-b", "l7-c"}, TableSize)
	if !slices.Equal(h.last(), expected(want, []string{"l7-a", "l7-b", "l7-c"}, h.c.Nodes)) {
		t.Fatal("table does not match maglev over sorted healthy names")
	}
	// The first tick writes an all-NoBackend table (a fresh map is all zeros,
	// which is backend 0); the healthy table comes after the backends.
	want2 := []string{"table", "backend 0", "backend 1", "backend 2", "table"}
	if !slices.Equal(h.maps.log, want2) {
		t.Fatalf("writes %v, want %v", h.maps.log, want2)
	}
}

func TestDrainingKeepsFlows(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 2)
	h.results["l7-b"] = Draining
	h.tick(t, 2)
	if slices.Contains(h.last(), 2) {
		t.Fatal("draining node still in the table")
	}
	if len(h.maps.purged) != 0 {
		t.Fatalf("flows purged for a draining node: %v", h.maps.purged)
	}
}

func TestDeadPurgesFlows(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 2)
	h.results["l7-b"] = Dead
	h.tick(t, 4)
	if slices.Contains(h.last(), 2) {
		t.Fatal("dead node still in the table")
	}
	if !slices.Equal(h.maps.purged, []uint32{2}) {
		t.Fatalf("purged %v, want [2] once", h.maps.purged)
	}
}

func TestDrainingThenDeadPurges(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 2)
	h.results["l7-b"] = Draining
	h.tick(t, 2)
	h.results["l7-b"] = Dead
	h.tick(t, 1)
	if !slices.Equal(h.maps.purged, []uint32{2}) {
		t.Fatalf("purged %v, want [2]", h.maps.purged)
	}
}

func TestModuloHash(t *testing.T) {
	h := newHarness("modulo")
	h.tick(t, 2)
	if !slices.Equal(h.last(), expected(maglev.Modulo(3, TableSize), []string{"l7-a", "l7-b", "l7-c"}, h.c.Nodes)) {
		t.Fatal("modulo table mismatch")
	}
}

func TestNoHealthyNodeFillsNoBackend(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 2)
	for k := range h.results {
		h.results[k] = Dead
	}
	h.tick(t, 2)
	for _, v := range h.last() {
		if v != NoBackend {
			t.Fatalf("slot holds %d, want NoBackend", v)
		}
	}
}

func TestAnnounceFollowsHealthyCount(t *testing.T) {
	h := newHarness("maglev")
	for k := range h.results {
		h.results[k] = Dead
	}
	h.tick(t, 1)
	for k := range h.results {
		h.results[k] = Up
	}
	h.tick(t, 4)
	if !slices.Equal(h.ann, []bool{false, true}) {
		t.Fatalf("announce calls %v, want [false true]", h.ann)
	}
}

func TestTableWrittenOnlyOnChange(t *testing.T) {
	h := newHarness("maglev")
	h.tick(t, 7)
	if len(h.maps.tables) != 2 {
		t.Fatalf("table written %d times, want 2 (initial empty, then healthy)", len(h.maps.tables))
	}
}

func TestMetrics(t *testing.T) {
	h := newHarness("maglev")
	h.c.Stats = func() (Stats, error) {
		var s Stats
		s.Backends[1] = Counter{Packets: 7, Bytes: 700}
		s.Hits = 3
		return s, nil
	}
	h.tick(t, 2)
	var b bytes.Buffer
	h.c.Metrics(&b)
	for _, want := range []string{
		`edge_l4_backend_up{backend="l7-a"} 1`,
		`edge_l4_table_version 2`,
		`edge_l4_backend_bytes_total{backend="l7-a"} 700`,
		`edge_l4_flow_hits_total 3`,
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, b.String())
		}
	}
}

func TestParseARP(t *testing.T) {
	const arp = `IP address       HW type     Flags       HW address            Mask     Device
10.1.0.22        0x1         0x0         00:00:00:00:00:00     *        eth0
10.1.0.21        0x1         0x2         02:42:0a:01:00:15     *        eth0
10.1.0.2         0x1         0x2         02:42:0a:01:00:02     *        eth0
`
	m, ok := parseARP(strings.NewReader(arp), netip.MustParseAddr("10.1.0.21"))
	if !ok || m.String() != "02:42:0a:01:00:15" {
		t.Fatalf("got %v %v", m, ok)
	}
	if _, ok := parseARP(strings.NewReader(arp), netip.MustParseAddr("10.1.0.22")); ok {
		t.Fatal("incomplete entry returned")
	}
}

func TestCheckHTTP(t *testing.T) {
	check := CheckHTTP(500 * time.Millisecond)
	node := func(status int) Node {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				w.WriteHeader(404)
				return
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(s.Close)
		ap := netip.MustParseAddrPort(strings.TrimPrefix(s.URL, "http://"))
		return Node{Name: "x", IP: ap.Addr(), AdminPort: int(ap.Port())}
	}
	for status, want := range map[int]Result{200: Up, 503: Draining, 500: Draining} {
		if got := check(context.Background(), node(status)); got != want {
			t.Errorf("status %d: %v, want %v", status, got, want)
		}
	}
	closed := node(200)
	closed.AdminPort = 1
	if got := check(context.Background(), closed); got != Dead {
		t.Errorf("closed port: %v, want Dead", got)
	}
}

// A recreated L7 container comes back with a new MAC while the L4's ARP cache
// may still hold the old one; the controller must follow the change.
func TestMACChangeRewritesBackend(t *testing.T) {
	h := newHarness("maglev")
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	h.c.Resolve = func(netip.Addr) (net.HardwareAddr, error) { return mac, nil }
	h.tick(t, 2)
	mac = net.HardwareAddr{2, 0, 0, 0, 0, 9}
	h.tick(t, 1)
	if h.maps.macs[1] != mac.String() {
		t.Fatalf("backend 1 still has MAC %s", h.maps.macs[1])
	}
	writes := len(h.maps.log)
	h.tick(t, 3)
	if len(h.maps.log) != writes {
		t.Fatalf("backends rewritten without a change: %v", h.maps.log[writes:])
	}
}
