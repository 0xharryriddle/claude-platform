package l4

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"testing"
)

const (
	actDrop = 1
	actPass = 2
	actTX   = 3
)

var (
	vip     = netip.MustParseAddrPort("10.100.0.1:443")
	client  = netip.MustParseAddrPort("10.0.0.10:40000")
	ownIP   = netip.MustParseAddr("10.1.0.11")
	ownMAC  = net.HardwareAddr{2, 0, 0, 0, 0, 0x11}
	l7IP    = []netip.Addr{netip.MustParseAddr("10.1.0.21"), netip.MustParseAddr("10.1.0.22")}
	l7MAC   = []net.HardwareAddr{{2, 0, 0, 0, 0, 0x21}, {2, 0, 0, 0, 0, 0x22}}
	srcMAC  = net.HardwareAddr{2, 0, 0, 0, 0, 0x02}
	tcpSYN  = byte(0x02)
	tcpACK  = byte(0x10)
	ipProto = map[string]byte{"tcp": 6, "udp": 17}
)

// frame builds Ethernet + IPv4 (no options) + a 20-byte TCP or 8-byte UDP header.
func frame(proto string, src, dst netip.AddrPort, flags byte, fragMF bool) []byte {
	l4len := 20
	if proto == "udp" {
		l4len = 8
	}
	b := make([]byte, 14+20+l4len)
	copy(b[0:6], ownMAC)
	copy(b[6:12], srcMAC)
	binary.BigEndian.PutUint16(b[12:], 0x0800)
	ip := b[14:]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:], uint16(20+l4len))
	if fragMF {
		binary.BigEndian.PutUint16(ip[6:], 0x2000)
	} else {
		binary.BigEndian.PutUint16(ip[6:], 0x4000) // DF
	}
	ip[8] = 64
	ip[9] = ipProto[proto]
	s, d := src.Addr().As4(), dst.Addr().As4()
	copy(ip[12:], s[:])
	copy(ip[16:], d[:])
	l := ip[20:]
	binary.BigEndian.PutUint16(l[0:], src.Port())
	binary.BigEndian.PutUint16(l[2:], dst.Port())
	if proto == "tcp" {
		l[12] = 5 << 4
		l[13] = flags
	}
	return b
}

func checksum(h []byte) uint16 {
	var s uint32
	for i := 0; i < len(h); i += 2 {
		s += uint32(binary.BigEndian.Uint16(h[i:]))
	}
	for s > 0xffff {
		s = s&0xffff + s>>16
	}
	return ^uint16(s)
}

func setup(t *testing.T, lru bool, table uint32) *Dataplane {
	t.Helper()
	if os.Getenv("EDGE_DOCKER_TESTS") == "" {
		t.Skip("needs EDGE_DOCKER_TESTS=1 (privileged container: lab/scripts/test-priv.sh)")
	}
	d, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	must(t, d.SetConfig(Config{VIP: vip, OwnIP: ownIP, OwnMAC: ownMAC, LRU: lru}))
	for i := range l7IP {
		must(t, d.SetBackend(uint32(i), Backend{IP: l7IP[i], MAC: l7MAC[i]}))
	}
	must(t, d.SetTable(fill(table)))
	return d
}

func fill(v uint32) []uint32 {
	t := make([]uint32, TableSize)
	for i := range t {
		t[i] = v
	}
	return t
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, d *Dataplane, f []byte) (uint32, []byte) {
	t.Helper()
	act, out, err := d.Run(f)
	if err != nil {
		t.Fatal(err)
	}
	return act, out
}

// backendOf returns the index of the L7 the encapsulated frame is sent to.
func backendOf(t *testing.T, out []byte) int {
	t.Helper()
	dst, _ := netip.AddrFromSlice(out[14+16 : 14+20])
	for i, ip := range l7IP {
		if ip == dst {
			return i
		}
	}
	t.Fatalf("outer destination %v is no backend", dst)
	return -1
}

func TestEncapsulatesVIPTraffic(t *testing.T) {
	d := setup(t, true, 0)
	in := frame("tcp", client, vip, tcpSYN, false)
	act, out := run(t, d, in)
	if act != actTX {
		t.Fatalf("action %d, want XDP_TX", act)
	}
	if len(out) != len(in)+20 {
		t.Fatalf("out %d bytes, want %d", len(out), len(in)+20)
	}
	if net.HardwareAddr(out[0:6]).String() != l7MAC[0].String() || net.HardwareAddr(out[6:12]).String() != ownMAC.String() {
		t.Errorf("ethernet dst %v src %v", net.HardwareAddr(out[0:6]), net.HardwareAddr(out[6:12]))
	}
	if binary.BigEndian.Uint16(out[12:]) != 0x0800 {
		t.Error("ethertype not IPv4")
	}
	o := out[14:34]
	src, _ := netip.AddrFromSlice(o[12:16])
	dst, _ := netip.AddrFromSlice(o[16:20])
	switch {
	case o[0] != 0x45:
		t.Errorf("version/ihl %#x", o[0])
	case o[9] != 4:
		t.Errorf("protocol %d, want 4 (IP-in-IP)", o[9])
	case o[8] != 64:
		t.Errorf("ttl %d", o[8])
	case src != ownIP || dst != l7IP[0]:
		t.Errorf("outer %v -> %v", src, dst)
	case int(binary.BigEndian.Uint16(o[2:])) != len(in)-14+20:
		t.Errorf("total length %d", binary.BigEndian.Uint16(o[2:]))
	case binary.BigEndian.Uint16(o[6:])&0x4000 == 0:
		t.Error("DF not copied")
	case checksum(o) != 0:
		t.Error("bad outer checksum")
	}
	if string(out[34:]) != string(in[14:]) {
		t.Error("inner packet changed")
	}
}

func TestPassesOtherTraffic(t *testing.T) {
	d := setup(t, true, 0)
	other := netip.MustParseAddrPort("10.1.0.99:443")
	for name, f := range map[string][]byte{
		"port 80":  frame("tcp", client, netip.AddrPortFrom(vip.Addr(), 80), tcpSYN, false),
		"other ip": frame("tcp", client, other, tcpSYN, false),
		"udp":      frame("udp", client, vip, 0, false),
		"fragment": frame("tcp", client, vip, tcpSYN, true),
	} {
		if act, _ := run(t, d, f); act != actPass {
			t.Errorf("%s: action %d, want XDP_PASS", name, act)
		}
	}
	s, err := d.Stats()
	must(t, err)
	if s.Passes != 4 {
		t.Errorf("passes %d, want 4", s.Passes)
	}
}

func TestFlowHitSurvivesTableChange(t *testing.T) {
	d := setup(t, true, 0)
	_, out := run(t, d, frame("tcp", client, vip, tcpSYN, false))
	must(t, d.SetTable(fill(1)))
	_, out2 := run(t, d, frame("tcp", client, vip, tcpACK, false))
	if backendOf(t, out) != 0 || backendOf(t, out2) != 0 {
		t.Fatalf("flow moved: %d then %d", backendOf(t, out), backendOf(t, out2))
	}
	s, _ := d.Stats()
	if s.Hits != 1 || s.Misses != 1 {
		t.Errorf("hits %d misses %d, want 1 and 1", s.Hits, s.Misses)
	}
}

func TestLRUOffRehashes(t *testing.T) {
	d := setup(t, false, 0)
	run(t, d, frame("tcp", client, vip, tcpSYN, false))
	must(t, d.SetTable(fill(1)))
	if _, out := run(t, d, frame("tcp", client, vip, tcpACK, false)); backendOf(t, out) != 1 {
		t.Fatal("with the LRU off the flow should follow the new table")
	}
}

func TestNoBackendDrops(t *testing.T) {
	d := setup(t, true, NoBackend)
	if act, _ := run(t, d, frame("tcp", client, vip, tcpSYN, false)); act != actDrop {
		t.Fatalf("action %d, want XDP_DROP", act)
	}
	if s, _ := d.Stats(); s.Drops != 1 {
		t.Errorf("drops %d, want 1", s.Drops)
	}
}

func TestPurgeFlows(t *testing.T) {
	d := setup(t, true, 0)
	c2 := netip.AddrPortFrom(client.Addr(), 40001)
	run(t, d, frame("tcp", client, vip, tcpSYN, false))
	run(t, d, frame("tcp", c2, vip, tcpSYN, false))
	must(t, d.SetTable(fill(1)))
	c3 := netip.AddrPortFrom(client.Addr(), 40002)
	run(t, d, frame("tcp", c3, vip, tcpSYN, false))
	n, err := d.PurgeFlows(0)
	must(t, err)
	if n != 2 {
		t.Fatalf("purged %d, want 2", n)
	}
	before, _ := d.Stats()
	run(t, d, frame("tcp", c3, vip, tcpACK, false))
	after, _ := d.Stats()
	if after.Hits != before.Hits+1 {
		t.Error("the flow on backend 1 should still hit")
	}
}

func TestStatsCountBytes(t *testing.T) {
	d := setup(t, true, 0)
	f := frame("tcp", client, vip, tcpSYN, false)
	for range 3 {
		run(t, d, f)
	}
	s, _ := d.Stats()
	if s.Backends[0].Packets != 3 || s.Backends[0].Bytes != uint64(3*len(f)) {
		t.Errorf("backend 0: %+v, want 3 packets, %d bytes", s.Backends[0], 3*len(f))
	}
}
