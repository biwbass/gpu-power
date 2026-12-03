package wol

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"
)

func TestPacket(t *testing.T) {
	mac, _ := net.ParseMAC("00:11:22:33:44:55")
	p := Packet(mac)
	if len(p) != 102 {
		t.Fatalf("len = %d, want 102", len(p))
	}
	if !bytes.Equal(p[:6], bytes.Repeat([]byte{0xFF}, 6)) {
		t.Errorf("header = % x", p[:6])
	}
	for i := 0; i < 16; i++ {
		if !bytes.Equal(p[6+6*i:12+6*i], mac) {
			t.Fatalf("repeat %d = % x", i, p[6+6*i:12+6*i])
		}
	}
}

func TestNewValidates(t *testing.T) {
	for _, bad := range []string{"", "not-a-mac", "00:11:22:33:44:55:66:77"} {
		if _, err := New(bad, ""); err == nil {
			t.Errorf("New(%q) succeeded", bad)
		}
	}
	s, err := New("00-11-22-33-44-55", "")
	if err != nil || s.addr != DefaultAddress {
		t.Fatalf("New = %+v, %v", s, err)
	}
}

func TestWakeSends(t *testing.T) {
	ln, err := net.ListenPacket("udp4", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s, err := New("00:11:22:33:44:55", ln.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 200)
	_ = ln.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := ln.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], Packet(s.mac)) {
		t.Errorf("received % x", buf[:n])
	}
}
