// Package wol sends Wake-on-LAN magic packets.
//
// gpu-power runs with the host network on a Pi, so a packet sent to the
// limited broadcast address leaves through the Pi's LAN interface and reaches
// the Proxmox host's NIC on the same segment. From the pod network it would
// stay inside the overlay.
package wol

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

// DefaultAddress is the limited broadcast address on the discard port. It
// names no network, so nothing about the LAN goes into configuration.
const DefaultAddress = "255.255.255.255:9"

// Sender sends magic packets for one MAC address.
type Sender struct {
	mac  net.HardwareAddr
	addr string
}

// New returns a Sender for mac (any form net.ParseMAC accepts) to addr,
// host:port. An empty addr means DefaultAddress.
func New(mac, addr string) (*Sender, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return nil, fmt.Errorf("Wake-on-LAN MAC: %w", err)
	}
	if len(hw) != 6 {
		return nil, fmt.Errorf("Wake-on-LAN MAC must be 6 bytes, got %d", len(hw))
	}
	if addr == "" {
		addr = DefaultAddress
	}
	return &Sender{mac: hw, addr: addr}, nil
}

// Packet is the magic packet: six 0xFF bytes, then the MAC sixteen times.
func Packet(mac net.HardwareAddr) []byte {
	p := make([]byte, 0, 6+16*len(mac))
	for i := 0; i < 6; i++ {
		p = append(p, 0xFF)
	}
	for i := 0; i < 16; i++ {
		p = append(p, mac...)
	}
	return p
}

// Wake sends one magic packet. Delivery is not confirmed; the caller resends
// until the host answers.
func (s *Sender) Wake(ctx context.Context) error {
	dst, err := net.ResolveUDPAddr("udp4", s.addr)
	if err != nil {
		return fmt.Errorf("Wake-on-LAN address: %w", err)
	}
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := lc.ListenPacket(ctx, "udp4", ":0")
	if err != nil {
		return fmt.Errorf("Wake-on-LAN socket: %w", err)
	}
	defer conn.Close()
	if _, err := conn.WriteTo(Packet(s.mac), dst); err != nil {
		return fmt.Errorf("send Wake-on-LAN packet: %w", err)
	}
	return nil
}
