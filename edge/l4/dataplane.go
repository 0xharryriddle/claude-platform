// Package l4 is the Edge Layer's L4 load balancer: an XDP data plane
// (xdp.c) and the control plane that keeps its maps up to date.
package l4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
)

// Sizes and sentinels shared with xdp.c.
const (
	TableSize   = 65537
	MaxBackends = 64
	NoBackend   = uint32(0xFFFFFFFF)

	statHits   = MaxBackends + 0
	statMisses = MaxBackends + 1
	statPasses = MaxBackends + 2
	statDrops  = MaxBackends + 3
)

// Backend is an L7 node as the data plane sees it.
type Backend struct {
	IP  netip.Addr
	MAC net.HardwareAddr
}

// Config is the data plane's own identity and behaviour.
type Config struct {
	VIP    netip.AddrPort
	OwnIP  netip.Addr
	OwnMAC net.HardwareAddr
	LRU    bool
}

// Counter counts packets and bytes.
type Counter struct{ Packets, Bytes uint64 }

// Stats is the data plane's counters summed over CPUs.
type Stats struct {
	Backends                    [MaxBackends]Counter
	Hits, Misses, Passes, Drops uint64
}

// Dataplane holds the loaded XDP program and its maps.
type Dataplane struct {
	objs xdpObjects
	link link.Link
}

// Load loads the XDP program and its maps into the kernel.
func Load() (*Dataplane, error) {
	d := &Dataplane{}
	if err := loadXdpObjects(&d.objs, nil); err != nil {
		return nil, fmt.Errorf("load xdp objects: %w", err)
	}
	return d, nil
}

// Attach attaches the program to iface, in generic (skb) mode when generic is set.
func (d *Dataplane) Attach(iface string, generic bool) error {
	ifc, err := net.InterfaceByName(iface)
	if err != nil {
		return err
	}
	flags := link.XDPDriverMode
	if generic {
		flags = link.XDPGenericMode
	}
	l, err := link.AttachXDP(link.XDPOptions{Program: d.objs.Balance, Interface: ifc.Index, Flags: flags})
	if err != nil {
		return fmt.Errorf("attach xdp to %s: %w", iface, err)
	}
	d.link = l
	return nil
}

// be32 returns the uint32 whose in-memory bytes are b in network order,
// which is how xdp.c stores __be32 fields.
func be32(a netip.Addr) uint32 { b := a.As4(); return binary.NativeEndian.Uint32(b[:]) }

func mac6(m net.HardwareAddr) (out [6]uint8, err error) {
	if len(m) != 6 {
		return out, fmt.Errorf("mac %v is not 6 bytes", m)
	}
	copy(out[:], m)
	return out, nil
}

// SetConfig writes the VIP, own address and LRU switch.
func (d *Dataplane) SetConfig(c Config) error {
	m, err := mac6(c.OwnMAC)
	if err != nil {
		return err
	}
	var port [2]byte
	binary.BigEndian.PutUint16(port[:], c.VIP.Port())
	v := xdpLbConfig{Vip: be32(c.VIP.Addr()), Port: binary.NativeEndian.Uint16(port[:]), OwnMac: m, OwnIp: be32(c.OwnIP)}
	if c.LRU {
		v.Lru = 1
	}
	return d.objs.Config.Put(uint32(0), v)
}

// SetBackend writes the L7 node at a stable index.
func (d *Dataplane) SetBackend(idx uint32, b Backend) error {
	if idx >= MaxBackends {
		return fmt.Errorf("backend index %d out of range", idx)
	}
	m, err := mac6(b.MAC)
	if err != nil {
		return err
	}
	return d.objs.Backends.Put(idx, xdpBackend{Ip: be32(b.IP), Mac: m})
}

// SetTable replaces the Maglev table (TableSize backend indices or NoBackend).
func (d *Dataplane) SetTable(t []uint32) error {
	if len(t) != TableSize {
		return fmt.Errorf("table has %d slots, want %d", len(t), TableSize)
	}
	keys := make([]uint32, TableSize)
	for i := range keys {
		keys[i] = uint32(i)
	}
	_, err := d.objs.Maglev.BatchUpdate(keys, t, nil)
	return err
}

// PurgeFlows deletes the flow-table entries pointing at backend idx.
func (d *Dataplane) PurgeFlows(idx uint32) (int, error) {
	var (
		k    xdpFlowKey
		v    uint32
		dead []xdpFlowKey
	)
	it := d.objs.Flows.Iterate()
	for it.Next(&k, &v) {
		if v == idx {
			dead = append(dead, k)
		}
	}
	if err := it.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, k := range dead {
		if err := d.objs.Flows.Delete(k); err == nil {
			n++
		} else if !errors.Is(err, ebpf.ErrKeyNotExist) {
			return n, err
		}
	}
	return n, nil
}

// Stats sums the per-CPU counters.
func (d *Dataplane) Stats() (Stats, error) {
	var s Stats
	sum := func(i uint32) (Counter, error) {
		var per []xdpCounter
		if err := d.objs.Stats.Lookup(i, &per); err != nil {
			return Counter{}, err
		}
		var c Counter
		for _, p := range per {
			c.Packets += p.Packets
			c.Bytes += p.Bytes
		}
		return c, nil
	}
	for i := range uint32(MaxBackends) {
		c, err := sum(i)
		if err != nil {
			return s, err
		}
		s.Backends[i] = c
	}
	for i, dst := range map[uint32]*uint64{statHits: &s.Hits, statMisses: &s.Misses, statPasses: &s.Passes, statDrops: &s.Drops} {
		c, err := sum(i)
		if err != nil {
			return s, err
		}
		*dst = c.Packets
	}
	return s, nil
}

// Run runs the program once on frame (BPF_PROG_TEST_RUN) and returns the
// XDP action and the resulting frame.
func (d *Dataplane) Run(frame []byte) (uint32, []byte, error) {
	out := make([]byte, len(frame)+256)
	opts := ebpf.RunOptions{Data: frame, DataOut: out}
	act, err := d.objs.Balance.Run(&opts)
	return act, opts.DataOut, err
}

// Close detaches the program and releases the maps.
func (d *Dataplane) Close() error {
	if d.link != nil {
		d.link.Close()
	}
	return d.objs.Close()
}
