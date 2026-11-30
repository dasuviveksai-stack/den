package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
)

const (
	relayRealm        = "den"
	credentialLife    = 10 * time.Minute
	maxCredentials    = 128 // per call leg
	maxRelaySockets   = 40  // per call leg
	maxRelayTCP       = 64
	relayTCPIdleLimit = 2 * time.Minute
)

var errRelayDenied = errors.New("relay request denied")

// turnAccess is what a browser needs to use the relay.
type turnAccess struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username"`
	Credential string   `json:"credential"`
}

type credential struct {
	leg           string
	key           []byte
	allocateUntil time.Time
}

// A leg is one person's stay in one call. Leaving and rejoining makes a new leg.
type relayLeg struct {
	room      string
	usernames []string
	sockets   map[*relaySocket]struct{}
}

// relay carries encrypted call traffic between people in the same room.
type relay struct {
	ip     net.IP
	port   int
	now    func() time.Time
	server *turn.Server

	mu          sync.RWMutex
	credentials map[string]credential
	legs        map[string]*relayLeg
	ports       map[int]string // relay port -> room
}

func newRelay(ip net.IP, port int) *relay {
	return &relay{
		ip:          ip,
		port:        port,
		now:         time.Now,
		credentials: map[string]credential{},
		legs:        map[string]*relayLeg{},
		ports:       map[int]string{},
	}
}

func startRelay(ip net.IP, port int) (*relay, error) {
	r := newRelay(ip, port)
	addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))

	udp, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return nil, err
	}
	tcp, err := net.Listen("tcp4", addr)
	if err != nil {
		_ = udp.Close()
		return nil, err
	}

	r.server, err = turn.NewServer(turn.ServerConfig{
		Realm:       relayRealm,
		AuthHandler: r.authenticate,
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn: udp, RelayAddressGenerator: r, PermissionHandler: r.permit,
		}},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener:              &limitedListener{Listener: tcp, slots: make(chan struct{}, maxRelayTCP)},
			RelayAddressGenerator: r, PermissionHandler: r.permit,
		}},
		// Pion's log messages contain addresses and usernames.
		LoggerFactory: &logging.DefaultLoggerFactory{
			Writer:          io.Discard,
			DefaultLogLevel: logging.LogLevelDisabled,
			ScopeLevels:     map[string]logging.LogLevel{},
		},
	})
	if err != nil {
		_ = udp.Close()
		_ = tcp.Close()
		return nil, err
	}
	return r, nil
}

func (r *relay) close() {
	if r.server != nil {
		_ = r.server.Close()
	}
}

// grant gives a leg fresh credentials. Earlier ones keep existing connections
// alive, but can't open new ones after they expire.
func (r *relay) grant(legID, room string) turnAccess {
	username, password := randomToken(), randomToken()
	r.mu.Lock()
	defer r.mu.Unlock()

	leg := r.legs[legID]
	if leg == nil {
		leg = &relayLeg{room: room, sockets: map[*relaySocket]struct{}{}}
		r.legs[legID] = leg
	}
	if len(leg.usernames) >= maxCredentials {
		delete(r.credentials, leg.usernames[0])
		leg.usernames = leg.usernames[1:]
	}
	leg.usernames = append(leg.usernames, username)
	r.credentials[username] = credential{
		leg:           legID,
		key:           turn.GenerateAuthKey(username, relayRealm, password),
		allocateUntil: r.now().Add(credentialLife),
	}

	base := fmt.Sprintf("turn:%s:%d?transport=", r.ip, r.port)
	return turnAccess{URLs: []string{base + "udp", base + "tcp"}, Username: username, Credential: password}
}

// revoke cuts a leg off right away. Closing a relay socket makes Pion delete
// its allocation.
func (r *relay) revoke(legID string) {
	r.mu.Lock()
	leg := r.legs[legID]
	if leg == nil {
		r.mu.Unlock()
		return
	}
	delete(r.legs, legID)
	for _, username := range leg.usernames {
		delete(r.credentials, username)
	}
	sockets := make([]*relaySocket, 0, len(leg.sockets))
	for s := range leg.sockets {
		delete(r.ports, s.port)
		sockets = append(sockets, s)
	}
	r.mu.Unlock()

	for _, s := range sockets {
		_ = s.Close()
	}
}

func (r *relay) authenticate(req *turn.RequestAttributes) (string, []byte, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.credentials[req.Username]
	if !ok || req.Realm != relayRealm || r.legs[c.leg] == nil {
		return "", nil, false
	}
	if req.Method == stun.MethodAllocate && !r.now().Before(c.allocateUntil) {
		return "", nil, false
	}
	return c.leg, c.key, true
}

func (r *relay) permit(_ net.Addr, peer net.IP) bool { return peer.Equal(r.ip) }

// Validate, AllocatePacketConn, AllocateListener and AllocateConn implement
// turn.RelayAddressGenerator.
func (r *relay) Validate() error { return nil }

func (r *relay) AllocatePacketConn(conf turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	if conf.Network != "udp4" {
		return nil, nil, errRelayDenied
	}
	// Ignore any requested port: the system picks a free one.
	conn, err := net.ListenPacket("udp4", net.JoinHostPort(r.ip.String(), "0"))
	if err != nil {
		return nil, nil, err
	}
	addr := conn.LocalAddr().(*net.UDPAddr)

	r.mu.Lock()
	defer r.mu.Unlock()
	// Check again here, because the leg may have been revoked since sign-in.
	leg := r.legs[conf.UserID]
	if leg == nil || len(leg.sockets) >= maxRelaySockets {
		_ = conn.Close()
		return nil, nil, errRelayDenied
	}
	s := &relaySocket{PacketConn: conn, relay: r, legID: conf.UserID, room: leg.room, port: addr.Port}
	leg.sockets[s] = struct{}{}
	r.ports[s.port] = s.room
	return s, addr, nil
}

func (r *relay) AllocateListener(turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errRelayDenied
}

func (r *relay) AllocateConn(turn.AllocateConnConfig) (net.Conn, error) {
	return nil, errRelayDenied
}

// relaySocket only exchanges packets with other relay sockets in its room.
// TURN permissions cover a whole IP address, so without this port check
// someone could use the relay to reach other programs on this Mac.
type relaySocket struct {
	net.PacketConn
	relay *relay
	legID string
	room  string
	port  int
	once  sync.Once
	err   error
}

func (s *relaySocket) allowed(addr net.Addr) bool {
	udp, ok := addr.(*net.UDPAddr)
	if !ok || !udp.IP.Equal(s.relay.ip) {
		return false
	}
	s.relay.mu.RLock()
	defer s.relay.mu.RUnlock()
	// Also check our own port, so a revoked socket stops right away.
	return s.relay.ports[udp.Port] == s.room && s.relay.ports[s.port] == s.room
}

func (s *relaySocket) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := s.PacketConn.ReadFrom(p)
		if err != nil || s.allowed(addr) {
			return n, addr, err
		}
	}
}

func (s *relaySocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	if !s.allowed(addr) {
		return len(p), nil // drop it, as a firewall would
	}
	return s.PacketConn.WriteTo(p, addr)
}

func (s *relaySocket) Close() error {
	s.once.Do(func() {
		s.relay.mu.Lock()
		if leg := s.relay.legs[s.legID]; leg != nil {
			if _, ok := leg.sockets[s]; ok {
				delete(leg.sockets, s)
				delete(s.relay.ports, s.port)
			}
		}
		s.relay.mu.Unlock()
		// Forget the port before closing it, since the system can reuse it
		// as soon as it's closed.
		s.err = s.PacketConn.Close()
	})
	return s.err
}

// limitedListener caps TCP connections and closes idle ones, including those
// that never sign in.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{Conn: conn, release: func() { <-l.slots }}, nil
		default:
			_ = conn.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(relayTCPIdleLimit)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *limitedConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// randomToken returns 128 random bits. crypto/rand.Read never returns an error.
func randomToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
