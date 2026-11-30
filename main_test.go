package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestConfig(t *testing.T) {
	tests := []struct {
		origin, ip string
		ok         bool
	}{
		{localOrigin, "127.0.0.1", true},
		{"https://den.example.ts.net", "100.101.102.103", true},
		{localOrigin, "0.0.0.0", false},
		{localOrigin, "100.101.102.103", false},
		{"https://den.example.ts.net", "127.0.0.1", false},
		{"https://den.example.ts.net", "0.0.0.0", false},
		{"https://den.example.ts.net", "192.168.1.5", false},
		{"https://den.example.ts.net", "fd7a:115c:a1e0::1", false},
		{"https://den.example.ts.net/", "100.101.102.103", false},
		{"https://den.example.ts.net:8443", "100.101.102.103", false},
		{"http://den.example.ts.net", "100.101.102.103", false},
		{"https://den.example.com", "100.101.102.103", false},
		{"", "", false},
	}
	for _, test := range tests {
		if _, err := parseConfig(test.origin, test.ip); (err == nil) != test.ok {
			t.Errorf("parseConfig(%q, %q): %v", test.origin, test.ip, err)
		}
	}
}

func testSite(t *testing.T) (*httptest.Server, config) {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	host := server.Listener.Addr().String()
	cfg := config{origin: "http://" + host, host: host}
	server.Config.Handler = newHandler(cfg, newHub(&fakeRelay{active: map[string]string{}}))
	server.Start()
	t.Cleanup(server.Close)
	return server, cfg
}

func TestPagesAndHeaders(t *testing.T) {
	_, cfg := testSite(t)
	handler := newHandler(cfg, newHub(&fakeRelay{active: map[string]string{}}))
	request := func(method, path, host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	for path := range pages {
		w := request("GET", path, cfg.host)
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Errorf("%s returned %d", path, w.Code)
		}
		csp := w.Header().Get("Content-Security-Policy")
		if strings.Contains(csp, "unsafe") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("unsafe CSP: %s", csp)
		}
		if w.Header().Get("Cache-Control") != "no-store" || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s can be cached or sets cookies", path)
		}
	}
	for _, path := range []string{"/crypto.test.html", "/web/app.js", "/go.mod", "/../go.mod"} {
		if code := request("GET", path, cfg.host).Code; code != http.StatusNotFound {
			t.Errorf("%s returned %d", path, code)
		}
	}
	if code := request("GET", "/", "evil.example").Code; code != http.StatusMisdirectedRequest {
		t.Errorf("wrong host returned %d", code)
	}
	if code := request("POST", "/", cfg.host).Code; code != http.StatusMethodNotAllowed {
		t.Errorf("POST returned %d", code)
	}
}

func TestWebSocket(t *testing.T) {
	server, cfg := testSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(origin string) (*websocket.Conn, error) {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws",
			&websocket.DialOptions{HTTPHeader: header})
		return conn, err
	}

	for _, origin := range []string{"", "null", "https://evil.example", cfg.origin + ".evil.example"} {
		if conn, err := dial(origin); err == nil {
			_ = conn.CloseNow()
			t.Errorf("accepted origin %q", origin)
		}
	}

	for name, data := range map[string]string{
		"bad JSON":  "{",
		"too large": `{"type":"` + strings.Repeat("a", maxMessageBytes) + `"}`,
	} {
		conn, err := dial(cfg.origin)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(data))
		if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
			t.Errorf("%s: the connection stayed open", name)
		}
		_ = conn.CloseNow()
	}
}
