package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeRelay struct{ active map[string]string }

func (f *fakeRelay) grant(leg, room string) turnAccess {
	f.active[leg] = room
	return turnAccess{Username: leg}
}
func (f *fakeRelay) revoke(leg string) { delete(f.active, leg) }

type testHub struct {
	*hub
	t     *testing.T
	relay *fakeRelay
	clock time.Time
}

func newTestHub(t *testing.T) *testHub {
	f := &fakeRelay{active: map[string]string{}}
	th := &testHub{hub: newHub(f), t: t, relay: f, clock: time.Unix(1_000_000, 0)}
	th.hub.now = func() time.Time { return th.clock }
	th.hub.arrivals = newBucket(1000, 1000)
	return th
}

func fill(n int, b byte) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(string(rune(b)), n)))
}

func testBox() box { return box{IV: fill(12, 1), Data: "AAAA"} }

func (th *testHub) client() *client {
	th.t.Helper()
	c := &client{id: randomToken(), out: make(chan []byte, outgoingQueue), cancel: func() {}}
	if !th.connect(c) {
		th.t.Fatal("connection refused")
	}
	return c
}

func (th *testHub) try(c *client, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		th.t.Fatal(err)
	}
	return th.handle(c, data)
}

func (th *testHub) must(c *client, msg any) {
	th.t.Helper()
	if err := th.try(c, msg); err != nil {
		th.t.Fatalf("%v: %v", msg, err)
	}
}

// read returns everything waiting to be sent to c.
func read(c *client) []object {
	var all []object
	for {
		select {
		case data, open := <-c.out:
			if !open {
				return all
			}
			var msg object
			_ = json.Unmarshal(data, &msg)
			all = append(all, msg)
		default:
			return all
		}
	}
}

func types(msgs []object) string {
	var all []string
	for _, m := range msgs {
		name := m["type"].(string)
		if reason, ok := m["reason"]; ok {
			name += ":" + reason.(string)
		}
		all = append(all, name)
	}
	return strings.Join(all, " ")
}

func expect(t *testing.T, c *client, want string) {
	t.Helper()
	if got := types(read(c)); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func (th *testHub) host(n byte) *client {
	th.t.Helper()
	c := th.client()
	th.must(c, createMsg{"create", fill(32, n), fill(65, 4), fill(32, 5)})
	th.rekeyNow(c)
	return c
}

func (th *testHub) rekeyNow(host *client) {
	th.t.Helper()
	keys := map[string]box{}
	for _, m := range host.room.members[1:] {
		keys[m.id] = testBox()
	}
	th.must(host, rekeyMsg{"rekey", host.room.epoch, keys})
}

func (th *testHub) knocker(n byte) *client {
	th.t.Helper()
	c := th.client()
	th.must(c, findMsg{"find", fill(32, n)})
	th.must(c, knockMsg{"knock", fill(65, 4), testBox()})
	return c
}

func (th *testHub) guest(host *client, n byte) *client {
	th.t.Helper()
	c := th.knocker(n)
	th.must(host, idMsg{"admit", c.id})
	th.rekeyNow(host)
	th.clock = th.clock.Add(10 * time.Second) // let the knock limit refill
	return c
}

func chat(epoch int) sendMsg {
	return sendMsg{Type: "send", Ref: 1, Kind: "chat", Epoch: epoch, Seq: 1, Box: testBox()}
}

func TestWaitingGuestsGetNoRoomData(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	member := th.guest(host, 1)
	waiting := th.knocker(1)
	expect(t, waiting, "found waiting")

	th.must(member, chat(host.room.epoch))
	th.must(host, bareMsg{"call-join"})
	expect(t, waiting, "")

	for _, msg := range []any{
		chat(host.room.epoch), bareMsg{"call-join"}, bareMsg{"call-refresh"}, bareMsg{"call-leave"},
		idMsg{"admit", waiting.id}, idMsg{"remove", member.id}, idMsg{"decline", waiting.id},
		rekeyMsg{"rekey", host.room.epoch, map[string]box{}},
	} {
		if th.try(waiting, msg) == nil {
			t.Errorf("a waiting guest was allowed to send %v", msg)
		}
	}
	expect(t, waiting, "")
}

func TestOnlyTheHostCanManageTheRoom(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	a, b := th.guest(host, 1), th.guest(host, 1)
	waiting := th.knocker(1)
	for _, msg := range []any{
		idMsg{"admit", waiting.id}, idMsg{"decline", waiting.id}, idMsg{"remove", b.id},
		rekeyMsg{"rekey", host.room.epoch, map[string]box{}},
	} {
		if th.try(a, msg) == nil {
			t.Errorf("a guest was allowed to send %v", msg)
		}
	}
	// A host can't manage another room's members.
	other := th.host(2)
	th.must(other, idMsg{"remove", a.id})
	th.must(other, idMsg{"admit", waiting.id})
	if !a.member || waiting.member {
		t.Fatal("a host changed someone else's room")
	}
}

func TestMessagesWaitForNewKeys(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	a, b := th.guest(host, 1), th.guest(host, 1)
	old := host.room.epoch
	for _, c := range []*client{host, a, b} {
		read(c)
	}

	th.must(host, idMsg{"remove", b.id})
	expect(t, b, "closed:removed")
	th.must(a, chat(old))
	expect(t, a, "roster stale")
	th.must(a, chat(host.room.epoch))
	expect(t, a, "stale")

	if th.try(host, rekeyMsg{"rekey", host.room.epoch, map[string]box{b.id: testBox()}}) == nil {
		t.Fatal("the server accepted keys for the wrong person")
	}
	th.must(host, rekeyMsg{"rekey", old, map[string]box{}}) // late, so ignored
	th.rekeyNow(host)
	expect(t, host, "roster rekeyed")
	th.must(a, chat(host.room.epoch))
	expect(t, a, "key ok")

	got := read(host)
	if len(got) != 1 || got[0]["from"] != a.id {
		t.Fatalf("host got %v", got)
	}
	expect(t, b, "")
}

func TestDeclineExpiryAndHostLeaving(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)

	declined := th.knocker(1)
	th.must(host, idMsg{"decline", declined.id})
	expect(t, declined, "found waiting closed:declined")

	ignored := th.knocker(1)
	th.clock = th.clock.Add(requestLife)
	th.sweep()
	expect(t, ignored, "found waiting closed:no-answer")

	member, waiting := th.guest(host, 1), th.knocker(1)
	read(member)
	read(waiting)
	th.drop(host)
	expect(t, member, "closed:host-left")
	expect(t, waiting, "closed:host-left")

	late := th.client()
	th.must(late, findMsg{"find", fill(32, 1)})
	expect(t, late, "closed:not-found")
}

func TestTimeLimits(t *testing.T) {
	th := newTestHub(t)
	host, idle := th.host(1), th.client()
	th.clock = th.clock.Add(unjoinedLife)
	th.sweep()
	expect(t, idle, "closed:expired")
	read(host)
	th.clock = th.clock.Add(roomLife)
	th.sweep()
	expect(t, host, "closed:expired")
	if len(th.rooms) != 0 {
		t.Fatal("the room is still open")
	}
}

func TestLimits(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	for range maxMembers - 1 {
		th.guest(host, 1)
	}
	expect(t, th.knocker(1), "found closed:room-full")

	for n := byte(2); n <= maxRooms; n++ {
		th.host(n)
	}
	extra := th.client()
	th.must(extra, createMsg{"create", fill(32, 99), fill(65, 4), fill(32, 5)})
	expect(t, extra, "closed:busy")

	for range maxPending {
		expect(t, th.knocker(2), "found waiting")
	}
	expect(t, th.knocker(2), "found closed:busy")

	for len(th.clients) < maxClients {
		th.client()
	}
	if th.connect(&client{}) {
		t.Fatal("accepted too many connections")
	}
}

func TestRepeatedKnocksAreLimited(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	for range 10 {
		c := th.knocker(1)
		th.must(host, idMsg{"decline", c.id})
	}
	expect(t, th.knocker(1), "found closed:busy")
}

func TestCalls(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	people := []*client{host}
	for range maxCallers {
		people = append(people, th.guest(host, 1))
	}
	for _, p := range people[:maxCallers] {
		th.must(p, bareMsg{"call-join"})
	}
	fifth := people[maxCallers]
	read(fifth)
	th.must(fifth, bareMsg{"call-join"})
	expect(t, fifth, "call-full")
	if len(th.relay.active) != maxCallers {
		t.Fatalf("%d people have relay access", len(th.relay.active))
	}

	signal := chat(host.room.epoch)
	signal.Kind = "signal"
	signal.To = fifth.id
	th.must(host, signal)
	expect(t, fifth, "") // not in the call

	a, b, c := people[1], people[2], people[3]
	signal.To = a.id
	read(a)
	read(b)
	th.must(host, signal)
	expect(t, a, "msg")
	expect(t, b, "")

	legA, legB, legC := a.leg, b.leg, c.leg
	th.must(a, bareMsg{"call-leave"})
	th.must(host, idMsg{"remove", b.id})
	th.drop(c)
	for _, leg := range []string{legA, legB, legC} {
		if _, ok := th.relay.active[leg]; ok {
			t.Error("someone who left the call still has relay access")
		}
	}
	th.drop(host)
	if len(th.relay.active) != 0 {
		t.Error("closing the room left relay access open")
	}
}

func TestSlowClientsAreDisconnected(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	slow := th.guest(host, 1)
	cancelled := false
	slow.cancel = func() { cancelled = true }
	for range outgoingQueue + 1 {
		th.must(host, chat(host.room.epoch))
		read(host)
	}
	if !cancelled {
		t.Fatal("the slow client is still connected")
	}
	th.drop(slow)
	if len(host.room.members) != 1 {
		t.Fatal("the slow client is still in the room")
	}
}

func TestBadMessagesAreRejected(t *testing.T) {
	th := newTestHub(t)
	host := th.host(1)
	big := chat(host.room.epoch)
	big.Box.Data = strings.Repeat("A", maxChatBox+4)
	broadcastSignal := chat(host.room.epoch)
	broadcastSignal.Kind = "signal"
	for _, msg := range []any{big, broadcastSignal, bareMsg{"unknown"}, idMsg{"admit", "short"}} {
		if th.try(host, msg) == nil {
			t.Errorf("accepted a bad message: %.80v", msg)
		}
	}

	for _, raw := range []string{
		``, `[]`, `null`, `{"type":"call-join"} {}`, `{"type":"call-join","extra":1}`,
		`{"type":5}`, fmt.Sprintf(`{"type":"find","room":%q}`, strings.Repeat("=", 43)),
	} {
		if th.handle(host, []byte(raw)) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
