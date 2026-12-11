package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
)

const fieldStatus = "status"

// cuteFrontHost is the server's public name (run/secrets.env PUBLIC_HOST). The
// gateway routes INTERNAL hosts by table and 404s everything else; this host
// instead gets a friendly front page (the bunny in assets/) so a person typing
// the domain into a browser sees "yes, the server is up" instead of
// {"error":"unknown host"}. Never an API host: the game and launcher only ever
// dial the table hosts (profile-api.*, legacyapi.*, mmog.*, masterserver.*/835860).
const cuteFrontHost = "your-server.example.org"

// The front page and its image are loaded once at startup (this toolchain
// rejects //go:embed). Two path bases cover how the binary is started: from
// the repo root (start-services.sh -> gateway/assets/) and from inside the
// module (cwd = gateway/ -> assets/). A missing bunny is not fatal: the host
// just falls back to the same 404 as any other unknown host.
//
// The HTML carries Open Graph/Twitter tags so Discord (and the rest of that
// family) embeds the bunny when the link is pasted into a channel; og:image
// points at /bunny.jpg, served raw below (jpg, not webp, for maximal client
// compatibility). The public front lives on the VPS (Caddy, real cert) — this
// gateway copy is the fallback for direct-to-gateway visits and must stay
// content-compatible with /srv/bunny/index.html.
var (
	cuteFrontHTML = buildCuteFrontHTML()
	cuteFrontJPG  = loadFrontAsset("cute-bunny.jpg")
)

// cuteFrontWebRoot is where the browser/OG clients fetch the image from; baked
// into the generated HTML. (The host is fixed, not from PUBLIC_HOST: the page
// only exists for that host anyway.)
const cuteFrontWebRoot = "https://" + cuteFrontHost + "/bunny.jpg"

const cuteFrontHTMLTemplate = `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Cute Bunny</title>
<meta property="og:title" content="Cute Bunny">
<meta property="og:description" content="bunny bunny bunny">
<meta property="og:image" content="cuteFrontWebRootURL">
<meta property="og:image:width" content="725">
<meta property="og:image:height" content="719">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:image" content="cuteFrontWebRootURL">
<style>html,body{height:100%;margin:0;background:#101018}body{display:grid;place-items:center}img{max-width:96%;max-height:96%;border-radius:10px;box-shadow:0 8px 40px rgba(0,0,0,.5)}</style>
</head><body><img src="/bunny.jpg" alt="cute bunny"></body></html>
`

func loadFrontAsset(name string) []byte {
	for _, p := range []string{"gateway/assets/" + name, "assets/" + name} {
		if b, err := os.ReadFile(p); err == nil {
			return b
		}
	}
	return nil
}

func buildCuteFrontHTML() []byte {
	html := loadFrontAsset("cute-bunny.html")
	if html == nil && cuteFrontJPG != nil {
		// No hand-written page: generate from the template, substituting the
		// og:image URL (both OG and Twitter tags).
		html = []byte(strings.ReplaceAll(cuteFrontHTMLTemplate, "cuteFrontWebRootURL", cuteFrontWebRoot))
	}
	return html
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// route maps a Host header to an upstream URL. internalOnly routes (the
// master-server registry and game-manager instance API — never meant to be
// reachable from the public internet, only from operator-controlled
// machines on the same private network per hosts-redirect.sh) additionally
// require the connecting client's remote address to be loopback or private.
type route struct {
	host         string
	upstream     *url.URL
	internalOnly bool
}

// isPrivateOrLoopbackAddr reports whether addr (a "host:port" or bare host
// string, as found in http.Request.RemoteAddr) resolves to a loopback or
// RFC1918/RFC4193 private IP.
func isPrivateOrLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// rateLimiter is a simple per-IP in-memory rate limiter.
type rateLimiter struct {
	mu       sync.Mutex
	requests map[string][]time.Time
	limit    int
	window   time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	rl := &rateLimiter{
		requests: make(map[string][]time.Time),
		limit:    limit,
		window:   window,
	}
	go rl.cleanupLoop()
	return rl
}

func (rl *rateLimiter) cleanupLoop() {
	ticker := time.NewTicker(rl.window)
	defer ticker.Stop()
	for range ticker.C {
		rl.mu.Lock()
		cutoff := time.Now().Add(-rl.window)
		for ip, times := range rl.requests {
			filtered := times[:0]
			for _, t := range times {
				if t.After(cutoff) {
					filtered = append(filtered, t)
				}
			}
			if len(filtered) == 0 {
				delete(rl.requests, ip)
			} else {
				rl.requests[ip] = filtered
			}
		}
		rl.mu.Unlock()
	}
}

func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-rl.window)
	times := rl.requests[ip]
	filtered := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 && len(times) > 0 {
		delete(rl.requests, ip)
	}
	filtered = append(filtered, now)
	rl.requests[ip] = filtered
	return len(filtered) <= rl.limit
}

func main() {
	log := logrus.New()
	log.SetFormatter(&logrus.JSONFormatter{})

	httpAddr := getenv("HTTP_ADDR", ":80")
	httpsAddr := getenv("HTTPS_ADDR", ":443")
	crashReceiverAddr := getenv("CRASH_RECEIVER_ADDR", ":57005")
	crashReportDir := getenv("CRASH_REPORT_DIR", "crash-reports")
	certFile := getenv("TLS_CERT", "certs/server.crt")
	// CA_CERT: the CA that issued certFile, served at /dn/ca.crt. Missing =
	// that path 404s (launchers then cannot add this server by address).
	//nolint:gosec // operator-configured certificate path.
	caCertPEM, _ := os.ReadFile(getenv("CA_CERT", "certs/ca.crt"))
	keyFile := getenv("TLS_KEY", "certs/server.key")

	// Route table — maps Host headers to internal services
	routes := []route{
		{host: "profile-api.prod.greybox.sixfoot.live", upstream: mustParseURL("http://127.0.0.1:8081")},
		{host: "legacyapi.prod.greybox.sixfoot.live", upstream: mustParseURL("http://127.0.0.1:8082")},
		{host: "mmog.greybox.sixfoot.live", upstream: mustParseURL("http://127.0.0.1:8083")},
		{host: "masterserver.local", upstream: mustParseURL("http://127.0.0.1:8084"), internalOnly: true},
		{host: "gamemanager.local", upstream: mustParseURL("http://127.0.0.1:8085"), internalOnly: true},
	}

	rl := newRateLimiter(100, time.Minute)

	// Build route map for O(1) lookup
	routeMap := make(map[string]*httputil.ReverseProxy)
	internalOnlyHosts := make(map[string]bool)
	redirectHosts := make(map[string]string)
	for _, r := range routes {
		if r.internalOnly {
			internalOnlyHosts[r.host] = true
		}
		proxy := httputil.NewSingleHostReverseProxy(r.upstream)
		proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
			log.WithError(err).WithField("host", req.Host).Warn("upstream error")
			http.Error(w, `{"error":"upstream unavailable"}`, http.StatusBadGateway)
		}
		upstream := r.upstream
		proxy.Director = func(req *http.Request) {
			req.URL.Scheme = upstream.Scheme
			req.URL.Host = upstream.Host
			req.Host = upstream.Host
		}
		routeMap[r.host] = proxy
		redirectHosts[r.host] = r.host
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Rate limit auth endpoint
		if strings.HasPrefix(r.URL.Path, "/auth/") {
			ip, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				ip = r.RemoteAddr
			}
			if !rl.allow(ip) {
				http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
				return
			}
		}

		// Internal gateway-only paths
		if r.URL.Path == "/health" {
			writeJSON(w, http.StatusOK, map[string]string{fieldStatus: "ok", "service": "gateway"})
			return
		}
		if r.URL.Path == "/metrics" {
			promhttp.Handler().ServeHTTP(w, r)
			return
		}
		// The server's CA, for a launcher pointed at this server from its
		// server picker (dn-launcher/servers_windows.go). Public by nature --
		// it is what players install; the key never leaves certs/. Any host,
		// since such a launcher dials the IP.
		if r.URL.Path == "/dn/ca.crt" && len(caCertPEM) > 0 {
			w.Header().Set("Content-Type", "application/x-pem-file")
			w.Header().Set("Content-Length", fmt.Sprint(len(caCertPEM)))
			_, _ = w.Write(caCertPEM)
			return
		}

		if machineLocalPath(r.URL.Path) {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			log.WithFields(logrus.Fields{"path": r.URL.Path, "remote": r.RemoteAddr}).Warn("blocked machine-local path")
			return
		}

		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}

		proxy, ok := routeMap[host]
		if !ok {
			if host == cuteFrontHost {
				// Front page for a human in a browser. Served byte-for-byte; no
				// cache headers so a replaced bunny shows up on the next visit.
				switch r.URL.Path {
				case "/", "/index.html":
					if len(cuteFrontHTML) > 0 {
						w.Header().Set("Content-Type", "text/html; charset=utf-8")
						w.Header().Set("Content-Length", fmt.Sprint(len(cuteFrontHTML)))
						_, _ = w.Write(cuteFrontHTML)
						return
					}
				case "/bunny.jpg":
					if len(cuteFrontJPG) > 0 {
						w.Header().Set("Content-Type", "image/jpeg")
						w.Header().Set("Content-Length", fmt.Sprint(len(cuteFrontJPG)))
						_, _ = w.Write(cuteFrontJPG)
						return
					}
				case "/bunny.webp":
					// The original lossless-ish webp, if anyone wants it.
					if webp := loadFrontAsset("cute-bunny.webp"); len(webp) > 0 {
						w.Header().Set("Content-Type", "image/webp")
						w.Header().Set("Content-Length", fmt.Sprint(len(webp)))
						_, _ = w.Write(webp)
						return
					}
				}
			}
			http.Error(w, `{"error":"unknown host"}`, http.StatusNotFound)
			log.WithField("host", host).Warn("no route for host")
			return
		}

		if internalOnlyHosts[host] && !isPrivateOrLoopbackAddr(r.RemoteAddr) {
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
			log.WithFields(logrus.Fields{"host": host, "remote": r.RemoteAddr}).Warn("blocked internal-only host from public address")
			return
		}

		rw := &responseWriter{ResponseWriter: w, status: 200}
		proxy.ServeHTTP(rw, r)
		log.WithFields(logrus.Fields{
			"host":    host,
			"method":  r.Method,
			"path":    r.URL.Path,
			"status":  rw.status,
			"latency": time.Since(start).Milliseconds(),
		}).Info("proxy")
	})

	// HTTP redirect to HTTPS
	httpSrv := &http.Server{
		Addr:              httpAddr,
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, ok := redirectHost(r.Host, redirectHosts)
			if !ok {
				// The public domain is a browser-facing host too: keep its
				// HTTP->HTTPS upgrade instead of answering "unknown host".
				rawHost := r.Host
				if h, _, err := net.SplitHostPort(rawHost); err == nil {
					rawHost = h
				}
				if rawHost == cuteFrontHost {
					target := "https://" + rawHost + r.URL.RequestURI()
					//nolint:gosec // Same fixed-host rationale as below.
					http.Redirect(w, r, target, http.StatusMovedPermanently)
					return
				}
				http.Error(w, `{"error":"unknown host"}`, http.StatusBadRequest)
				return
			}
			target := "https://" + host + r.URL.RequestURI()
			//nolint:gosec // Redirect host is selected from the fixed route table to preserve HTTP->HTTPS upgrade behavior.
			http.Redirect(w, r, target, http.StatusMovedPermanently)
		}),
	}

	// HTTPS server — explicitly include RSA key exchange suites (removed from Go defaults
	// in 1.22+) because the Dreadnought launcher only offers legacy RSA cipher suites.
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// Log TLS handshake errors so we can diagnose client cert/cipher issues
		VerifyConnection: func(cs tls.ConnectionState) error {
			log.WithFields(logrus.Fields{
				"server_name": cs.ServerName,
				"version":     cs.Version,
				"cipher":      cs.CipherSuite,
			}).Debug("tls handshake ok")
			return nil
		},
		CipherSuites: []uint16{
			// Modern ECDHE suites (preferred, for forward secrecy)
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			// Legacy RSA key exchange — required by old game launcher (TLS 1.2 only)
			//nolint:gosec // Legacy launcher compatibility requires RSA key-exchange fallback suites.
			tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
			//nolint:gosec // Legacy launcher compatibility requires RSA key-exchange fallback suites.
			tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			//nolint:gosec // Legacy launcher compatibility requires RSA+CBC fallback suites.
			tls.TLS_RSA_WITH_AES_128_CBC_SHA256,
			//nolint:gosec // Legacy launcher compatibility requires RSA+CBC fallback suites.
			tls.TLS_RSA_WITH_AES_128_CBC_SHA,
			//nolint:gosec // Legacy launcher compatibility requires RSA+CBC fallback suites.
			tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
	}
	httpsSrv := &http.Server{
		Addr:              httpsAddr,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Log TLS handshake errors (untrusted cert, cipher mismatch, etc.)
		ErrorLog: stdlog.New(log.WriterLevel(logrus.WarnLevel), "[tls] ", 0),
	}
	crashReceiverLimiter := newRateLimiter(5, time.Minute)
	crashReceiverSrv := &http.Server{
		Addr:              crashReceiverAddr,
		Handler:           newCrashReceiverHandler(log, crashReportDir, crashReceiverLimiter),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.WithField("addr", httpAddr).Info("gateway HTTP starting")
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.WithError(err).Warn("http server")
		}
	}()

	go func() {
		log.WithField("addr", httpsAddr).Info("gateway HTTPS starting")
		if err := httpsSrv.ListenAndServeTLS(certFile, keyFile); err != nil && err != http.ErrServerClosed {
			log.WithError(err).Warn("https server (cert may not exist yet; run scripts/gen-certs.sh)")
		}
	}()

	go func() {
		log.WithFields(logrus.Fields{"addr": crashReceiverAddr, "dir": crashReportDir}).Info("crash report receiver starting")
		if err := crashReceiverSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.WithError(err).Warn("crash report receiver")
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log.Info("shutting down gateway")
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.WithError(err).Warn("shutdown http server")
	}
	if err := httpsSrv.Shutdown(ctx); err != nil {
		log.WithError(err).Warn("shutdown https server")
	}
	if err := crashReceiverSrv.Shutdown(ctx); err != nil {
		log.WithError(err).Warn("shutdown crash report receiver")
	}
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(fmt.Sprintf("invalid upstream URL %q: %v", raw, err))
	}
	return u
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func redirectHost(rawHost string, redirectHosts map[string]string) (string, bool) {
	host := rawHost
	if h, _, err := net.SplitHostPort(rawHost); err == nil {
		host = h
	}
	redirectHost, ok := redirectHosts[host]
	if !ok {
		return "", false
	}

	return redirectHost, true
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// machineLocalPath reports the mmogbrain routes that only this machine may
// call: /battle/ (the battle-server mod: loadouts, results that pay out,
// tuning) and /online (names players). Proxied, they reached mmogbrain from
// 127.0.0.1 and passed its loopback checks, so the internet could call them
// (found 2026-11-07; mmogbrain now also refuses forwarded requests). Cleaned
// first, so /x/../battle/ is caught too.
func machineLocalPath(p string) bool {
	p = path.Clean("/" + p)
	return p == "/online" || p == "/battle" || strings.HasPrefix(p, "/battle/")
}
