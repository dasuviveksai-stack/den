package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	maxClients     = 64
	maxRooms       = 5
	maxMembers     = 8
	maxCallers     = 4
	maxPending     = 5
	requestLife    = 2 * time.Minute
	roomLife       = 12 * time.Hour
	unjoinedLife   = 30 * time.Second
	outgoingQueue  = 256
	sweepFrequency = 5 * time.Second
)

// errProtocol means the browser sent something our page never sends.
var errProtocol = errors.New("protocol error")

type callRelay interface {
	grant(leg, room string) turnAccess
	revoke(leg string)
}

type client struct {
	id        string
	out       chan []byte
	cancel    func()
	connected time.Time
	limit     bucket

	// hub.mu protects everything below.
	closed    bool
	room      *room // set for members and people waiting
	member    bool
	found     string // room ID from the last successful "find"
	challenge string
	asked     time.Time
	leg       string // set while in the call
}

type room struct {
	id      string
	host    *client
	hostPub string
	hostTag string
	members []*client // the host is always first
	pending map[string]*client
	opened  time.Time
	knocks  bucket

	// epoch goes up whenever someone joins or leaves. Messages wait until the
	// host has sent everyone a key for the current epoch.
	epoch int
	ready bool
}

type hub struct {
	relay callRelay
	now   func() time.Time

	mu       sync.Mutex
	stopped  bool
	clients  map[*client]struct{}
	rooms    map[string]*room
	arrivals bucket
}

func newHub(r callRelay) *hub {
	return &hub{
		relay:    r,
		now:      time.Now,
		clients:  map[*client]struct{}{},
		rooms:    map[string]*room{},
		arrivals: newBucket(30, 5),
	}
}

type object = map[string]any

// send never blocks. Anyone too slow to keep up is disconnected, so they
// can't hold up the rest of the room.
func (c *client) send(msg object) {
	if c.closed {
		return
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case c.out <- data:
	default:
		c.closed = true
		c.cancel()
	}
}

// finish sends one last message, then closes the connection.
func (c *client) finish(reason string) {
	c.send(object{"type": "closed", "reason": reason})
	if !c.closed {
		c.closed = true
		close(c.out)
	}
}

func (h *hub) connect(c *client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || len(h.clients) >= maxClients || !h.arrivals.allow(h.now()) {
		return false
	}
	c.connected = h.now()
	h.clients[c] = struct{}{}
	return true
}

func (h *hub) drop(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, c)
	c.closed = true
	h.leave(c)
}

// leave takes a client out of its room, whether it's a member or waiting.
func (h *hub) leave(c *client) {
	r := c.room
	if r == nil {
		return
	}
	if c == r.host {
		h.closeRoom(r, "host-left")
		return
	}
	if !c.member {
		h.forgetRequest(c)
		return
	}
	c.room, c.member = nil, false
	r.members = slices.DeleteFunc(r.members, func(m *client) bool { return m == c })
	h.leaveCall(r, c)
	h.membersChanged(r)
}

func (h *hub) forgetRequest(c *client) {
	r := c.room
	delete(r.pending, c.id)
	c.room = nil
	r.host.send(object{"type": "request-gone", "id": c.id})
}

func (h *hub) closeRoom(r *room, reason string) {
	delete(h.rooms, r.id)
	everyone := slices.Clone(r.members)
	for _, c := range r.pending {
		everyone = append(everyone, c)
	}
	for _, c := range everyone {
		if c.leg != "" {
			h.relay.revoke(c.leg)
		}
		c.room, c.member, c.leg = nil, false, ""
		c.finish(reason)
	}
	r.members, r.pending = nil, nil
}

func (h *hub) membersChanged(r *room) {
	r.epoch++
	r.ready = false
	ids := make([]string, len(r.members))
	for i, m := range r.members {
		ids[i] = m.id
	}
	r.broadcast(object{"type": "roster", "epoch": r.epoch, "members": ids}, nil)
}

func (r *room) broadcast(msg object, except *client) {
	for _, m := range r.members {
		if m != except {
			m.send(msg)
		}
	}
}

func (r *room) memberByID(id string) *client {
	for _, m := range r.members {
		if m.id == id {
			return m
		}
	}
	return nil
}

func (r *room) callers() []*client {
	var in []*client
	for _, m := range r.members {
		if m.leg != "" {
			in = append(in, m)
		}
	}
	return in
}

func (h *hub) announceCall(r *room) {
	legs := []object{}
	for _, m := range r.callers() {
		legs = append(legs, object{"id": m.id, "leg": m.leg})
	}
	r.broadcast(object{"type": "call", "legs": legs}, nil)
}

func (h *hub) leaveCall(r *room, c *client) {
	if c.leg == "" {
		return
	}
	h.relay.revoke(c.leg)
	c.leg = ""
	h.announceCall(r)
}

func (h *hub) create(c *client, m createMsg) error {
	if c.room != nil {
		return errProtocol
	}
	if h.rooms[m.Room] != nil || len(h.rooms) >= maxRooms {
		c.finish("busy")
		return nil
	}
	r := &room{
		id: m.Room, host: c, hostPub: m.Pub, hostTag: m.Tag,
		members: []*client{c}, pending: map[string]*client{},
		opened: h.now(), knocks: newBucket(10, 1.0/6),
	}
	h.rooms[r.id] = r
	c.room, c.member = r, true
	c.send(object{"type": "created", "id": c.id})
	h.membersChanged(r)
	return nil
}

func (h *hub) find(c *client, m findMsg) error {
	if c.room != nil || c.found != "" {
		return errProtocol
	}
	r := h.rooms[m.Room]
	if r == nil {
		c.finish("not-found")
		return nil
	}
	c.found, c.challenge = r.id, randomToken()
	c.send(object{"type": "found", "id": c.id, "pub": r.hostPub, "tag": r.hostTag, "challenge": c.challenge})
	return nil
}

func (h *hub) knock(c *client, m knockMsg) error {
	if c.room != nil || c.found == "" {
		return errProtocol
	}
	r := h.rooms[c.found]
	if r == nil {
		c.finish("not-found")
		return nil
	}
	if len(r.members) >= maxMembers {
		c.finish("room-full")
		return nil
	}
	if len(r.pending) >= maxPending || !r.knocks.allow(h.now()) {
		c.finish("busy")
		return nil
	}
	c.room, c.asked = r, h.now()
	r.pending[c.id] = c
	r.host.send(object{"type": "request", "id": c.id, "pub": m.Pub, "hello": m.Hello, "challenge": c.challenge})
	c.send(object{"type": "waiting"})
	return nil
}

// hostRoom returns the room c hosts, or nil if c isn't a host.
func hostRoom(c *client) *room {
	if c.room == nil || !c.member || c.room.host != c {
		return nil
	}
	return c.room
}

func (h *hub) admit(c *client, id string) error {
	r := hostRoom(c)
	if r == nil {
		return errProtocol
	}
	guest := r.pending[id]
	if guest == nil {
		return nil // they left or timed out first
	}
	if len(r.members) >= maxMembers {
		h.forgetRequest(guest)
		guest.finish("room-full")
		return nil
	}
	delete(r.pending, id)
	guest.member = true
	r.members = append(r.members, guest)
	h.membersChanged(r)
	h.announceCall(r)
	return nil
}

func (h *hub) decline(c *client, id string) error {
	r := hostRoom(c)
	if r == nil {
		return errProtocol
	}
	if guest := r.pending[id]; guest != nil {
		h.forgetRequest(guest)
		guest.finish("declined")
	}
	return nil
}

func (h *hub) remove(c *client, id string) error {
	r := hostRoom(c)
	if r == nil || id == c.id {
		return errProtocol
	}
	if member := r.memberByID(id); member != nil {
		h.leave(member)
		member.finish("removed")
	}
	return nil
}

func (h *hub) rekey(c *client, m rekeyMsg) error {
	r := hostRoom(c)
	if r == nil {
		return errProtocol
	}
	if m.Epoch < r.epoch || (m.Epoch == r.epoch && r.ready) {
		return nil // someone joined or left while the host was making keys
	}
	if m.Epoch != r.epoch || len(m.Keys) != len(r.members)-1 {
		return errProtocol
	}
	for _, member := range r.members[1:] {
		if _, ok := m.Keys[member.id]; !ok {
			return errProtocol
		}
	}
	for _, member := range r.members[1:] {
		member.send(object{"type": "key", "epoch": r.epoch, "box": m.Keys[member.id]})
	}
	c.send(object{"type": "rekeyed", "epoch": r.epoch})
	r.ready = true
	return nil
}

func (h *hub) deliver(c *client, m sendMsg) error {
	r := c.room
	if r == nil || !c.member {
		return errProtocol
	}
	if !r.ready || m.Epoch != r.epoch {
		c.send(object{"type": "stale", "ref": m.Ref})
		return nil
	}
	// The server fills in the sender, so people can't choose their own.
	msg := object{
		"type": "msg", "from": c.id, "to": m.To, "kind": m.Kind,
		"epoch": m.Epoch, "seq": m.Seq, "box": m.Box,
	}
	if m.Kind == "chat" {
		r.broadcast(msg, c)
	} else if to := r.memberByID(m.To); to != nil && to != c && to.leg != "" && c.leg != "" {
		to.send(msg)
	}
	c.send(object{"type": "ok", "ref": m.Ref})
	return nil
}

func (h *hub) joinCall(c *client) error {
	r := c.room
	if r == nil || !c.member {
		return errProtocol
	}
	if c.leg != "" {
		return nil
	}
	if len(r.callers()) >= maxCallers {
		c.send(object{"type": "call-full"})
		return nil
	}
	c.leg = randomToken()
	// Everyone needs working relay access before the updated list makes their
	// browsers start connecting.
	for _, m := range r.callers() {
		m.send(object{"type": "turn", "access": h.relay.grant(m.leg, r.id)})
	}
	h.announceCall(r)
	return nil
}

func (h *hub) refreshCall(c *client) error {
	if c.room == nil || !c.member {
		return errProtocol
	}
	if c.leg != "" {
		c.send(object{"type": "turn", "access": h.relay.grant(c.leg, c.room.id)})
	}
	return nil
}

// sweep closes expired requests, rooms and unused connections.
func (h *hub) sweep() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for _, r := range h.rooms {
		if now.Sub(r.opened) >= roomLife {
			h.closeRoom(r, "expired")
			continue
		}
		for _, c := range r.pending {
			if now.Sub(c.asked) >= requestLife {
				h.forgetRequest(c)
				c.finish("no-answer")
			}
		}
	}
	for c := range h.clients {
		if c.room == nil && !c.closed && now.Sub(c.connected) >= unjoinedLife {
			c.finish("expired")
		}
	}
}

func (h *hub) sweepUntil(ctx context.Context) {
	tick := time.NewTicker(sweepFrequency)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			h.sweep()
		}
	}
}

func (h *hub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	for _, r := range h.rooms {
		h.closeRoom(r, "host-left")
	}
	for c := range h.clients {
		if !c.closed {
			c.finish("host-left")
		}
	}
}

// bucket is a token-bucket rate limiter. Its caller handles locking.
type bucket struct {
	tokens, size, perSecond float64
	last                    time.Time
}

func newBucket(size, perSecond float64) bucket {
	return bucket{tokens: size, size: size, perSecond: perSecond}
}

func (b *bucket) allow(now time.Time) bool {
	if !b.last.IsZero() {
		b.tokens = min(b.size, b.tokens+now.Sub(b.last).Seconds()*b.perSecond)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
