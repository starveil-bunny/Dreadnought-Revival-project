//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Account sign-in.
//
// The launcher used to have no notion of an account at all. It derived an id
// from the machine and user, hashed it into a fake Steam ticket, and the auth
// server auto-registered whatever it had not seen before. That works for one
// person on one machine and fails everywhere else: the id cannot be carried to
// another PC, two people on one PC share one save, and anything that perturbs
// the derivation silently strands the old account. auth.db has seven
// auto-generated player_XXXXXXXX rows from exactly that.
//
// A real account fixes it at the source: the server already stores a unique
// username and email with a bcrypt password, and issues the same JWT either
// way. The derived-identity path stays as a fallback so existing installs keep
// their account until they choose to sign in.

const credentialFileName = "account.json"

// storedCredentials is what persists between launches: the token and who it
// belongs to, and the password only when the player ticked "Remember me"
// (CHANGED 2026-11-14; before, it was never kept). The token lasts 24 hours
// (auth-server handlers.go, jwt.Issue), so without the password the player
// signs in again every day; with it the launcher signs in again by itself
// (renewCredentials). The blob is DPAPI-encrypted, so it is readable only by
// this Windows user.
type storedCredentials struct {
	Identifier string `json:"identifier"` // email or username, for display and re-login
	Username   string `json:"username"`
	UserID     string `json:"user_id"`
	Token      string `json:"token"`
	IssuedAt   string `json:"issued_at"`
	Password   string `json:"password,omitempty"` // only with "Remember me"
}

// renewCredentials signs in again with a remembered password and saves the
// new token. The password stays remembered.
func renewCredentials(authURL string, old storedCredentials) (storedCredentials, error) {
	if old.Identifier == "" || old.Password == "" {
		return storedCredentials{}, errors.New("no remembered password")
	}
	creds, err := loginAccount(authURL, old.Identifier, old.Password)
	if err != nil {
		return storedCredentials{}, err
	}
	creds.Password = old.Password
	if err := saveCredentials(creds); err != nil {
		fmt.Printf("[!] Could not remember this sign-in (%v)\n", err)
	}
	return creds, nil
}

// unreachable reports whether a sign-in failed before the server answered
// (no network, server down), as opposed to the server refusing it.
func unreachable(err error) bool {
	var ue *url.Error
	return errors.As(err, &ue)
}

// credentialServer is the filename-safe key of the server picked in the
// launcher window; empty for the default server (account.json, as before).
var credentialServer string

func credentialPath() (string, error) {
	appData := os.Getenv("LOCALAPPDATA")
	if appData == "" {
		appData = os.TempDir()
	}
	dir := filepath.Join(appData, "DreadnoughtPS")
	//nolint:gosec // Confined to this user's private launcher directory.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create account directory: %w", err)
	}
	if credentialServer != "" {
		// A server picked in the launcher window keeps its own sign-in:
		// accounts live on the server (servers_windows.go).
		return filepath.Join(dir, "account-"+credentialServer+".json"), nil
	}
	return filepath.Join(dir, credentialFileName), nil
}

func loadCredentials() (storedCredentials, bool) {
	path, err := credentialPath()
	if err != nil {
		return storedCredentials{}, false
	}
	//nolint:gosec // Path is the launcher's own private credential file.
	blob, err := os.ReadFile(path)
	if err != nil {
		return storedCredentials{}, false
	}
	plain, err := dpapiDecrypt(blob)
	if err != nil {
		// Written by another Windows user, or the profile was rebuilt. Not an
		// error worth failing the launch over -- sign in again.
		return storedCredentials{}, false
	}
	var creds storedCredentials
	if json.Unmarshal(plain, &creds) != nil || creds.Token == "" {
		return storedCredentials{}, false
	}
	return creds, true
}

func saveCredentials(creds storedCredentials) error {
	path, err := credentialPath()
	if err != nil {
		return err
	}
	plain, err := json.Marshal(creds)
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	blob, err := dpapiEncrypt(plain)
	if err != nil {
		return fmt.Errorf("DPAPI encrypt credentials: %w", err)
	}
	//nolint:gosec // 0600 under the user's own LOCALAPPDATA.
	return os.WriteFile(path, blob, 0o600)
}

func clearCredentials() {
	if path, err := credentialPath(); err == nil {
		_ = os.Remove(path)
	}
}

// authBaseURL turns the configured auth endpoint into a base we can hang
// /register off. The config points at ".../auth/", which is the login route
// itself, so trailing path elements are trimmed rather than appended to.
func authBaseURL(authURL string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(authURL), "/")
	return trimmed
}

// launcherHTTPClient returns the launcher's shared HTTP client.
//
// It is built once per server configuration and reused: the transport captures
// serverDialIP, serverWebPort and serverCAPool when it is constructed, so a
// cached client has to go when UseServer swaps them -- and only then. The old
// version built a fresh &http.Client and transport per request, which meant
// every call paid a full TCP + TLS handshake: through the relay that is ~245 ms
// against ~87 ms on a reused connection (measured 2026-10-17; see the ping note
// in skins_windows.go Live).
func launcherHTTPClient() *http.Client {
	key := fmt.Sprintf("%s|%v|%s|%p", dialIP(), serverConfigured, serverWebPort, serverCAPool)
	launcherClientMu.Lock()
	defer launcherClientMu.Unlock()
	if launcherClient != nil && launcherClientKey == key {
		return launcherClient
	}
	if launcherClient != nil {
		if t, ok := launcherClient.Transport.(*http.Transport); ok {
			t.CloseIdleConnections() // the previous server's pooled connections
		}
	}
	launcherClient = &http.Client{
		Timeout:   30 * time.Second,
		Transport: launcherTransport(),
	}
	launcherClientKey = key
	return launcherClient
}

var (
	launcherClientMu  sync.Mutex
	launcherClient    *http.Client
	launcherClientKey string
)

// registerAccount creates an account. The server requires a username, an email
// and at least six characters of password, and answers 409 if either unique
// column is taken.
func registerAccount(authURL, username, email, password string) error {
	body, err := json.Marshal(map[string]string{
		"username": username,
		"email":    email,
		"password": password,
	})
	if err != nil {
		return fmt.Errorf("marshal registration: %w", err)
	}

	endpoint := authBaseURL(authURL) + "/register"
	resp, err := launcherHTTPClient().Post(endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("contact %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusCreated:
		return nil
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("that username or email is already registered")
	case resp.StatusCode >= 400:
		return fmt.Errorf("%s", serverMessage(payload, fmt.Sprintf("registration failed (HTTP %d)", resp.StatusCode)))
	}
	return nil
}

// Password reset by email (auth-server handlers/email_reset.go): the server
// mails an 8-digit code to the account's address, which then sets a new
// password. Both answer with a message to show; the first says the same
// whether or not an account uses the address.

// requestPasswordResetCode asks the server to mail a reset code.
func requestPasswordResetCode(authURL, email string) (string, error) {
	return postAuthJSON(authBaseURL(authURL)+"/password/forgot", map[string]string{"email": email},
		"If an account uses that address, a code is on its way.")
}

// resetPasswordWithCode sets a new password with a mailed code.
func resetPasswordWithCode(authURL, email, code, password string) (string, error) {
	return postAuthJSON(authBaseURL(authURL)+"/password/reset",
		map[string]string{"email": email, "code": code, "password": password},
		"Your password is changed. Sign in with the new one.")
}

// postAuthJSON posts body and returns the server's message (or okText).
func postAuthJSON(endpoint string, body map[string]string, okText string) (string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	resp, err := launcherHTTPClient().Post(endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("could not reach the server (%v)", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("%s", serverMessage(payload, fmt.Sprintf("the server answered HTTP %d", resp.StatusCode)))
	}
	return serverMessage(payload, okText), nil
}

// loginAccount exchanges an identifier and password for a JWT. The identifier
// may be the email or the username -- the server accepts either.
func loginAccount(authURL, identifier, password string) (storedCredentials, error) {
	form := url.Values{}
	form.Set("grant_type", "password")
	form.Set("username", identifier)
	form.Set("password", password)

	endpoint := authBaseURL(authURL) + "/"
	resp, err := launcherHTTPClient().Post(endpoint, "application/x-www-form-urlencoded",
		strings.NewReader(form.Encode()))
	if err != nil {
		return storedCredentials{}, fmt.Errorf("contact %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode >= 500:
		// The server (or the gateway in front of it) failed: not the password
		// (audit 2026-11-17: a 502 read "incorrect email or password").
		return storedCredentials{}, fmt.Errorf("the server could not sign you in right now (HTTP %d); try again in a minute", resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		return storedCredentials{}, errors.New("too many sign-in attempts; wait a minute and try again")
	case resp.StatusCode >= 400:
		return storedCredentials{}, fmt.Errorf("%s", serverMessage(payload, "incorrect email or password"))
	}

	// The password grant answers with the plain Greybox object rather than the
	// JSON-RPC envelope the Steam-ticket path uses.
	var user userObj
	if err := json.Unmarshal(payload, &user); err != nil {
		return storedCredentials{}, fmt.Errorf("could not read the sign-in response: %w", err)
	}
	token := firstNonEmpty(user.JWT, user.AccessToken, user.Token)
	if token == "" {
		// Fall back to the enveloped shape in case the server wrapped it.
		var enveloped authResponse
		if json.Unmarshal(payload, &enveloped) == nil && len(enveloped.Result) >= 2 {
			var inner userObj
			if json.Unmarshal(enveloped.Result[1], &inner) == nil {
				token = firstNonEmpty(inner.JWT, inner.AccessToken, inner.Token)
				user = inner
			}
		}
	}
	if token == "" {
		return storedCredentials{}, fmt.Errorf("the server did not return a session token")
	}

	return storedCredentials{
		Identifier: identifier,
		Username:   user.Username,
		UserID:     user.UserID,
		Token:      token,
		IssuedAt:   time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// serverMessage digs a human-readable reason out of an error body, falling back
// to the supplied default when the shape is unfamiliar.
func serverMessage(payload []byte, fallback string) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(payload, &body) == nil {
		if body.Error.Message != "" {
			return body.Error.Message
		}
		if body.Message != "" {
			return body.Message
		}
	}
	return fallback
}

// launcherTokenExpired reports whether a stored JWT is past (or within a minute
// of) its expiry.
//
// The launcher cannot VERIFY the token -- it has no signing secret -- but it can
// read the claim, and that is enough to decide whether reusing it is pointless.
// A malformed or claim-less token counts as expired: if we cannot tell when it
// dies, re-authenticating is the safe answer.
//
// This exists because the saved-credentials path reused creds.Token verbatim, so
// once that token aged out every launcher restart rewrote the SAME dead token to
// the registry. The game then failed with an opaque "Could not create session.
// Error Code: 401" and restarting the launcher -- the obvious remedy -- changed
// nothing.
func launcherTokenExpired(token string) bool {
	const skew = time.Minute

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return true
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return true
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return true
	}
	return time.Now().Add(skew).After(time.Unix(claims.Exp, 0))
}
