package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestApp is TheBar as main() wires it, against the fake Docker host.
func newTestApp(t *testing.T, env map[string]string) *App {
	t.Helper()
	d, _ := startFake(t)
	a := &App{self: "thebar", d: d}
	a.auth, _ = newAuth(t, env)
	dir := t.TempDir()
	a.hub = NewHub()
	a.inv = NewInventory(a.d, a.hub, a.self)
	a.stats = NewStats(a.d, a.inv, a.hub)
	a.host = NewHost(a.hub, "System=/")
	a.store = NewStore(dir)
	a.jobs = NewJobs(a.hub)
	a.compose = NewCompose(a.inv, a.jobs, dir)
	a.icons = NewIcons(dir, a.inv)
	a.proxy = NewProxy(a.inv)
	a.updates = NewUpdates(a.d, a.inv)
	a.updater = NewUpdater(a.d, a.inv, a.jobs, a.compose, a.updates, dir)
	a.inv.load(context.Background())
	a.static = map[string]*asset{"/index.html": {body: []byte("<html><!--INIT--></html>")}}
	return a
}

// The start page is fetched with nothing but the cookie, so it must not carry
// any of the dashboard's data.
func TestStartPageHoldsNoData(t *testing.T) {
	a := newTestApp(t, nil)
	h := a.routes()
	w := call(h, "POST", "/api/setup", `{"password":"first password"}`, lan, "192.168.1.10:8800", nil)
	l := loginFrom(w)
	page := call(h, "GET", "/", "", lan, "192.168.1.10:8800", nil, l.cookie).Body.String()
	if !strings.Contains(page, `"auth":false`) || strings.Contains(page, "radarr") || strings.Contains(page, "containers") || strings.Contains(page, l.token) {
		t.Fatalf("start page: %s", page)
	}
	if w := as(h, l, "GET", "/api/init", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "radarr") {
		t.Fatalf("init with the token: %d", w.Code)
	}
}

// Everything that answers with data wants the token, streams included.
func TestEveryAPIReadNeedsTheToken(t *testing.T) {
	a := newTestApp(t, nil)
	h := a.routes()
	l := loginFrom(call(h, "POST", "/api/setup", `{"password":"first password"}`, lan, "192.168.1.10:8800", nil))
	id := a.inv.Get("radarr").ID
	for _, path := range []string{
		"/api/init", "/api/events", "/api/containers/" + id + "/logs", "/api/compose/media",
		"/api/compose/media/backups", "/api/compose/media/backup/x", "/api/ports", "/api/icons", "/api/jobs",
	} {
		if w := call(h, "GET", path, "", lan, "192.168.1.10:8800", nil, l.cookie); w.Code != 401 {
			t.Errorf("GET %s with just the cookie: %d, want 401", path, w.Code)
		}
	}
}

func TestLogoutClosesOpenStreams(t *testing.T) {
	for _, path := range []string{"/api/events", "logs"} {
		t.Run(path, func(t *testing.T) {
			a := newTestApp(t, nil)
			h := a.routes()
			srv := httptest.NewServer(h)
			defer srv.Close()
			l := loginFrom(call(h, "POST", "/api/setup", `{"password":"first password"}`, lan, "192.168.1.10:8800", nil))
			if path == "logs" {
				path = "/api/containers/" + a.inv.Get("radarr").ID + "/logs"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+path, nil)
			req.Header.Set("X-TheBar", l.token)
			req.AddCookie(l.cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("open: %v %v", err, resp)
			}
			defer resp.Body.Close()
			r := bufio.NewReader(resp.Body)
			if _, err := r.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			as(h, l, "POST", "/api/logout", "")
			if _, err := io.ReadAll(r); err != nil {
				t.Fatalf("the stream stayed open after logout: %v", err)
			}
		})
	}
}
