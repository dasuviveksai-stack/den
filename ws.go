package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

const (
	maxMessageBytes = 64 << 10
	maxChatBox      = 24 << 10
	maxSignalBox    = 60 << 10
	maxSmallBox     = 4 << 10
	writeTimeout    = 10 * time.Second
	pingEvery       = 25 * time.Second
)

// box is an AES-GCM ciphertext. The server never has the key to open it.
type box struct {
	IV   string `json:"iv"`
	Data string `json:"data"`
}

type createMsg struct {
	Type string `json:"type"`
	Room string `json:"room"`
	Pub  string `json:"pub"`
	Tag  string `json:"tag"`
}

type findMsg struct {
	Type string `json:"type"`
	Room string `json:"room"`
}

type knockMsg struct {
	Type  string `json:"type"`
	Pub   string `json:"pub"`
	Hello box    `json:"hello"`
}

type idMsg struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type rekeyMsg struct {
	Type  string         `json:"type"`
	Epoch int            `json:"epoch"`
	Keys  map[string]box `json:"keys"`
}

type sendMsg struct {
	Type  string `json:"type"`
	Ref   int    `json:"ref"`
	To    string `json:"to"`
	Kind  string `json:"kind"`
	Epoch int    `json:"epoch"`
	Seq   int    `json:"seq"`
	Box   box    `json:"box"`
}

type bareMsg struct {
	Type string `json:"type"`
}

// strict rejects unknown fields and anything after the JSON object.
func strict[T any](data []byte) (T, error) {
	var msg T
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&msg); err != nil {
		return msg, errProtocol
	}
	if _, err := dec.Token(); err != io.EOF {
		return msg, errProtocol
	}
	return msg, nil
}

// hasBytes checks that s is unpadded base64url for exactly n bytes.
func hasBytes(s string, n int) bool {
	if len(s) != base64.RawURLEncoding.EncodedLen(n) {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == n
}

func (b box) valid(limit int) bool {
	if !hasBytes(b.IV, 12) || len(b.Data) == 0 || len(b.Data) > limit {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(b.Data)
	return err == nil
}

func (h *hub) handle(c *client, data []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return errProtocol
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if c.closed {
		return nil
	}

	switch head.Type {
	case "create":
		m, err := strict[createMsg](data)
		if err != nil || !hasBytes(m.Room, 32) || !hasBytes(m.Pub, 65) || !hasBytes(m.Tag, 32) {
			return errProtocol
		}
		return h.create(c, m)
	case "find":
		m, err := strict[findMsg](data)
		if err != nil || !hasBytes(m.Room, 32) {
			return errProtocol
		}
		return h.find(c, m)
	case "knock":
		m, err := strict[knockMsg](data)
		if err != nil || !hasBytes(m.Pub, 65) || !m.Hello.valid(maxSmallBox) {
			return errProtocol
		}
		return h.knock(c, m)
	case "admit", "decline", "remove":
		m, err := strict[idMsg](data)
		if err != nil || !hasBytes(m.ID, 16) {
			return errProtocol
		}
		switch head.Type {
		case "admit":
			return h.admit(c, m.ID)
		case "decline":
			return h.decline(c, m.ID)
		default:
			return h.remove(c, m.ID)
		}
	case "rekey":
		m, err := strict[rekeyMsg](data)
		if err != nil || m.Epoch < 1 || m.Keys == nil || len(m.Keys) >= maxMembers {
			return errProtocol
		}
		for _, b := range m.Keys {
			if !b.valid(maxSmallBox) {
				return errProtocol
			}
		}
		return h.rekey(c, m)
	case "send":
		m, err := strict[sendMsg](data)
		if err != nil || m.Ref < 1 || m.Epoch < 1 || m.Seq < 1 {
			return errProtocol
		}
		chat := m.Kind == "chat" && m.To == "" && m.Box.valid(maxChatBox)
		signal := m.Kind == "signal" && hasBytes(m.To, 16) && m.Box.valid(maxSignalBox)
		if !chat && !signal {
			return errProtocol
		}
		return h.deliver(c, m)
	case "call-join", "call-leave", "call-refresh":
		if _, err := strict[bareMsg](data); err != nil {
			return errProtocol
		}
		switch head.Type {
		case "call-join":
			return h.joinCall(c)
		case "call-refresh":
			return h.refreshCall(c)
		}
		if c.room == nil || !c.member {
			return errProtocol
		}
		h.leaveCall(c.room, c)
		return nil
	}
	return errProtocol
}

func (h *hub) serveWS(w http.ResponseWriter, r *http.Request, origin string) {
	// WebSockets bypass the browser's same-origin rules, so check this here.
	if got := r.Header.Values("Origin"); len(got) != 1 || got[0] != origin {
		http.Error(w, "wrong origin", http.StatusForbidden)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &client{
		id:     randomToken(),
		out:    make(chan []byte, outgoingQueue),
		cancel: cancel,
		limit:  newBucket(120, 20),
	}
	if !h.connect(c) {
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer h.drop(c)

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has already replied
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxMessageBytes)

	go writeLoop(ctx, cancel, conn, c.out)

	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind != websocket.MessageText || !c.limit.allow(time.Now()) || h.handle(c, data) != nil {
			_ = conn.Close(websocket.StatusPolicyViolation, "")
			return
		}
	}
}

func writeLoop(ctx context.Context, cancel func(), conn *websocket.Conn, out <-chan []byte) {
	defer cancel()
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case msg, open := <-out:
			if !open {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			err = withTimeout(ctx, func(ctx context.Context) error {
				return conn.Write(ctx, websocket.MessageText, msg)
			})
		case <-ping.C:
			err = withTimeout(ctx, conn.Ping)
		}
		if err != nil {
			return
		}
	}
}

func withTimeout(ctx context.Context, do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return do(ctx)
}
