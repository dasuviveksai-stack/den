package main

import (
	"net"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
)

var loopback = net.IPv4(127, 0, 0, 1)

// testRelay starts a relay on any free port.
func testRelay(t *testing.T) *relay {
	t.Helper()
	for range 10 {
		probe, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := probe.LocalAddr().(*net.UDPAddr).Port
		_ = probe.Close()
		if r, err := startRelay(loopback, port); err == nil {
			t.Cleanup(r.close)
			return r
		}
	}
	t.Fatal("couldn't find a free port")
	return nil
}

func socket(t *testing.T, r *relay, leg string) net.PacketConn {
	t.Helper()
	s, _, err := r.AllocatePacketConn(turn.AllocateListenerConfig{Network: "udp4", UserID: leg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func receives(t *testing.T, c net.PacketConn) bool {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, _, err := c.ReadFrom(make([]byte, 100))
	return err == nil
}

func TestCredentials(t *testing.T) {
	r := newRelay(loopback, 3478)
	now := time.Now()
	r.now = func() time.Time { return now }
	access := r.grant("leg", "room")

	signIn := func(method stun.Method, username string) bool {
		_, _, ok := r.authenticate(&turn.RequestAttributes{Username: username, Realm: relayRealm, Method: method})
		return ok
	}
	if !signIn(stun.MethodAllocate, access.Username) || signIn(stun.MethodAllocate, "unknown") {
		t.Fatal("wrong sign-in result")
	}
	now = now.Add(credentialLife)
	if signIn(stun.MethodAllocate, access.Username) {
		t.Fatal("expired credentials opened a new connection")
	}
	if !signIn(stun.MethodRefresh, access.Username) {
		t.Fatal("expired credentials dropped a current call")
	}
	r.revoke("leg")
	if signIn(stun.MethodRefresh, access.Username) {
		t.Fatal("revoked credentials still work")
	}
}

func TestRelayOnlyReachesSocketsInTheSameRoom(t *testing.T) {
	r := newRelay(loopback, 3478)
	r.grant("a", "one")
	r.grant("b", "one")
	r.grant("c", "two")
	a, b, c := socket(t, r, "a"), socket(t, r, "b"), socket(t, r, "c")
	service, err := net.ListenPacket("udp4", "127.0.0.1:0") // another program on this Mac
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Close() }()

	send := func(from, to net.PacketConn) {
		t.Helper()
		if _, err := from.WriteTo([]byte("x"), to.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	send(a, b)
	if !receives(t, b) {
		t.Fatal("people in the same room can't connect")
	}
	send(a, c)
	if receives(t, c) {
		t.Fatal("traffic reached another room")
	}
	send(a, service)
	if receives(t, service) {
		t.Fatal("traffic reached another program")
	}
	send(service, a)
	if receives(t, a) {
		t.Fatal("another program reached a relay socket")
	}
	if r.permit(nil, net.IPv4(192, 168, 1, 1)) || !r.permit(nil, loopback) {
		t.Fatal("wrong IP address allowed")
	}
}

func TestRevokeClosesSockets(t *testing.T) {
	r := newRelay(loopback, 3478)
	r.grant("a", "one")
	a := socket(t, r, "a")
	r.revoke("a")
	if _, _, err := a.ReadFrom(make([]byte, 10)); err == nil {
		t.Fatal("the socket is still open")
	}
	if len(r.ports) != 0 || len(r.legs) != 0 || len(r.credentials) != 0 {
		t.Fatal("the relay still has data for the revoked leg")
	}
	if _, _, err := r.AllocatePacketConn(turn.AllocateListenerConfig{Network: "udp4", UserID: "a"}); err == nil {
		t.Fatal("a revoked leg opened a socket")
	}
}

func TestSocketLimitAndNoTCPRelays(t *testing.T) {
	r := newRelay(loopback, 3478)
	r.grant("a", "one")
	for range maxRelaySockets {
		socket(t, r, "a")
	}
	if _, _, err := r.AllocatePacketConn(turn.AllocateListenerConfig{Network: "udp4", UserID: "a"}); err == nil {
		t.Fatal("went over the socket limit")
	}
	if _, _, err := r.AllocateListener(turn.AllocateListenerConfig{}); err == nil {
		t.Fatal("allowed a TCP relay")
	}
	if _, err := r.AllocateConn(turn.AllocateConnConfig{}); err == nil {
		t.Fatal("allowed an outgoing TCP connection")
	}
}

// This uses a real TURN client, over both UDP and TCP.
func TestRevokeEndsALiveAllocation(t *testing.T) {
	for _, network := range []string{"udp", "tcp"} {
		t.Run(network, func(t *testing.T) {
			r := testRelay(t)
			access := r.grant("a", "one")
			addr := (&net.UDPAddr{IP: loopback, Port: r.port}).String()

			var conn net.PacketConn
			if network == "udp" {
				udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				conn = udp
			} else {
				tcp, err := net.Dial("tcp4", addr)
				if err != nil {
					t.Fatal(err)
				}
				conn = turn.NewSTUNConn(tcp)
			}
			defer func() { _ = conn.Close() }()

			client, err := turn.NewClient(&turn.ClientConfig{
				STUNServerAddr: addr, TURNServerAddr: addr, Conn: conn,
				Username: access.Username, Password: access.Credential, Realm: relayRealm,
				LoggerFactory: logging.NewDefaultLoggerFactory(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := client.Listen(); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Allocate(); err != nil {
				t.Fatal(err)
			}
			if n := r.server.AllocationCount(); n != 1 {
				t.Fatalf("there are %d allocations, want 1", n)
			}

			r.revoke("a")
			deadline := time.Now().Add(2 * time.Second)
			for r.server.AllocationCount() != 0 {
				if time.Now().After(deadline) {
					t.Fatal("the allocation is still open")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
