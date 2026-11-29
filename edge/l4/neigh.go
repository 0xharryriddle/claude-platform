package l4

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
)

// ResolveMAC returns ip's MAC from the kernel's ARP table, triggering an ARP
// request with one UDP datagram (to the discard port) when it is missing.
func ResolveMAC(ip netip.Addr) (net.HardwareAddr, error) {
	deadline := time.Now().Add(time.Second)
	for {
		f, err := os.Open("/proc/net/arp")
		if err != nil {
			return nil, err
		}
		m, ok := parseARP(f, ip)
		f.Close()
		if ok {
			return m, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no ARP entry for %v", ip)
		}
		if c, err := net.Dial("udp", netip.AddrPortFrom(ip, 9).String()); err == nil {
			c.Write([]byte{0})
			c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// parseARP finds a complete entry (flags 0x2) for ip in /proc/net/arp's format.
func parseARP(r io.Reader, ip netip.Addr) (net.HardwareAddr, bool) {
	s := bufio.NewScanner(r)
	s.Scan() // header
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) < 4 || f[0] != ip.String() || f[2] == "0x0" {
			continue
		}
		m, err := net.ParseMAC(f[3])
		return m, err == nil
	}
	return nil, false
}
