// Den is a small chat and calling site that runs on one person's computer.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	listenAddr  = "127.0.0.1:8080"
	localOrigin = "http://localhost:8080"
	relayPort   = 3478
)

// Files are listed one by one so test pages never end up in the program.
//
//go:embed web/index.html web/style.css web/app.js web/net.js web/crypto.js web/call.js
var webFiles embed.FS

var pages = map[string]struct{ file, contentType string }{
	"/":          {"web/index.html", "text/html; charset=utf-8"},
	"/style.css": {"web/style.css", "text/css; charset=utf-8"},
	"/app.js":    {"web/app.js", "text/javascript; charset=utf-8"},
	"/net.js":    {"web/net.js", "text/javascript; charset=utf-8"},
	"/crypto.js": {"web/crypto.js", "text/javascript; charset=utf-8"},
	"/call.js":   {"web/call.js", "text/javascript; charset=utf-8"},
}

type config struct {
	origin  string
	host    string
	relayIP net.IP
}

// parseConfig only accepts two setups: everything on this computer, or an
// HTTPS Tailscale name with a Tailscale relay address. A typo can't put the
// relay on the home network or the public internet.
func parseConfig(origin, relayIP string) (config, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Scheme+"://"+u.Host != origin {
		return config{}, errors.New("-origin must look like https://name.network.ts.net, with nothing after it")
	}
	ip, err := netip.ParseAddr(relayIP)
	if err != nil || !ip.Is4() {
		return config{}, errors.New("-relay-ip must be an IPv4 address")
	}

	if origin == localOrigin {
		if ip != netip.MustParseAddr("127.0.0.1") {
			return config{}, errors.New("local mode needs -relay-ip 127.0.0.1")
		}
	} else {
		if u.Scheme != "https" || u.Port() != "" || !strings.HasSuffix(u.Host, ".ts.net") || u.Host != strings.ToLower(u.Host) {
			return config{}, errors.New("-origin must be a lowercase https://….ts.net address without a port")
		}
		if !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
			return config{}, errors.New("-relay-ip must be this Mac's Tailscale address (run: tailscale ip -4)")
		}
	}
	return config{origin: origin, host: u.Host, relayIP: net.IP(ip.AsSlice())}, nil
}

func newHandler(cfg config, h *hub) http.Handler {
	socketOrigin := "ws" + strings.TrimPrefix(cfg.origin, "http")
	csp := strings.Join([]string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self'",
		// Some Safari versions don't count WebSockets as 'self'.
		"connect-src 'self' " + socketOrigin,
		"base-uri 'none'",
		"form-action 'none'",
		"frame-ancestors 'none'",
		"require-trusted-types-for 'script'",
	}, "; ")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", csp)
		header.Set("Cache-Control", "no-store")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(), display-capture=()")

		// An exact Host check blocks DNS rebinding. Nothing here reads the
		// identity headers that tailscale serve may add.
		if r.Host != cfg.host {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/ws" {
			h.serveWS(w, r, cfg.origin)
			return
		}
		page, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := webFiles.ReadFile(page.file)
		if err != nil {
			http.Error(w, "missing file", http.StatusInternalServerError)
			return
		}
		header.Set("Content-Type", page.contentType)
		_, _ = w.Write(body)
	})
}

func run() error {
	origin := flag.String("origin", localOrigin, "exact address people open in their browser")
	relayIP := flag.String("relay-ip", "127.0.0.1", "this Mac's Tailscale IPv4 address")
	flag.Parse()

	cfg, err := parseConfig(*origin, *relayIP)
	if err != nil {
		return err
	}
	calls, err := startRelay(cfg.relayIP, relayPort)
	if err != nil {
		return fmt.Errorf("couldn't start the call relay on %s (is Tailscale connected?): %w", cfg.relayIP, err)
	}
	defer calls.close()

	listener, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	h := newHub(calls)
	go h.sweepUntil(ctx)

	server := &http.Server{
		Handler:           newHandler(cfg, h),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// The default error log includes client addresses.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	fmt.Println("Den is running at", cfg.origin)
	fmt.Println("Press Control-C to stop it. All rooms will close.")

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	h.closeAll()
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return server.Shutdown(shutdown)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "Den:", err)
		os.Exit(1)
	}
}
