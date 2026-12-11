//go:build windows

package main

// The launcher in the default web browser: used when the WebView2 runtime is
// missing (including under Wine, where dn-launcher-linux.sh runs it) or with
// --console. It serves the desktop window's page (pageFor, the chosen skin) with a
// small bridge in front of it, so the browser gets the same screens -- sign-in,
// the certificate, the game folder, the options, news and Play -- through the
// same launcherAPI.
//
// Loopback only, on a fixed port (defaultUIPort, or Config.UIPort) so the link
// stays the same between runs; falls back to a port the OS picks when that one
// is taken. Every API call must carry a random
// per-run key in a custom header: a custom header forces a CORS preflight that
// this server never answers, so no other web page open in the browser can
// drive the launcher.
//
// And every request must name this server in its Host header (loopbackHost).
// Without that a web site could use DNS rebinding -- its own name re-pointed
// at 127.0.0.1 -- to load the page as same-origin, read the key out of it and
// call the API (audit 2026-11-17; SetGameDir with a network share and Play
// would have started a program of the site's choosing).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const browserBridgeJS = `<script>
  window.dnBrowser = true;
  const DN_KEY = "%KEY%";
  async function dnCall(name, args) {
    const r = await fetch('/api/' + name, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-DN-Key': DN_KEY },
      body: JSON.stringify(args || []),
    });
    if (!r.ok) throw new Error('the launcher answered HTTP ' + r.status);
    return r.json();
  }
  window.dnInit = () => dnCall('init');
  window.dnPickGame = () => dnCall('pickGame');
  window.dnSetGameDir = (dir) => dnCall('setGameDir', [dir]);
  window.dnAutoGame = () => dnCall('autoGame');
  window.dnSetOption = (name, on) => dnCall('setOption', [name, on]);
  window.dnSetLogoFx = (style, custom) => dnCall('setLogoFx', [style, custom]);
  window.dnInstallCert = () => dnCall('installCert');
  window.dnSignOut = () => dnCall('signOut');
  window.dnOpenLogs = () => dnCall('openLogs');
  window.dnFinishSetup = () => dnCall('finishSetup');
  window.dnOpenHostGuide = () => dnCall('openHostGuide');
  window.dnRemoveServer = (id) => dnCall('removeServer', [id]);
  window.dnUseServer = (id) => { dnCall('useServer', [id]).then(dnServerResult, e => dnServerResult({ ok: false, error: String(e) })); };
  window.dnAddServer = (n, a) => { dnCall('addServer', [n, a]).then(dnServerResult, e => dnServerResult({ ok: false, error: String(e) })); };
  window.dnSetServerCA = (id, t) => { dnCall('setServerCA', [id, t]).then(dnServerResult, e => dnServerResult({ ok: false, needs_ca: true, id, error: String(e) })); };
  window.dnOpenURL = (url) => dnCall('openURL', [url]);
  window.dnRemoveGwogMod = () => dnCall('removeGwogMod');
  window.dnKeepGwogMod = () => dnCall('keepGwogMod');
  window.dnCleanCerts = () => dnCall('cleanCerts');
  window.dnCerts = () => dnCall('certs');
  window.dnRemoveCert = (h) => dnCall('removeCert', [h]);
  window.dnSubmit = (m, u, i, p, r) => { dnCall('submit', [m, u, i, p, !!r]).then(dnAuthResult, e => dnAuthResult({ ok: false, error: String(e) })); };
  window.dnReset = (s, e, c, p) => { dnCall('reset', [s, e, c, p]).then(dnResetResult, x => dnResetResult({ ok: false, step: s, error: String(x) })); };
  window.dnCheckUpdate = () => { dnCall('checkUpdate').then(dnUpdateResult, () => {}); };
  window.dnApplyUpdate = () => { dnCall('applyUpdate').then(dnUpdateApplied, e => dnUpdateApplied({ ok: false, error: String(e) })); };
  window.dnNews = () => { dnCall('news').then(dnNewsResult, e => dnNewsResult({ online: false, error: String(e) })); };
  window.dnMedia = (n) => dnCall('media', [n]);
  window.dnBackgrounds = () => dnCall('backgrounds');
  window.dnLive = () => { dnCall('live').then(dnLiveResult, () => dnLiveResult({})); };
  window.dnSkipTutorial = () => dnCall('skipTutorial');
  window.dnViewerPage = () => { dnCall('viewerPage').then(dnViewerPageResult, e => dnViewerPageResult({ error: String(e) })); };
  window.dnViewerAPI = (id, m, p, b) => {
    dnCall('viewerAPI', [m, p, b]).then(r => dnViewerReply({ id, status: r.status, body: r.body }),
      e => dnViewerReply({ id, status: 0, body: String(e) }));
  };
  window.dnArtBase = () => dnCall('artBase');
  window.dnSetSkin = async (n) => { const ok = await dnCall('setSkin', [n]); if (ok) location.reload(); return ok; };
  window.dnPatchNotes = () => { dnCall('patchNotes').then(dnPatchNotesResult, e => dnPatchNotesResult({ error: String(e) })); };
  window.dnPlay = () => {
    dnCall('play').then(r => {
      dnPlayResult(r);
      if (r.ok) setTimeout(dnBrowserStarted, 2500);
    }, e => dnPlayResult({ ok: false, error: String(e) }));
  };
  // Tells the launcher the page is still open; it exits once nobody is.
  setInterval(() => dnCall('ping').catch(() => {}), 10000);
</script>
`

// browserIdleExit is how long the launcher waits after the page stopped
// pinging (tab closed) before it exits.
const browserIdleExit = 90 * time.Second

// defaultUIPort is the launcher page's port unless Config.UIPort says
// otherwise: the operator asked for one link that does not change (2026-10-12).
const defaultUIPort = "47801"

func runBrowserLauncher(exeDir string, cfg Config) error {
	port := strings.TrimSpace(cfg.UIPort)
	if port == "" {
		port = defaultUIPort
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil && port != "0" {
		fmt.Printf("[!] Launcher page port %s is busy (%v); using a free one\n", port, err)
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return fmt.Errorf("open the launcher page: %w", err)
	}
	defer func() { _ = listener.Close() }()

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return err
	}
	key := hex.EncodeToString(keyBytes)
	bridge := "</title>\n" + strings.Replace(browserBridgeJS, "%KEY%", key, 1)

	api := newLauncherAPI(exeDir, cfg, nil)
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }

	var mu sync.Mutex
	var lastSeen time.Time // zero until the page first loads

	boundPort := listener.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		page := pageFor(skinName(loadSettings()))
		_, _ = w.Write([]byte(strings.Replace(page, "</title>", bridge, 1)))
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-DN-Key") != key {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mu.Lock()
		lastSeen = time.Now()
		mu.Unlock()
		var args []json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&args); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		str := func(i int) string {
			var v string
			if i < len(args) {
				_ = json.Unmarshal(args[i], &v)
			}
			return v
		}
		boolean := func(i int) bool {
			var v bool
			if i < len(args) {
				_ = json.Unmarshal(args[i], &v)
			}
			return v
		}
		var out any
		switch strings.TrimPrefix(r.URL.Path, "/api/") {
		case "init":
			out = api.Init()
		case "pickGame":
			out = api.PickGame()
		case "setGameDir":
			out = api.SetGameDir(str(0))
		case "autoGame":
			out = api.AutoGame()
		case "setOption":
			out = api.SetOption(str(0), boolean(1))
		case "setLogoFx":
			out = api.SetLogoFx(str(0), str(1))
		case "installCert":
			out = api.InstallCert()
		case "signOut":
			api.SignOut()
			out = true
		case "submit":
			out = api.Submit(str(0), str(1), str(2), str(3), boolean(4))
		case "reset":
			out = api.PasswordReset(str(0), str(1), str(2), str(3))
		case "removeGwogMod":
			out = api.RemoveGwogMod()
		case "keepGwogMod":
			out = api.KeepGwogMod()
		case "news":
			out = api.News()
		case "patchNotes":
			out = api.PatchNotes()
		case "checkUpdate":
			out = api.CheckUpdate()
		case "applyUpdate":
			res := api.ApplyUpdate()
			if res["ok"] == true {
				// The new launcher opens its own page; this one goes.
				time.AfterFunc(3*time.Second, finish)
			}
			out = res
		case "openLogs":
			out = api.OpenLogs()
		case "openURL":
			out = api.OpenURL(str(0))
		case "cleanCerts":
			out = api.CleanCerts()
		case "certs":
			out = api.Certs()
		case "removeCert":
			out = api.RemoveCert(str(0))
		case "useServer":
			out = api.UseServer(str(0))
		case "play":
			res := api.Play()
			if res["ok"] == true {
				// Let the page show the result before the server goes away.
				time.AfterFunc(3*time.Second, finish)
			}
			out = res
		case "finishSetup":
			out = api.FinishSetup()
		case "openHostGuide":
			out = api.OpenHostGuide()
		case "removeServer":
			out = api.RemoveServer(str(0))
		case "addServer":
			out = api.AddServer(str(0), str(1))
		case "setServerCA":
			out = api.SetServerCA(str(0), str(1))
		case "media":
			out = api.Media(str(0))
		case "backgrounds":
			out = api.Backgrounds()
		case "live":
			out = api.Live()
		case "skipTutorial":
			out = api.SkipTutorial()
		case "viewerPage":
			out = api.ViewerPage()
		case "viewerAPI":
			status, b := api.ViewerAPI(str(0), str(1), str(2))
			out = map[string]any{"status": status, "body": b}
		case "artBase":
			out = api.ArtBase()
		case "setSkin":
			out = api.SetSkin(str(0))
		case "ping":
			out = true
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})

	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host, boundPort) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: guarded, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			serveErr <- err
		}
	}()

	address := fmt.Sprintf("http://127.0.0.1:%d/", boundPort)
	fmt.Printf("[*] Launcher page: %s\n", address)
	fmt.Println("    (open it yourself if no browser appears; this window can stay open)")
	openBrowser(address)

	// Exit once the game is started, or once the page has been closed.
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var runErr error
wait:
	for {
		select {
		case <-done:
			break wait
		case runErr = <-serveErr:
			break wait
		case <-tick.C:
			mu.Lock()
			idle := !lastSeen.IsZero() && time.Since(lastSeen) > browserIdleExit
			mu.Unlock()
			if idle {
				fmt.Println("[*] The launcher page was closed; exiting.")
				break wait
			}
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	return runErr
}

// loopbackHost reports whether a request's Host header names this server:
// 127.0.0.1, localhost or [::1] with its port. Anything else is a page
// reaching it under another name (DNS rebinding).
func loopbackHost(host string, port int) bool {
	h, p, err := net.SplitHostPort(host)
	if err != nil || p != fmt.Sprint(port) {
		return false
	}
	switch strings.ToLower(h) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}
