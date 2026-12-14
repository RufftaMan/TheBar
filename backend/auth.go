package main

// Single-password auth. Kept self-contained so it can later be swapped for
// proper SSO without touching the rest of the app.
//
// First run: no password exists yet and the web UI offers a setup screen
// (only reachable from the local network, see setupBlockedReason). Afterwards
// the password can be changed from the settings, or on the server with
// `thebar passwd`. THEBAR_PASSWORD in the environment overrides everything.
//
// A session is a random cookie plus a random token, listed on the server (see
// sessions.go). Cookies aren't separated by port, so every other web app on the
// same address receives ours; that is why the API also wants the token, which
// the browser keeps in localStorage (separate per port). The token is only ever
// handed out in reply to a password. Changing the password ends all sessions.

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

const (
	cookieName     = "thebar_session"
	sessionLife    = 30 * 24 * time.Hour
	minPasswordLen = 8
	maxPasswordLen = 72 // bcrypt only looks at the first 72 bytes
	tokenHeader    = "X-TheBar"
)

// loginFailDelay slows down guessing; tests shorten it.
var loginFailDelay = time.Second

// sessionRecheck is how often an open stream makes sure its session still
// exists (logout is noticed at once; this catches `thebar passwd` and expiry).
var sessionRecheck = 10 * time.Second

type Auth struct {
	disabled     bool
	plain        string // THEBAR_PASSWORD, if set
	hashPath     string
	secret       []byte
	sessions     *Sessions
	allowedHosts map[string]bool // extra host names accepted during first-run setup

	pwMu     sync.Mutex // serialises setup and password changes
	mu       sync.Mutex
	failures map[string][]time.Time
}

func NewAuth(dataDir string) (*Auth, error) {
	a := &Auth{
		disabled:     strings.EqualFold(os.Getenv("THEBAR_AUTH"), "off"),
		plain:        os.Getenv("THEBAR_PASSWORD"),
		hashPath:     filepath.Join(dataDir, "password.hash"),
		failures:     map[string][]time.Time{},
		allowedHosts: map[string]bool{},
	}
	for _, h := range strings.Split(os.Getenv("THEBAR_ALLOWED_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			a.allowedHosts[h] = true
		}
	}
	// older versions generated a password and left it in a file: don't keep it around
	os.Remove(filepath.Join(dataDir, "initial-password.txt"))

	secPath := filepath.Join(dataDir, "secret.key")
	sec, err := os.ReadFile(secPath)
	if err != nil || len(sec) < 32 {
		sec = make([]byte, 32)
		if _, err := rand.Read(sec); err != nil {
			return nil, err
		}
		if err := os.WriteFile(secPath, sec, 0o600); err != nil {
			return nil, err
		}
	}
	a.secret = sec
	a.sessions = NewSessions(filepath.Join(dataDir, "sessions.json"))
	switch {
	case a.disabled:
		log.Printf("WARNING: authentication is disabled (THEBAR_AUTH=off)")
	case !a.Configured():
		log.Printf("TheBar isn't set up yet: open it in a browser on your local network to choose a password " +
			"(or run: docker exec -it thebar thebar passwd)")
	}
	return a, nil
}

// Configured tells whether a password exists (or auth is off / set by env).
func (a *Auth) Configured() bool {
	if a.disabled || a.plain != "" {
		return true
	}
	b, err := os.ReadFile(a.hashPath)
	return err == nil && len(strings.TrimSpace(string(b))) > 0
}

// ManagedByEnv is true when THEBAR_PASSWORD decides the password.
func (a *Auth) ManagedByEnv() bool { return a.plain != "" }

func validatePassword(pw string) error {
	switch {
	case len(pw) < minPasswordLen:
		return fmt.Errorf("The password must be at least %d characters long.", minPasswordLen)
	case len(pw) > maxPasswordLen:
		return fmt.Errorf("The password can be at most %d bytes long.", maxPasswordLen)
	}
	return nil
}

func writePasswordHash(path, pw string) error {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, h, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// fingerprint identifies the current password without revealing it. It's keyed,
// because it ends up in the session list on disk.
func (a *Auth) fingerprint() string {
	src := []byte(a.plain)
	if a.plain == "" {
		src, _ = os.ReadFile(a.hashPath)
	}
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte("password|"))
	m.Write(src)
	return hex.EncodeToString(m.Sum(nil)[:16])
}

func (a *Auth) check(pw string) bool {
	if a.plain != "" {
		return subtle.ConstantTimeCompare([]byte(pw), []byte(a.plain)) == 1
	}
	h, err := os.ReadFile(a.hashPath) // read each time so `thebar passwd` applies without restart
	if err != nil {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(strings.TrimSpace(string(h))), []byte(pw)) == nil
}

// session finds the session of the request's cookie. A cookie alone proves
// little: it's enough for logos, never for the API.
func (a *Auth) session(r *http.Request) (cookie string, s session, ok bool) {
	if !a.Configured() {
		return "", s, false
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", s, false
	}
	s, ok = a.sessions.Get(c.Value)
	if !ok || s.Pass != a.fingerprint() {
		return "", session{}, false
	}
	return c.Value, s, true
}

// CookieValid is for requests that can't carry the token (images).
func (a *Auth) CookieValid(r *http.Request) bool {
	if a.disabled {
		return true
	}
	_, _, ok := a.session(r)
	return ok
}

// Watch returns the request's context, cancelled as soon as its session ends,
// so that long-running streams don't outlive a logout.
func (a *Auth) Watch(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	if a.disabled {
		return ctx, cancel
	}
	go func() {
		t := time.NewTicker(sessionRecheck)
		defer t.Stop()
		for {
			ended := a.sessions.Ended() // before looking, so nothing slips through
			if _, _, ok := a.session(r); !ok {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ended:
			case <-t.C:
			}
		}
	}()
	return ctx, cancel
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

// logIn opens a new session and answers with its token. Only call this after
// the request has proved it knows the password.
func (a *Auth) logIn(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.sessions.Remove(c.Value) // this browser's previous session
	}
	expires := time.Now().Add(sessionLife)
	cookie, token, err := a.sessions.Open(a.fingerprint(), expires)
	if err != nil {
		log.Printf("open session: %v", err)
		jsonError(w, 500, "Could not save the session.")
		return
	}
	setSessionCookie(w, r, cookie, expires)
	writeJSON(w, map[string]any{"ok": true, "token": token})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tooManyFailures reports whether this client has used up its attempts.
func (a *Auth) tooManyFailures(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	var recent []time.Time
	for _, t := range a.failures[ip] {
		if time.Since(t) < 15*time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(a.failures, ip)
	} else {
		a.failures[ip] = recent
	}
	return len(recent) >= 10
}

func (a *Auth) recordFailure(ip string) {
	a.mu.Lock()
	a.failures[ip] = append(a.failures[ip], time.Now())
	a.mu.Unlock()
	time.Sleep(loginFailDelay)
}

func (a *Auth) clearFailures(ip string) {
	a.mu.Lock()
	delete(a.failures, ip)
	a.mu.Unlock()
}

func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.Configured() {
		jsonError(w, 409, "TheBar isn't set up yet.")
		return
	}
	ip := clientIP(r)
	if a.tooManyFailures(ip) {
		jsonError(w, 429, "Too many attempts. Try again in a few minutes.")
		return
	}
	var body struct{ Password string }
	if err := readJSON(r, &body); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if !a.check(body.Password) {
		a.recordFailure(ip)
		jsonError(w, 401, "Wrong password")
		return
	}
	a.clearFailures(ip)
	a.logIn(w, r)
}

// HandleLogout ends this session on the server.
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		if err := a.sessions.Remove(c.Value); err != nil {
			log.Printf("logout: %v", err)
		}
	}
	loggedOut(w)
}

// HandleLogoutEverywhere ends all sessions, this one included.
func (a *Auth) HandleLogoutEverywhere(w http.ResponseWriter, r *http.Request) {
	if err := a.sessions.Clear(); err != nil {
		// gone from memory, but the file would bring them back after a restart
		log.Printf("logout everywhere: %v", err)
		jsonError(w, 500, "Could not save the session list.")
		return
	}
	log.Printf("All sessions ended from %s", clientIP(r))
	loggedOut(w)
}

func loggedOut(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, map[string]bool{"ok": true})
}

// HandleSetup lets the first visitor choose the password.
func (a *Auth) HandleSetup(w http.ResponseWriter, r *http.Request) {
	if a.Configured() {
		jsonError(w, 409, "TheBar is already set up.")
		return
	}
	if reason := a.setupBlockedReason(r); reason != "" {
		jsonError(w, 403, reason)
		return
	}
	ip := clientIP(r)
	if a.tooManyFailures(ip) {
		jsonError(w, 429, "Too many attempts. Try again in a few minutes.")
		return
	}
	var body struct{ Password string }
	if err := readJSON(r, &body); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if err := validatePassword(body.Password); err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	a.pwMu.Lock()
	defer a.pwMu.Unlock()
	if a.Configured() { // somebody else was faster
		jsonError(w, 409, "TheBar is already set up.")
		return
	}
	if err := writePasswordHash(a.hashPath, body.Password); err != nil {
		log.Printf("setup: %v", err)
		jsonError(w, 500, "Could not save the password.")
		return
	}
	log.Printf("Password set up from %s", ip)
	a.logIn(w, r)
}

// HandleChangePassword changes the password for a logged-in user. Every session
// ends; this browser gets a new one.
func (a *Auth) HandleChangePassword(w http.ResponseWriter, r *http.Request) {
	switch {
	case a.disabled:
		jsonError(w, 409, "Authentication is turned off.")
		return
	case a.plain != "":
		jsonError(w, 409, "The password is set by THEBAR_PASSWORD in the environment. Change it there.")
		return
	}
	ip := clientIP(r)
	if a.tooManyFailures(ip) {
		jsonError(w, 429, "Too many attempts. Try again in a few minutes.")
		return
	}
	var body struct{ Current, Next string }
	if err := readJSON(r, &body); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if err := validatePassword(body.Next); err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	a.pwMu.Lock()
	defer a.pwMu.Unlock()
	if !a.check(body.Current) {
		a.recordFailure(ip)
		// not 401: that means "not logged in" and makes the web app reload
		jsonError(w, 403, "The current password is wrong.")
		return
	}
	if err := writePasswordHash(a.hashPath, body.Next); err != nil {
		log.Printf("change password: %v", err)
		jsonError(w, 500, "Could not save the password.")
		return
	}
	a.clearFailures(ip)
	log.Printf("Password changed from %s", ip)
	if err := a.sessions.Clear(); err != nil {
		log.Printf("change password: %v", err) // old sessions don't match the new password anyway
	}
	a.logIn(w, r)
}

// ---- first-run setup safety ----
//
// Whoever reaches the setup screen first chooses the password, so it's limited
// to what an owner at home looks like: a direct connection from the local
// network, addressed by IP or a local name. That keeps out the internet, a
// reverse proxy in front of TheBar, and DNS-rebinding web pages (which arrive
// under a public host name).

func (a *Auth) setupBlockedReason(r *http.Request) string {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip", "Forwarded"} {
		if r.Header.Get(h) != "" {
			return "First-time setup has to be done directly, not through a reverse proxy. Open TheBar by its IP address, e.g. http://192.168.1.10:8800."
		}
	}
	if !isLocalAddr(clientIP(r)) {
		return "First-time setup is only allowed from your local network."
	}
	if !a.isLocalHost(r.Host) {
		return "For the first-time setup, open TheBar by its IP address (e.g. http://192.168.1.10:8800) or a local name. " +
			"To allow another name, list it in THEBAR_ALLOWED_HOSTS."
	}
	return ""
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10") // Tailscale and carrier-grade NAT

func isLocalAddr(s string) bool {
	if i := strings.IndexByte(s, '%'); i >= 0 { // IPv6 zone
		s = s[:i]
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip)
}

func (a *Auth) isLocalHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true // typed as an IP address: not a name an attacker controls
	}
	if a.allowedHosts[host] || !strings.Contains(host, ".") {
		return true // "localhost", "server", ...
	}
	for _, suf := range []string{".local", ".lan", ".home", ".internal", ".localdomain", ".home.arpa", ".localhost"} {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	return false
}

// csrfGuard rejects cross-site requests: state-changing calls must carry a
// custom header (which browsers only send same-origin or after a CORS
// preflight we never grant) and must not be flagged cross-site by the browser.
// It guards the requests made without a session: login and first-time setup.
func csrfGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if blocked(r) {
			jsonError(w, 403, "missing request header")
			return
		}
		next(w, r)
	}
}

func blocked(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false
	}
	return r.Header.Get(tokenHeader) == "" || r.Header.Get("Sec-Fetch-Site") == "cross-site"
}

// Middleware protects API routes. Every request, reading ones included, needs
// the session cookie and the matching token in a header. With the login turned
// off, state-changing requests still need the header (CSRF guard).
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.disabled {
			if blocked(r) {
				jsonError(w, 403, "missing request header")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		cookie, s, ok := a.session(r)
		if !ok || subtle.ConstantTimeCompare([]byte(hashSecret(r.Header.Get(tokenHeader))), []byte(s.Token)) != 1 {
			jsonError(w, 401, "login required")
			return
		}
		if blocked(r) {
			jsonError(w, 403, "cross-site request")
			return
		}
		// slide the session: refresh it when it's past half its life
		if time.Until(time.Unix(s.Expires, 0)) < sessionLife/2 {
			expires := time.Now().Add(sessionLife)
			a.sessions.Extend(cookie, expires)
			setSessionCookie(w, r, cookie, expires)
		}
		next.ServeHTTP(w, r)
	})
}

// cmdPasswd implements `thebar passwd`: sets (or resets) the password from the
// command line. Works for first-time setup too, and is the way back in when
// the password is forgotten.
func cmdPasswd(dataDir string) {
	read := func(prompt string) string {
		fmt.Fprint(os.Stderr, prompt)
		if term.IsTerminal(int(os.Stdin.Fd())) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				os.Exit(1)
			}
			return string(b)
		}
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			os.Exit(1)
		}
		return sc.Text()
	}
	pw := read("New password: ")
	if err := validatePassword(pw); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) && read("Repeat it: ") != pw {
		fmt.Fprintln(os.Stderr, "The two passwords don't match.")
		os.Exit(1)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := writePasswordHash(filepath.Join(dataDir, "password.hash"), pw); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Remove(filepath.Join(dataDir, "initial-password.txt"))
	fmt.Fprintln(os.Stderr, "Password updated. All existing sessions are logged out.")
	if os.Getenv("THEBAR_PASSWORD") != "" {
		fmt.Fprintln(os.Stderr, "Note: THEBAR_PASSWORD is set in the environment and takes precedence. Remove it to use this password.")
	}
}
