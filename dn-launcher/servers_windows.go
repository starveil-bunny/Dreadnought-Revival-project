//go:build windows

package main

// Server picker: the launcher window's Server, Change... and the setup
// bunny's first step (originally PR #81 by starveil-bunny). In this order:
//
//   - the server this launcher was built or configured for (Config.Server,
//     "Default server");
//   - This PC, for a server the player runs themselves;
//   - the servers of the server list (serverlist.go, "listed");
//   - servers the player added by address ("custom").
//
// The choice is kept per Windows user in settings.json and beats
// dn-launcher.json's server, which stays the default entry. With no choice
// made and nothing built in, the first listed server is used.
//
// A listed server's CA comes from the list (GitHub's verified HTTPS vouches
// for it) when it has one. Any other server brings its own:
// the launcher fetches it from that server's gateway (GET /dn/ca.crt, gateway/main.go), checks that it
// really issued the certificate the gateway presented, and keeps it as
// servers\<key>.crt. The usual certificate screen then shows its fingerprint
// before anything is installed: trust on first use, with the fingerprint as
// the player's check, exactly as for the built-in CA.
//
// Accounts live on a server, so each server keeps its own remembered sign-in
// (credentialServer in account.go).

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Kinds of picker entry.
const (
	serverKindDefault = "default"
	serverKindLocal   = "local"
	serverKindListed  = "listed"
	serverKindCustom  = "custom"
)

// serverChoice is one entry of the picker.
type serverChoice struct {
	Kind        string
	ListID      string // listed: the list's id
	Name        string
	Description string
	Address     string // "" for the default
	WebPort     string // "" = 443
	// GatewayPort / FirmamentPort are a listed server's game ports ("" =
	// the configured ones, 65443 / 48843 by default).
	GatewayPort   string
	FirmamentPort string
	// CA is a listed server's CA from the list; nil = ask the server.
	CA []byte
}

// savedServer is a server the player added, as kept in settings.json.
type savedServer struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	WebPort string `json:"web_port,omitempty"`
}

// thisPCAddress is the This PC entry: a server on the same computer.
const thisPCAddress = "127.0.0.1"

// hostGuideURL is where "How to host a server" goes: the README's setup.
const hostGuideURL = "https://github.com/Dreadnought-Revival/Dreadnought-Revival-server#readme"

// baseConfig is the configuration before any choice made in the window
// (dn-launcher.json + build-time defaults): the Default server entry.
var baseConfig Config

// servers is the server list for this run (serverlist.go).
var servers serverList

// currentServerName is the name of the server in use.
var currentServerName = "Default server"

// id is how settings.json names an added server: address[:web port].
func (s savedServer) id() string {
	if s.WebPort != "" && s.WebPort != "443" {
		return s.Address + ":" + s.WebPort
	}
	return s.Address
}

func (s savedServer) key() string { return fileKey(s.id()) }

// choice is the picker entry for an added server (or This PC).
func (s savedServer) choice() serverChoice {
	kind := serverKindCustom
	if s.Address == thisPCAddress {
		kind = serverKindLocal
	}
	return serverChoice{Kind: kind, Name: s.Name, Address: s.Address, WebPort: s.WebPort}
}

func listedChoice(l listedServer) serverChoice {
	return serverChoice{Kind: serverKindListed, ListID: l.ID, Name: l.Name, Description: l.Description,
		Address: l.Host, WebPort: portString(l.WebPort), GatewayPort: portString(l.GatewayPort),
		FirmamentPort: portString(l.FirmamentPort), CA: l.caDER}
}

// id is how the page and settings.json name a server: "" for the default,
// "list:<id>" for a listed one, else address[:web port].
func (s serverChoice) id() string {
	switch s.Kind {
	case serverKindDefault:
		return ""
	case serverKindListed:
		return "list:" + s.ListID
	}
	return s.displayAddress()
}

// key is id() made safe for a file name.
func (s serverChoice) key() string { return fileKey(s.id()) }

func fileKey(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, id)
}

func (s serverChoice) caFile() string {
	return filepath.Join(filepath.Dir(settingsPath()), "servers", s.key()+".crt")
}

func (s serverChoice) displayAddress() string {
	if s.WebPort != "" && s.WebPort != "443" {
		return s.Address + ":" + s.WebPort
	}
	return s.Address
}

// parseServerAddress takes what a player types: "host", "host:port", with or
// without https:// and a trailing slash. The port is the web (sign-in) port.
func parseServerAddress(text string) (savedServer, error) {
	t := strings.TrimSpace(text)
	t = strings.TrimPrefix(strings.TrimPrefix(t, "https://"), "http://")
	t = strings.TrimSuffix(t, "/")
	if t == "" {
		return savedServer{}, errors.New("enter the server's address")
	}
	host, port := t, ""
	if h, p, err := net.SplitHostPort(t); err == nil {
		host, port = h, p
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return savedServer{}, fmt.Errorf("%q is not a port number", p)
		}
	}
	if strings.ContainsAny(host, " /\\?#@[]") {
		return savedServer{}, fmt.Errorf("%q is not a server address", host)
	}
	if port == "443" {
		port = ""
	}
	return savedServer{Address: strings.ToLower(host), WebPort: port}, nil
}

// serverChoices is every entry the picker shows, default first.
func serverChoices(settings launcherSettings) []serverChoice {
	def := baseConfig.Server
	if def == "" {
		def = baseConfig.GatewayIP
	}
	out := []serverChoice{{Kind: serverKindDefault, Name: "Default server"}}
	if def != thisPCAddress && def != "localhost" {
		out = append(out, serverChoice{Kind: serverKindLocal, Name: "This PC", Address: thisPCAddress})
	}
	for _, l := range servers.Servers {
		out = append(out, listedChoice(l))
	}
	for _, s := range settings.Servers {
		if s.Address != "" && s.id() != thisPCAddress {
			out = append(out, s.choice())
		}
	}
	return out
}

func findServer(settings launcherSettings, id string) (serverChoice, bool) {
	for _, s := range serverChoices(settings) {
		if s.id() == id {
			return s, true
		}
	}
	return serverChoice{}, false
}

// configFor is baseConfig pointed at choice.
func configFor(choice serverChoice) Config {
	cfg := baseConfig
	if choice.Kind == serverKindDefault {
		return cfg
	}
	cfg.Server, cfg.WebPort = choice.Address, choice.WebPort
	if choice.GatewayPort != "" {
		cfg.GatewayPort = choice.GatewayPort
	}
	if choice.FirmamentPort != "" {
		cfg.FirmamentPort = choice.FirmamentPort
	}
	// runMachineSetup fills both from the resolved address; a firmament_host
	// in dn-launcher.json belongs to the default server.
	cfg.GatewayIP, cfg.FirmamentHost = "", ""
	cfg.caDER, cfg.caFile, cfg.caSource = nil, "", caSourceServer
	if choice.CA != nil {
		cfg.caDER, cfg.caSource = choice.CA, caSourceList
	} else {
		cfg.caFile = choice.caFile()
	}
	return cfg
}

// selectServer points the launcher at choice: fetches the server's CA when it
// has none yet, then reruns runMachineSetup. On failure the previous setup is
// put back by the caller.
func selectServer(exeDir string, choice serverChoice) (Config, error) {
	cfg := configFor(choice)
	if cfg.caFile != "" {
		if _, err := os.Stat(cfg.caFile); errors.Is(err, os.ErrNotExist) {
			ip, err := resolveServerIP(choice.Address)
			if err != nil {
				return cfg, err
			}
			der, err := fetchServerCA(ip, choice.WebPort)
			if err != nil {
				return cfg, err
			}
			if err := os.MkdirAll(filepath.Dir(cfg.caFile), 0o700); err != nil {
				return cfg, err
			}
			if err := os.WriteFile(cfg.caFile, der, 0o600); err != nil {
				return cfg, err
			}
		}
	}
	if err := runMachineSetup(exeDir, &cfg); err != nil {
		return cfg, err
	}
	credentialServer = choice.key()
	currentServerName = choice.Name
	return cfg, nil
}

// fetchServerCA asks a server's gateway for its CA. The connection cannot be
// verified yet -- that CA is what would verify it -- so the check is that the
// CA offered really issued the certificate presented; the player then
// compares the fingerprint on the certificate screen before installing.
func fetchServerCA(ip, webPort string) ([]byte, error) {
	port := webPort
	if port == "" {
		port = "443"
	}
	var leaf *x509.Certificate
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		//nolint:gosec // see above: checked against the CA below, fingerprint confirmed by the player.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) > 0 {
				leaf = cs.PeerCertificates[0]
			}
			return nil
		},
	}}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	resp, err := client.Get("https://" + net.JoinHostPort(ip, port) + "/dn/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("cannot reach the server at %s: %w", net.JoinHostPort(ip, port), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && leaf != nil && leaf.VerifyHostname(gatewayName) == nil {
		// A gateway that does not hand out its CA: the player has to get it
		// from the server's operator (SetServerCA).
		return nil, &needsCAError{addr: net.JoinHostPort(ip, port)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server at %s does not offer its certificate (HTTP %d) -- is it a Dreadnought private server, and up to date?",
			net.JoinHostPort(ip, port), resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	// A web page instead (seen 2026-10-24: a web login page on 443):
	// some other server, not one of ours.
	if t := bytes.TrimSpace(raw); bytes.HasPrefix(t, []byte("<")) || strings.Contains(resp.Header.Get("Content-Type"), "html") {
		return nil, fmt.Errorf("%s answered with a web page, not a certificate -- it is not a server this launcher can join", net.JoinHostPort(ip, port))
	}
	der, err := parseCACert(raw)
	if err != nil {
		return nil, fmt.Errorf("the server's certificate: %w", err)
	}
	ca, _ := x509.ParseCertificate(der)
	if leaf == nil || leaf.CheckSignatureFrom(ca) != nil {
		return nil, errors.New("the server's connection is not signed by the certificate it offers; not trusting it")
	}
	return der, nil
}

// needsCAError: a gateway that keeps its CA to itself.
type needsCAError struct{ addr string }

func (e *needsCAError) Error() string {
	return "this server requires a certificate (" + e.addr + " does not hand it out) -- ask its operator for it and add it here"
}

// presentedLeaf returns the certificate a server's web port presents.
func presentedLeaf(ip, webPort string) (*x509.Certificate, error) {
	port := webPort
	if port == "" {
		port = "443"
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	//nolint:gosec // only reads the presented certificate, checked against a CA by the caller.
	c, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort(ip, port), &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
	if err != nil {
		return nil, fmt.Errorf("cannot reach the server at %s: %w", net.JoinHostPort(ip, port), err)
	}
	defer func() { _ = c.Close() }()
	certs := c.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("the server presented no certificate")
	}
	return certs[0], nil
}

// readCAText accepts a CA as PEM text or base64 DER (what the page sends for
// a picked file).
func readCAText(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "-----BEGIN") {
		if raw, err := base64.StdEncoding.DecodeString(text); err == nil {
			if !bytes.Contains(raw, []byte("-----BEGIN")) {
				return parseCACert(raw)
			}
			text = string(raw)
		}
	}
	return parseCACert([]byte(text))
}

// gatewayName is the name every gateway's certificate carries: the game's
// sign-in host. A web port that presents something else is not a gateway.
const gatewayName = "profile-api.prod.greybox.sixfoot.live"

// gatewayPort finds the web port when the player typed none: 443, else 8443
// (the port the host guide uses when 443 is taken by something else).
func gatewayPort(ip string) string {
	for _, port := range []string{"443", "8443"} {
		d := &net.Dialer{Timeout: 5 * time.Second}
		//nolint:gosec // only reads the presented certificate's name.
		c, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort(ip, port), &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
		if err != nil {
			continue
		}
		certs := c.ConnectionState().PeerCertificates
		_ = c.Close()
		if len(certs) > 0 && certs[0].VerifyHostname(gatewayName) == nil {
			if port == "443" {
				return ""
			}
			return port
		}
	}
	return ""
}

// applySavedServer runs at start-up, after loadConfig: the window's choice,
// or the default when that server cannot be reached right now.
func applySavedServer(exeDir string, cfg Config) (Config, error) {
	baseConfig = cfg
	servers = loadServerList(cfg.ServerListURL)
	settings := loadSettings()
	if settings.Server != "" {
		if choice, ok := findServer(settings, settings.Server); ok {
			picked, err := selectServer(exeDir, choice)
			if err == nil {
				return picked, nil
			}
			fmt.Printf("[!] %s: %v -- using the default server for now.\n", choice.Name, err)
		} else {
			fmt.Printf("[!] The chosen server %q is no longer offered -- using the default server.\n", settings.Server)
		}
	}
	return applyFallbackServer(exeDir, cfg)
}

// applyFallbackServer is the first listed server when nothing is built in,
// else the default.
func applyFallbackServer(exeDir string, cfg Config) (Config, error) {
	if defaultUnset() && len(servers.Servers) > 0 {
		picked, err := selectServer(exeDir, listedChoice(servers.Servers[0]))
		if err == nil {
			return picked, nil
		}
		fmt.Printf("[!] %s: %v\n", servers.Servers[0].Name, err)
	}
	credentialServer, currentServerName = "", "Default server"
	return cfg, runMachineSetup(exeDir, &cfg)
}

// ---- launcher window actions ---------------------------------------------------

func (a *launcherAPI) serverInfo() map[string]any {
	settings := loadSettings()
	current := credentialServer // key of the server in use; "" = default
	list := []map[string]any{}
	for _, s := range serverChoices(settings) {
		addr := s.displayAddress()
		selected := s.key() == current
		switch s.Kind {
		case serverKindDefault:
			if defaultUnset() {
				continue // nothing built in: the player picks a server instead
			}
			addr = baseConfig.Server
			if addr == "" {
				addr = baseConfig.GatewayIP
			}
		case serverKindLocal:
			if !selected {
				continue // listed once picked (typing localhost / 127.0.0.1)
			}
		}
		list = append(list, map[string]any{"id": s.id(), "name": s.Name, "description": s.Description,
			"address": addr, "kind": s.Kind, "selected": selected})
	}
	return map[string]any{"list": list, "current": currentServerName,
		"unset": current == "" && defaultUnset(), "source": servers.Source}
}

// defaultUnset: no server built in or in dn-launcher.json, only the old
// built-in gateway address. The skins then ask for a server first.
func defaultUnset() bool {
	return baseConfig.Server == "" && baseConfig.GatewayIP == defaultConfig().GatewayIP
}

// UseServer switches to a listed server (id "" = the default).
func (a *launcherAPI) UseServer(id string) map[string]any {
	a.netMu.Lock()
	defer a.netMu.Unlock()
	settings := loadSettings()
	choice, ok := findServer(settings, id)
	if !ok {
		return map[string]any{"ok": false, "error": "That server is not in the list."}
	}
	prevCfg, prevKey, prevName := a.config(), credentialServer, currentServerName
	cfg, err := selectServer(a.exeDir, choice)
	if err != nil {
		restore := prevCfg
		credentialServer, currentServerName = prevKey, prevName
		_ = runMachineSetup(a.exeDir, &restore)
		var need *needsCAError
		if errors.As(err, &need) {
			return map[string]any{"ok": false, "needs_ca": true, "id": choice.id(), "name": choice.Name, "error": capitalise(err.Error())}
		}
		return map[string]any{"ok": false, "error": capitalise(err.Error())}
	}
	if err := updateSettings(func(s *launcherSettings) bool { s.Server = choice.id(); return true }); err != nil {
		return map[string]any{"ok": false, "error": "Could not save the setting: " + err.Error()}
	}
	a.mu.Lock()
	a.cfg = cfg
	a.loadSaved()
	a.mu.Unlock()
	out := a.Init()
	out["ok"] = true
	return out
}

// AddServer saves a server typed by the player and switches to it. A server
// that cannot be reached is not kept.
func (a *launcherAPI) AddServer(name, address string) map[string]any {
	s, err := parseServerAddress(address)
	if err != nil {
		return map[string]any{"ok": false, "error": capitalise(err.Error())}
	}
	s.Name = strings.TrimSpace(name)
	if len([]rune(s.Name)) > 40 {
		s.Name = string([]rune(s.Name)[:40])
	}
	if s.Name == "" {
		s.Name = s.Address
	}
	if !strings.Contains(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(address), "https://"), "http://"), ":") {
		if ip, err := resolveServerIP(s.Address); err == nil {
			s.WebPort = gatewayPort(ip)
		}
	}
	settings := loadSettings()
	if _, exists := findServer(settings, s.id()); !exists {
		settings.Servers = append(settings.Servers, s)
		if err := saveSettings(settings); err != nil {
			return map[string]any{"ok": false, "error": "Could not save the server: " + err.Error()}
		}
	}
	r := a.UseServer(s.id())
	if r["ok"] != true && r["needs_ca"] != true {
		a.forgetServer(s.id())
	}
	return r
}

// SetServerCA takes the CA for a listed server that does not hand its own out
// (PEM text or a base64 file), keeps it only if it really signed the
// certificate the server presents, then switches to the server -- which shows
// the fingerprint for the player to confirm, as for any other server.
func (a *launcherAPI) SetServerCA(id, text string) map[string]any {
	choice, ok := findServer(loadSettings(), id)
	if !ok || choice.Kind == serverKindDefault {
		return map[string]any{"ok": false, "needs_ca": true, "id": id, "error": "That server is not in the list."}
	}
	fail := func(msg string) map[string]any {
		return map[string]any{"ok": false, "needs_ca": true, "id": id, "name": choice.Name, "error": msg}
	}
	der, err := readCAText(text)
	if err != nil {
		return fail("That is not a certificate file: " + err.Error())
	}
	ip, err := resolveServerIP(choice.Address)
	if err != nil {
		return fail(capitalise(err.Error()))
	}
	leaf, err := presentedLeaf(ip, choice.WebPort)
	if err != nil {
		return fail(capitalise(err.Error()))
	}
	ca, _ := x509.ParseCertificate(der)
	if ca == nil || leaf.CheckSignatureFrom(ca) != nil {
		return fail("That certificate is not the one this server uses.")
	}
	f := choice.caFile()
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return fail(err.Error())
	}
	if err := os.WriteFile(f, der, 0o600); err != nil {
		return fail(err.Error())
	}
	r := a.UseServer(id)
	if r["ok"] != true {
		_ = os.Remove(f)
	}
	return r
}

// RemoveServer drops a saved server (not Default or This PC) and its CA file;
// removing the one in use switches back to the default.
func (a *launcherAPI) RemoveServer(id string) map[string]any {
	settings := loadSettings()
	s, ok := findServer(settings, id)
	if !ok || s.Kind != serverKindCustom {
		return map[string]any{"ok": false, "error": "That server cannot be removed."}
	}
	inUse := s.key() == credentialServer
	a.forgetServer(id)
	_ = os.Remove(s.caFile())
	if inUse {
		return a.UseServer("")
	}
	out := a.Init()
	out["ok"] = true
	return out
}

func (a *launcherAPI) forgetServer(id string) {
	settings := loadSettings()
	kept := settings.Servers[:0]
	for _, s := range settings.Servers {
		if s.id() != id {
			kept = append(kept, s)
		}
	}
	settings.Servers = kept
	_ = saveSettings(settings)
}

// FinishSetup records that the setup bunny has been through (or skipped).
func (a *launcherAPI) FinishSetup() bool {
	settings := loadSettings()
	settings.SetupDone = true
	return saveSettings(settings) == nil
}

func (a *launcherAPI) OpenHostGuide() bool {
	openBrowser(hostGuideURL)
	return true
}
