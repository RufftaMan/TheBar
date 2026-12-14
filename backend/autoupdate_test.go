package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// pretend is a Docker host with one compose project, "shop", and the
// `docker compose` that acts on it.
type pretend struct {
	mu       sync.Mutex
	dir      string
	cs       []*hc
	local    map[string]string // image ref -> local image ID
	digests  map[string]string // image ID -> repo digest
	tags     map[string]string // extra tag (repo:tag) -> image ID
	registry map[string]string // image ref -> digest the registry serves
	config   map[string]any    // service -> its part of `compose config`
	hashes   map[string]string // service -> config hash
	commands []string          // compose subcommands and hook commands run
	fail     map[string]error  // compose subcommand -> make it fail
	onUp     func(c *hc)       // change a container as it is recreated
	onPull   func()            // runs before a pull
	removed  []string          // images deleted by ID

	imageLabels map[string]map[string]string // image ID -> labels built into it
}

type hc struct {
	id, name, service, image, imageID, state, health, hash, network string
	labels                                                          map[string]string
}

func newPretend(t *testing.T) *pretend {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services: {}\n"), 0o600)
	h := &pretend{
		dir: dir, local: map[string]string{}, digests: map[string]string{}, tags: map[string]string{},
		registry: map[string]string{}, config: map[string]any{}, hashes: map[string]string{}, fail: map[string]error{},
		imageLabels: map[string]map[string]string{},
	}
	h.add("web", "registry.test/web:latest")
	return h
}

func (h *pretend) add(service, image string) *hc {
	id := "sha256:" + service + "-v1"
	h.local[image], h.digests[id], h.registry[image] = id, "sha256:"+service+"-d1", "sha256:"+service+"-d1"
	h.config[service] = map[string]any{"image": image}
	h.hashes[service] = "hash-" + service
	c := &hc{id: service + "1", name: "shop-" + service + "-1", service: service, image: image, imageID: id,
		state: "running", hash: "hash-" + service, network: "shop_default", labels: map[string]string{}}
	h.cs = append(h.cs, c)
	return c
}

// publish makes the registry serve a new build of the service's image.
func (h *pretend) publish(service, version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.registry["registry.test/"+service+":latest"] = "sha256:" + service + "-" + version
}

func (h *pretend) get(service string) *hc {
	for _, c := range h.cs {
		if c.service == service {
			return c
		}
	}
	return nil
}

func (h *pretend) imageOf(service string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.get(service).imageID
}

func (h *pretend) ran() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.commands)
}

func (h *pretend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	labels := func(c *hc) map[string]string {
		l := map[string]string{
			"com.docker.compose.project":              "shop",
			"com.docker.compose.service":              c.service,
			"com.docker.compose.project.working_dir":  h.dir,
			"com.docker.compose.project.config_files": filepath.Join(h.dir, "docker-compose.yml"),
			"com.docker.compose.config-hash":          c.hash,
		}
		for k, v := range h.imageLabels[c.imageID] {
			if _, set := l[k]; !set {
				l[k] = v
			}
		}
		for k, v := range c.labels {
			l[k] = v
		}
		return l
	}
	p := r.URL.Path
	switch {
	case p == "/containers/json":
		out := []map[string]any{}
		for _, c := range h.cs {
			out = append(out, map[string]any{"Id": c.id, "Labels": labels(c)})
		}
		json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(p, "/containers/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(p, "/containers/"), "/")
		for _, c := range h.cs {
			if c.id != id {
				continue
			}
			if action != "json" {
				w.WriteHeader(204)
				return
			}
			state := map[string]any{"Status": c.state, "Running": c.state == "running", "StartedAt": "2026-01-01T00:00:00Z"}
			if c.health != "" {
				state["Health"] = map[string]string{"Status": c.health}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"Id": c.id, "Name": "/" + c.name, "Image": c.imageID, "State": state,
				"HostConfig": map[string]any{"NetworkMode": c.network},
				"Config":     map[string]any{"Image": c.image, "Labels": labels(c)},
			})
			return
		}
		http.NotFound(w, r)
	case strings.HasPrefix(p, "/distribution/"):
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/distribution/"), "/json")
		json.NewEncoder(w).Encode(map[string]any{"Descriptor": map[string]string{"digest": h.registry[ref]}})
	case strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/tag"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/tag")
		if h.digests[id] == "" {
			http.NotFound(w, r)
			return
		}
		h.tags[r.URL.Query().Get("repo")+":"+r.URL.Query().Get("tag")] = id
		w.WriteHeader(201)
	case strings.HasPrefix(p, "/images/") && r.Method == "DELETE":
		ref := strings.TrimPrefix(p, "/images/")
		if _, ok := h.tags[ref]; ok {
			delete(h.tags, ref)
		} else if h.digests[ref] != "" {
			delete(h.digests, ref)
			h.removed = append(h.removed, ref)
		} else {
			http.NotFound(w, r)
		}
	case strings.HasPrefix(p, "/images/"):
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		id := h.local[ref]
		if id == "" {
			id = h.tags[ref]
		}
		if id == "" && h.digests[ref] != "" {
			id = ref
		}
		if id == "" {
			http.NotFound(w, r)
			return
		}
		var names []string
		for name, x := range h.local {
			if x == id {
				names = append(names, name)
			}
		}
		for name, x := range h.tags {
			if x == id {
				names = append(names, name)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": map[string]any{"Labels": h.imageLabels[id]}, "RepoTags": names, "RepoDigests": []string{"registry.test/x@" + h.digests[id]}})
	default:
		http.NotFound(w, r)
	}
}

// output is `docker compose config`.
func (h *pretend) output(_ context.Context, s step) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.fail["config"]; err != nil {
		return "", err
	}
	if i := slices.Index(s.args, "--hash"); i >= 0 {
		var out strings.Builder
		hashes := maps.Clone(h.hashes)
		// further -f files are overrides: what they set becomes part of the hash
		for i, a := range s.args {
			if a != "-f" || strings.HasSuffix(s.args[i+1], "docker-compose.yml") {
				continue
			}
			var over struct{ Services map[string]map[string]string }
			b, _ := os.ReadFile(s.args[i+1])
			if err := json.Unmarshal(b, &over); err != nil {
				return "", err
			}
			for service, set := range over.Services {
				hashes[service] += "@" + set["network_mode"]
			}
		}
		for service, hash := range hashes {
			if s.args[i+1] == "*" || s.args[i+1] == service {
				fmt.Fprintf(&out, "%s %s\n", service, hash)
			}
		}
		return out.String(), nil
	}
	b, err := json.Marshal(map[string]any{"services": h.config})
	return string(b), err
}

// exec runs the commands of a job: compose is pretended, the shell is real.
func (h *pretend) exec(ctx context.Context, s step, line func(string)) error {
	if s.args[0] == "sh" {
		h.mu.Lock()
		h.commands = append(h.commands, "sh "+s.args[2])
		h.mu.Unlock()
		return execStep(ctx, s, line)
	}
	if s.args[1] == "image" {
		return nil // prune
	}
	i := slices.IndexFunc(s.args, func(a string) bool { return a == "pull" || a == "up" || a == "restart" })
	sub, rest := s.args[i], s.args[i+1:]
	if sub == "pull" && h.onPull != nil {
		h.onPull()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commands = append(h.commands, strings.Join(s.args[i:], " "))
	if err := h.fail[sub]; err != nil {
		return err
	}
	for _, c := range h.cs {
		if !slices.Contains(rest, c.service) {
			continue
		}
		switch sub {
		case "pull":
			if d := h.registry[c.image]; h.digests[h.local[c.image]] != d {
				id := "sha256:image-of-" + strings.TrimPrefix(d, "sha256:")
				h.local[c.image], h.digests[id] = id, d
			}
		case "up":
			if c.imageID != h.local[c.image] {
				c.imageID = h.local[c.image]
				c.id += "n"
			}
			c.state = "running"
			if h.onUp != nil {
				h.onUp(c)
			}
		}
	}
	return nil
}

// rig is TheBar's updater on that host, with a settable clock (zero: real time).
type rig struct {
	*App
	h     *pretend
	clock time.Time
}

func newRig(t *testing.T, h *pretend) *rig {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	a := &App{self: "thebar", d: &Docker{http: &http.Client{Transport: &http.Transport{DialContext: dial}}}}
	a.auth, _ = newAuth(t, nil)
	dir := t.TempDir()
	a.hub = NewHub()
	a.inv = NewInventory(a.d, a.hub, a.self)
	a.stats = NewStats(a.d, a.inv, a.hub)
	a.host = NewHost(a.hub, "System=/")
	a.store = NewStore(dir)
	a.jobs = NewJobs(a.hub)
	a.jobs.exec = h.exec
	a.compose = NewCompose(a.inv, a.jobs, dir)
	a.compose.output = h.output
	a.icons = NewIcons(dir, a.inv)
	a.proxy = NewProxy(a.inv)
	a.updates = NewUpdates(a.d, a.inv)
	a.updater = NewUpdater(a.d, a.inv, a.jobs, a.compose, a.updates, dir)
	a.static = map[string]*asset{}
	r := &rig{App: a, h: h}
	u := a.updater
	u.poll, u.settle, u.healthTimeout, u.hookTimeout = time.Millisecond, 5*time.Millisecond, 200*time.Millisecond, 5*time.Second
	u.now = func() time.Time {
		if r.clock.IsZero() {
			return time.Now()
		}
		return r.clock
	}
	return r
}

// later moves the clock forward.
func (r *rig) later(d time.Duration) { r.clock = r.updater.now().Add(d) }

// scan is what TheBar does on its own between updates.
func (r *rig) scan() {
	ctx := context.Background()
	r.inv.load(ctx)
	for _, p := range r.compose.Projects() {
		r.compose.computeDrift(ctx, p)
	}
	r.updates.check(ctx, true)
}

// enable switches automatic updates on, at any time of day, without waiting.
func (r *rig) enable(t *testing.T, waitDays int) {
	t.Helper()
	if err := r.updater.store.SetGlobal(true, "00:00", "00:00", waitDays); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) set(t *testing.T, service string, v ServiceUpdate) {
	t.Helper()
	if err := r.updater.store.SetService("shop/"+service, v); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) pass() {
	r.updater.pass(context.Background())
	r.scan()
}

func (r *rig) last(t *testing.T) HistoryEntry {
	t.Helper()
	h := r.updater.store.History(1)
	if len(h) == 0 {
		t.Fatal("no history")
	}
	return h[0]
}

// manual presses the Update button and waits for the job.
func (r *rig) manual(t *testing.T, services ...string) Job {
	t.Helper()
	job, err := r.updater.Manual("shop", services)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		for _, j := range r.jobs.List() {
			if j.ID == job.ID && j.State != "running" {
				r.scan()
				return j
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job didn't finish")
	return Job{}
}

const (
	webV1 = "sha256:web-v1"
	webV2 = "sha256:image-of-web-v2"
	webV3 = "sha256:image-of-web-v3"
)

// ready is a host with a new image for web and automatic updates switched on.
func ready(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, newPretend(t))
	r.enable(t, 0)
	r.set(t, "web", ServiceUpdate{Mode: modeAuto})
	r.h.publish("web", "v2")
	r.scan()
	return r
}

func TestAutomaticUpdate(t *testing.T) {
	r := ready(t)
	r.h.add("db", "registry.test/db:latest")
	r.scan()
	r.pass()
	if got := r.h.imageOf("web"); got != webV2 {
		t.Fatalf("web runs %s", got)
	}
	if got, want := r.h.ran(), []string{"pull web", "up -d --no-deps web"}; !slices.Equal(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	if got := r.h.tags[previousRepo("shop", "web")+":previous"]; got != webV1 {
		t.Fatalf("previous image: %q", got)
	}
	if len(r.h.tags) != 1 {
		t.Fatalf("leftover tags: %v", r.h.tags)
	}
	if e := r.last(t); e.Result != "ok" || e.Trigger != "auto" || e.From != "web-v1" || e.Service != "web" {
		t.Fatalf("history: %+v", e)
	}
}

func TestOnlyTheOptedInServicesAreUpdated(t *testing.T) {
	cases := []struct {
		name           string
		mode           string // set in the web page
		composeLabel   string
		containerLabel string // may come from the image
		enabled, want  bool
	}{
		{"default is notify", "", "", "", true, false},
		{"compose label auto", "", "auto", "", true, true},
		{"web page auto", modeAuto, "", "", true, true},
		{"web page overrides label", modeNotify, "auto", "", true, false},
		{"web page off", modeOff, "auto", "", true, false},
		{"an image can't opt itself in", "", "", "auto", true, false},
		{"switched off altogether", modeAuto, "auto", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPretend(t)
			if tc.composeLabel != "" {
				h.config["web"].(map[string]any)["labels"] = map[string]string{"thebar.update": tc.composeLabel}
			}
			if tc.containerLabel != "" {
				h.get("web").labels["thebar.update"] = tc.containerLabel
			}
			r := newRig(t, h)
			r.updater.store.SetGlobal(tc.enabled, "00:00", "00:00", 0)
			r.set(t, "web", ServiceUpdate{Mode: tc.mode})
			h.publish("web", "v2")
			r.scan()
			r.pass()
			if got := h.imageOf("web") == webV2; got != tc.want {
				t.Fatalf("updated = %v, want %v (ran %q)", got, tc.want, h.ran())
			}
		})
	}
}

func TestWhatCannotBeUpdatedAutomatically(t *testing.T) {
	cfg := func(h *pretend) map[string]any { return h.config["web"].(map[string]any) }
	cases := []struct {
		name   string
		change func(r *rig)
		reason string // part of it; "" = gets updated
	}{
		{"all fine", func(r *rig) {}, ""},
		{"shares an ordinary network", func(r *rig) {
			c := r.h.add("db", "registry.test/db:latest")
			c.network = "shop_default"
			r.h.config["db"].(map[string]any)["network_mode"] = "bridge"
		}, ""},
		{"uses another network with the hash compose gives it", func(r *rig) {
			r.h.add("vpn", "registry.test/vpn:latest")
			cfg(r.h)["network_mode"] = "service:vpn"
			// what `up` labels the container with: the reference resolved
			r.h.get("web").hash = "hash-web@container:vpn1"
		}, ""},
		{"a service uses its network", func(r *rig) {
			r.h.add("sidecar", "registry.test/sidecar:latest")
			r.h.config["sidecar"].(map[string]any)["network_mode"] = "service:web"
		}, "sidecar uses its network"},
		{"a container uses its network", func(r *rig) {
			r.h.add("sidecar", "registry.test/sidecar:latest").network = "container:web1"
		}, "uses its network"},
		{"unapplied compose change", func(r *rig) { r.h.hashes["web"] = "something-else" }, "changes that aren't applied"},
		{"stopped", func(r *rig) { r.h.get("web").state = "exited" }, "isn't running"},
		{"built here", func(r *rig) { cfg(r.h)["build"] = map[string]any{"context": "."} }, "built from source"},
		{"never pulled", func(r *rig) { cfg(r.h)["pull_policy"] = "never" }, "pull_policy"},
		{"digest in compose file", func(r *rig) { cfg(r.h)["image"] = "registry.test/web@sha256:abc" }, "pinned"},
		{"no longer in the file", func(r *rig) { delete(r.h.config, "web") }, "no longer in the compose file"},
		{"compose files gone", func(r *rig) { os.Remove(filepath.Join(r.h.dir, "docker-compose.yml")) }, "compose files not found"},
		{"env file gone", func(r *rig) {
			r.h.get("web").labels["com.docker.compose.project.environment_file"] = filepath.Join(r.h.dir, "prod.env")
		}, "compose files not found"},
		{"TheBar itself", func(r *rig) { r.h.get("web").name = "thebar" }, "TheBar itself"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := ready(t)
			r.h.mu.Lock()
			tc.change(r)
			r.h.mu.Unlock()
			r.scan()
			var note string
			for _, c := range r.inv.List() {
				if c.Service == "web" {
					note = c.UpdateBlocked
				}
			}
			r.pass()
			updated := slices.Contains(r.h.ran(), "up -d --no-deps web")
			if tc.reason == "" {
				if !updated || note != "" {
					t.Fatalf("not updated (note %q, ran %q)", note, r.h.ran())
				}
				return
			}
			if updated || len(r.h.ran()) != 0 {
				t.Fatalf("must not be touched, ran %q", r.h.ran())
			}
			if !strings.Contains(note, tc.reason) {
				t.Fatalf("shown reason %q, want %q", note, tc.reason)
			}
		})
	}
}

// The reason must be checked again at the moment of updating: the web page's
// view of the compose files can be a while old.
func TestChangeSinceTheLastLookIsNoticed(t *testing.T) {
	r := ready(t)
	r.h.mu.Lock()
	r.h.hashes["web"] = "edited just now"
	r.h.mu.Unlock()
	r.updater.pass(context.Background())
	if ran := r.h.ran(); len(ran) != 0 {
		t.Fatalf("ran %q", ran)
	}
}

func TestWaitingForAnImageToAge(t *testing.T) {
	r := newRig(t, newPretend(t))
	r.enable(t, 3)
	r.set(t, "web", ServiceUpdate{Mode: modeAuto})
	r.scan()
	day := 24 * time.Hour
	start := time.Now()

	r.h.publish("web", "v2")
	r.scan()
	wait := r.inv.List()[0].UpdateWait
	if wait == nil || wait.Replaced != 0 || time.UnixMilli(wait.Due).Sub(start) < 3*day-time.Minute {
		t.Fatalf("waiting: %+v", wait)
	}
	r.clock = start.Add(2 * day)
	r.pass()
	if r.h.imageOf("web") != webV1 {
		t.Fatal("updated after 2 days of 3")
	}

	// a newer image arrives: the clock starts again
	time.Sleep(5 * time.Millisecond)
	r.h.publish("web", "v3")
	r.scan()
	seen, _ := r.updater.store.Seen("registry.test/web:latest")
	if seen.Replaced != 1 {
		t.Fatalf("replaced %d times, want 1", seen.Replaced)
	}
	if w := r.inv.List()[0].UpdateWait; w == nil || w.Replaced != 1 || w.Since > seen.FirstSeen {
		t.Fatalf("waiting: %+v", w)
	}
	// seeing the same image again doesn't restart it
	r.scan()
	if again, _ := r.updater.store.Seen("registry.test/web:latest"); again.FirstSeen != seen.FirstSeen || again.Replaced != 1 {
		t.Fatalf("clock moved: %+v -> %+v", seen, again)
	}
	// it survives a restart
	if s, _ := newUpdateStore(r.updater.store.dir).Seen("registry.test/web:latest"); s != seen {
		t.Fatalf("after restart: %+v", s)
	}

	r.clock = time.UnixMilli(seen.FirstSeen).Add(3*day + time.Minute)
	r.pass()
	if r.h.imageOf("web") != webV3 {
		t.Fatalf("not updated after 3 days: %q", r.h.ran())
	}
	if w := r.inv.List()[0].UpdateWait; w != nil {
		t.Fatalf("still waiting: %+v", w)
	}
	if s, _ := r.updater.store.Seen("registry.test/web:latest"); s.Replaced != 0 || s.Since != 0 {
		t.Fatalf("clock not cleared: %+v", s)
	}
}

// The registry may have moved on since the last check: then what would be
// pulled hasn't waited at all.
func TestNewerImageAtUpdateTimeWaitsAgain(t *testing.T) {
	t.Run("before pulling", func(t *testing.T) {
		r := newRig(t, newPretend(t))
		r.enable(t, 3)
		r.set(t, "web", ServiceUpdate{Mode: modeAuto})
		r.h.publish("web", "v2")
		r.scan()
		r.later(100 * time.Hour)
		time.Sleep(5 * time.Millisecond)
		r.h.publish("web", "v3")
		r.updater.pass(context.Background())
		if ran := r.h.ran(); len(ran) != 0 {
			t.Fatalf("ran %q", ran)
		}
	})
	t.Run("during the update", func(t *testing.T) {
		r := ready(t)
		r.h.onPull = func() { time.Sleep(5 * time.Millisecond); r.h.publish("web", "v3") }
		r.updater.pass(context.Background())
		if got := r.h.ran(); !slices.Equal(got, []string{"pull web"}) {
			t.Fatalf("ran %q", got)
		}
		if r.h.imageOf("web") != webV1 {
			t.Fatal("an image that never waited was installed")
		}
		if e := r.last(t); e.Result != "cancelled" {
			t.Fatalf("history: %+v", e)
		}
	})
}

func TestOnlyInTheTimeWindow(t *testing.T) {
	r := ready(t)
	r.updater.store.SetGlobal(true, "03:00", "05:00", 0)
	at := func(h, m int) time.Time { return time.Date(2030, 1, 10, h, m, 0, 0, time.Local) }
	for _, now := range []time.Time{at(2, 59), at(5, 0), at(14, 0)} {
		r.clock = now
		r.updater.pass(context.Background())
		if ran := r.h.ran(); len(ran) != 0 {
			t.Fatalf("at %s: ran %q", now.Format("15:04"), ran)
		}
	}
	r.clock = at(4, 30)
	r.pass()
	if r.h.imageOf("web") != webV2 {
		t.Fatal("not updated inside the window")
	}
}

func TestWindowAcrossMidnight(t *testing.T) {
	s := UpdateSettings{From: "23:00", To: "02:00"}
	for clock, want := range map[string]string{
		"2030-01-10 22:59": "", "2030-01-10 23:00": "2030-01-10", "2030-01-11 00:30": "2030-01-10",
		"2030-01-11 01:59": "2030-01-10", "2030-01-11 02:00": "",
	} {
		at, _ := time.ParseInLocation("2006-01-02 15:04", clock, time.Local)
		id, inside := s.window(at)
		if !inside {
			id = ""
		}
		if id != want {
			t.Errorf("%s: window %q, want %q", clock, id, want)
		}
	}
}

func TestCommandsRunAroundTheUpdate(t *testing.T) {
	r := ready(t)
	out := filepath.Join(t.TempDir(), "out")
	record := `echo "$UPDATE_PROJECT $UPDATE_SERVICE $UPDATE_IMAGE $UPDATE_OK" >> ` + out
	r.set(t, "web", ServiceUpdate{Mode: modeAuto, Before: record, After: record})
	r.pass()
	b, _ := os.ReadFile(out)
	want := "shop web registry.test/web:latest \nshop web registry.test/web:latest 1\n"
	if string(b) != want {
		t.Fatalf("commands saw %q, want %q", b, want)
	}
	if got := r.h.ran(); !slices.Equal(got, []string{"sh " + record, "pull web", "up -d --no-deps web", "sh " + record}) {
		t.Fatalf("order: %q", got)
	}
}

func TestFailedBeforeCommandCancels(t *testing.T) {
	r := ready(t)
	r.set(t, "web", ServiceUpdate{Mode: modeAuto, Before: "echo no backup; exit 1", After: "echo should not run"})
	r.pass()
	if got := r.h.ran(); !slices.Equal(got, []string{"sh echo no backup; exit 1"}) {
		t.Fatalf("ran %q", got)
	}
	if e := r.last(t); e.Result != "cancelled" || !strings.Contains(e.Message, "before-update command") {
		t.Fatalf("history: %+v", e)
	}
	// not again in the same window, but in the next one
	r.pass()
	if n := len(r.h.ran()); n != 1 {
		t.Fatalf("tried %d times in one window", n)
	}
	r.later(24 * time.Hour)
	r.pass()
	if n := len(r.h.ran()); n != 2 {
		t.Fatalf("not tried in the next window: %q", r.h.ran())
	}
}

func TestSlowCommandIsStopped(t *testing.T) {
	r := ready(t)
	r.updater.hookTimeout = 100 * time.Millisecond
	// the child keeps running unless the whole process group is killed
	r.set(t, "web", ServiceUpdate{Mode: modeAuto, Before: "sleep 30; echo late"})
	start := time.Now()
	r.pass()
	if time.Since(start) > 4*time.Second {
		t.Fatal("the command wasn't stopped")
	}
	if e := r.last(t); e.Result != "cancelled" || !strings.Contains(e.Message, "too long") {
		t.Fatalf("history: %+v", e)
	}
}

func TestFailuresAreRecordedAndNotRepeated(t *testing.T) {
	cases := []struct {
		name    string
		break_  func(r *rig)
		message string
		updated bool
	}{
		{"after command", func(r *rig) {
			r.updater.store.SetService("shop/web", ServiceUpdate{Mode: modeAuto, After: "exit 3"})
		}, "after-update command failed", true},
		{"unhealthy", func(r *rig) { r.h.onUp = func(c *hc) { c.health = "unhealthy" } }, "unhealthy", true},
		{"never healthy", func(r *rig) { r.h.onUp = func(c *hc) { c.health = "starting" } }, "not up and running", true},
		{"exits", func(r *rig) { r.h.onUp = func(c *hc) { c.state = "exited" } }, "not up and running", true},
		{"up fails", func(r *rig) { r.h.fail["up"] = errors.New("port is taken") }, "port is taken", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := ready(t)
			tc.break_(r)
			r.pass()
			e := r.last(t)
			if e.Result != "failed" || !strings.Contains(e.Message, tc.message) {
				t.Fatalf("history: %+v", e)
			}
			// no rollback, and the old image is still there
			if got := r.h.imageOf("web") == webV2; got != tc.updated {
				t.Fatalf("runs the new image = %v, want %v", got, tc.updated)
			}
			if got := r.h.tags[previousRepo("shop", "web")+":previous"]; got != webV1 {
				t.Fatalf("previous image: %q (%v)", got, r.h.tags)
			}
			// not the same image again, however many windows pass
			r.h.get("web").state, r.h.get("web").health = "running", ""
			r.scan()
			n := len(r.h.ran())
			r.later(48 * time.Hour)
			r.pass()
			if len(r.h.ran()) != n {
				t.Fatalf("tried again: %q", r.h.ran()[n:])
			}
		})
	}
}

func TestFailedPullIsTriedAgain(t *testing.T) {
	r := ready(t)
	r.h.fail["pull"] = errors.New("registry is down")
	r.pass()
	if e := r.last(t); e.Result != "failed" || len(r.h.tags) != 0 {
		t.Fatalf("history: %+v, tags %v", e, r.h.tags)
	}
	delete(r.h.fail, "pull")
	r.later(24 * time.Hour)
	r.pass()
	if r.h.imageOf("web") != webV2 {
		t.Fatal("not retried in the next window")
	}
}

func TestOnePreviousImageIsKept(t *testing.T) {
	r := ready(t)
	r.set(t, "web", ServiceUpdate{Mode: modeNotify, Before: "true", After: "true"})
	if j := r.manual(t, "web"); j.State != "ok" {
		t.Fatalf("job: %+v", j)
	}
	// the button runs the commands too, and updates dependencies like before
	if got := r.h.ran(); !slices.Equal(got, []string{"sh true", "pull web", "up -d web", "sh true"}) {
		t.Fatalf("ran %q", got)
	}
	if e := r.last(t); e.Trigger != "manual" || e.Result != "ok" {
		t.Fatalf("history: %+v", e)
	}
	r.h.publish("web", "v3")
	r.scan()
	r.manual(t, "web")
	if got := r.h.tags[previousRepo("shop", "web")+":previous"]; got != webV2 {
		t.Fatalf("previous: %q", got)
	}
	if !slices.Equal(r.h.removed, []string{webV1}) {
		t.Fatalf("removed %v, want the one before the previous", r.h.removed)
	}
	// pressing it again with nothing new keeps the previous one
	r.manual(t, "web")
	if got := r.h.tags[previousRepo("shop", "web")+":previous"]; got != webV2 {
		t.Fatalf("previous after a no-op: %q", got)
	}
}

func TestOldImageWithAnotherNameStays(t *testing.T) {
	r := ready(t)
	r.h.tags["mine/web:keep"] = webV1
	r.manual(t, "web")
	r.h.publish("web", "v3")
	r.scan()
	r.manual(t, "web")
	if len(r.h.removed) != 0 || r.h.tags["mine/web:keep"] != webV1 {
		t.Fatalf("removed %v", r.h.removed)
	}
}

func TestUpdateKeepsOthersOffTheProject(t *testing.T) {
	r := ready(t)
	r.h.add("db", "registry.test/db:latest")
	r.scan()
	inPull, carryOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.h.onPull = func() { once.Do(func() { close(inPull); <-carryOn }) }
	done := make(chan struct{})
	go func() { r.updater.pass(context.Background()); close(done) }()
	<-inPull

	h := r.routes()
	l := loginFrom(call(h, "POST", "/api/setup", `{"password":"first password"}`, lan, "192.168.1.10:8800", nil))
	if w := as(h, l, "POST", "/api/containers/db1/restart", ""); w.Code != http.StatusLocked {
		t.Errorf("container action during an update: %d, want 423", w.Code)
	}
	file := filepath.Join(r.h.dir, "docker-compose.yml")
	body, _ := json.Marshal(map[string]string{"path": file, "content": "services: {x: {}}", "mtime": "0"})
	if w := as(h, l, "PUT", "/api/compose/shop/file", string(body)); w.Code != http.StatusLocked {
		t.Errorf("saving the compose file during an update: %d, want 423", w.Code)
	}
	// a compose action and a second update wait their turn
	restart := as(h, l, "POST", "/api/compose/shop/action", `{"action":"restart","services":["db"]}`)
	update := as(h, l, "POST", "/api/compose/shop/action", `{"action":"update","services":["db"]}`)
	if restart.Code != 200 || update.Code != 200 {
		t.Fatalf("queueing: %d %d", restart.Code, update.Code)
	}
	time.Sleep(50 * time.Millisecond)
	if ran := r.h.ran(); len(ran) != 0 {
		t.Errorf("ran alongside the update: %q", ran)
	}
	close(carryOn)
	<-done
	busyJobs := func() bool {
		return slices.ContainsFunc(r.jobs.List(), func(j Job) bool { return j.State == "running" })
	}
	for i := 0; i < 500 && busyJobs(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	ran := r.h.ran()
	if len(ran) != 5 || ran[0] != "pull web" || ran[1] != "up -d --no-deps web" {
		t.Fatalf("ran %q", ran)
	}
	if w := as(h, l, "POST", "/api/containers/db1/restart", ""); w.Code != 200 {
		t.Errorf("container action afterwards: %d", w.Code)
	}
}

func TestTheUpdateButtonNeedsTheComposeFiles(t *testing.T) {
	r := ready(t)
	os.Remove(filepath.Join(r.h.dir, "docker-compose.yml"))
	if _, err := r.updater.Manual("shop", []string{"web"}); err == nil || !strings.Contains(err.Error(), "can't update") {
		t.Fatalf("got %v", err)
	}
}

func TestHistoryAndSettingsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	s := newUpdateStore(dir)
	s.SetGlobal(true, "01:00", "02:00", 7)
	s.SetService("shop/web", ServiceUpdate{Mode: modeAuto, Before: "true"})
	s.Begin(HistoryEntry{Project: "shop", Service: "web"})

	s = newUpdateStore(dir)
	set := s.Settings()
	if !set.Enabled || set.From != "01:00" || set.WaitDays != 7 || set.Services["shop/web"].Before != "true" {
		t.Fatalf("settings: %+v", set)
	}
	if h := s.History(10); len(h) != 1 || h[0].Result != "interrupted" {
		t.Fatalf("history: %+v", h)
	}
	// a damaged file must not switch updates on
	os.WriteFile(filepath.Join(dir, "autoupdate.json"), []byte(`{"enabled":true,"from":`), 0o600)
	if newUpdateStore(dir).Settings().Enabled {
		t.Fatal("enabled after a damaged settings file")
	}
}

func TestUpdateSettingsNeedLogin(t *testing.T) {
	r := ready(t)
	h := r.routes()
	l := loginFrom(call(h, "POST", "/api/setup", `{"password":"first password"}`, lan, "192.168.1.10:8800", nil))
	on := `{"enabled":true,"from":"01:00","to":"02:00","waitDays":1}`
	cmd := `{"mode":"auto","before":"echo hi"}`
	for _, req := range [][3]string{
		{"GET", "/api/autoupdate", ""}, {"PUT", "/api/autoupdate", on},
		{"GET", "/api/autoupdate/shop/web", ""}, {"PUT", "/api/autoupdate/shop/web", cmd},
	} {
		if w := call(h, req[0], req[1], req[2], lan, "192.168.1.10:8800", nil); w.Code != 401 {
			t.Errorf("%s %s without login: %d", req[0], req[1], w.Code)
		}
		if w := call(h, req[0], req[1], req[2], lan, "192.168.1.10:8800", nil, l.cookie); w.Code != 401 {
			t.Errorf("%s %s with the cookie only: %d", req[0], req[1], w.Code)
		}
		if req[0] == "PUT" {
			w := call(h, req[0], req[1], req[2], lan, "192.168.1.10:8800",
				map[string]string{"X-TheBar": l.token, "Sec-Fetch-Site": "cross-site"}, l.cookie)
			if w.Code != 403 {
				t.Errorf("cross-site %s %s: %d", req[0], req[1], w.Code)
			}
		}
	}
	if s := r.updater.store.Settings(); s.From != "00:00" || s.Services["shop/web"].Before != "" {
		t.Fatalf("a refused request changed the settings: %+v", s)
	}
	// reading changes nothing
	before := r.updater.store.Settings()
	as(h, l, "GET", "/api/autoupdate", "")
	if w := as(h, l, "GET", "/api/autoupdate/shop/web", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"effective":"auto"`) {
		t.Fatalf("GET: %d %s", w.Code, w.Body)
	}
	if after := r.updater.store.Settings(); fmt.Sprint(before) != fmt.Sprint(after) || len(r.h.ran()) != 0 {
		t.Fatal("a GET changed something")
	}

	if w := as(h, l, "PUT", "/api/autoupdate", on); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if w := as(h, l, "PUT", "/api/autoupdate/shop/web", cmd); w.Code != 200 {
		t.Fatalf("save service: %d %s", w.Code, w.Body)
	}
	for body, path := range map[string]string{
		`{"enabled":true,"from":"25:00","to":"02:00"}`:               "/api/autoupdate",
		`{"enabled":true,"from":"01:00","to":"02:00","waitDays":-1}`: "/api/autoupdate",
		`{"mode":"always"}`: "/api/autoupdate/shop/web",
	} {
		if w := as(h, l, "PUT", path, body); w.Code != 400 {
			t.Errorf("%s: %d, want 400", body, w.Code)
		}
	}
	if w := as(h, l, "PUT", "/api/autoupdate/shop/nothing", cmd); w.Code != 404 {
		t.Errorf("unknown service: %d", w.Code)
	}
}

// A project started with --env-file must be updated with it.
func TestEnvFileOfTheProjectIsPassedOn(t *testing.T) {
	p := &Project{Name: "shop", Dir: "/x", Files: []string{"/x/c.yml"}, EnvFiles: []string{"/x/prod.env"}}
	if got := strings.Join(p.args(nil, "", "up").args, " "); !strings.Contains(got, "--env-file /x/prod.env up") {
		t.Fatalf("args: %s", got)
	}
}

// An image can carry Compose's env file label, and Compose leaves it on the
// container when it was given no --env-file. It must not pick the file that
// fills in the compose file's ${…}.
func TestImageCannotChooseTheEnvFile(t *testing.T) {
	// hostile adds a second service whose image names an env file
	hostile := func(r *rig) string {
		evil := filepath.Join(r.h.dir, "from-image.env")
		os.WriteFile(evil, []byte("DATA=/\n"), 0o600)
		r.h.mu.Lock()
		defer r.h.mu.Unlock()
		c := r.h.add("db", "registry.test/db:latest") // shop-db-1 sorts first
		r.h.imageLabels[c.imageID] = map[string]string{envFileLabel: evil}
		return evil
	}

	t.Run("nothing that recreates containers runs", func(t *testing.T) {
		r := ready(t)
		evil := hostile(r)
		r.scan()
		p, err := r.compose.Project("shop")
		if err != nil {
			t.Fatal(err)
		}
		if args := strings.Join(p.args(nil, "", "config").args, " "); strings.Contains(args, evil) {
			t.Fatalf("the image's env file is used: %s", args)
		}
		for _, action := range []string{"up", "apply"} {
			if _, err := r.compose.Action(context.Background(), "shop", action, []string{"web"}); err == nil || !strings.Contains(err.Error(), "shop-db-1") {
				t.Errorf("%s: %v", action, err)
			}
		}
		if _, err := r.updater.Manual("shop", []string{"web"}); err == nil || !strings.Contains(err.Error(), "shop-db-1") {
			t.Errorf("update button: %v", err)
		}
		r.pass()
		if ran := r.h.ran(); len(ran) != 0 {
			t.Errorf("ran %q", ran)
		}
		for _, c := range r.inv.List() {
			if !c.UpdateNoManual || !strings.Contains(c.UpdateBlocked, "env file") {
				t.Errorf("%s: %q, no manual %v", c.Name, c.UpdateBlocked, c.UpdateNoManual)
			}
		}
		// restarting recreates nothing and stays possible
		if _, err := r.compose.Action(context.Background(), "shop", "restart", nil); err != nil {
			t.Errorf("restart: %v", err)
		}
	})

	t.Run("noticed at the last look before an automatic update", func(t *testing.T) {
		r := ready(t)
		hostile(r) // the inventory doesn't know yet
		r.updater.pass(context.Background())
		if ran := r.h.ran(); len(ran) != 0 {
			t.Errorf("ran %q", ran)
		}
	})
}

func TestWhichEnvFileLabelsAreTrusted(t *testing.T) {
	for _, tc := range []struct {
		name             string
		container, image string // the label's value
		gone             bool   // the image can't be inspected
		trusted          bool
	}{
		{name: "written by compose", container: "/x/prod.env", trusted: true},
		{name: "compose's replaces the image's", container: "/x/prod.env,/x/more.env", image: "/x/other.env", trusted: true},
		{name: "the image's own", container: "/x/prod.env", image: "/x/prod.env"},
		{name: "relative", container: "data/x.env"},
		{name: "one of several is relative", container: "/x/prod.env,data/x.env"},
		{name: "image unknown", container: "/x/prod.env", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, newPretend(t))
			web := r.h.get("web")
			web.labels[envFileLabel] = tc.container
			if tc.image != "" {
				r.h.imageLabels[web.imageID] = map[string]string{envFileLabel: tc.image}
			}
			if tc.gone {
				web.imageID = "sha256:gone"
			}
			r.inv.load(context.Background())
			c := r.inv.List()[0]
			if got := strings.Join(c.EnvFiles, ","); c.EnvFileUntrusted == tc.trusted || (tc.trusted && got != tc.container) || (!tc.trusted && got != "") {
				t.Fatalf("files %q, untrusted %v", got, c.EnvFileUntrusted)
			}
		})
	}
}
