package main

// Updates of compose services, by hand (the Update button) or automatically.
//
// An update always goes through the compose project: before-command, `docker
// compose pull`, `up -d`, a check that the containers stay up, after-command.
// The image that was replaced stays on the host under thebar-previous/…; going
// back is left to a person, because an app may have converted its data.
//
// Automatic updates only happen when everything about a service is as the
// compose files say (see blocked); when in doubt they don't happen.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// UpdateWait is shown while an automatic update waits for its image to age.
type UpdateWait struct {
	Due      int64 `json:"due"`
	Since    int64 `json:"since"`
	Replaced int   `json:"replaced,omitempty"` // how often a newer image restarted the clock
}

type Updater struct {
	d       *Docker
	inv     *Inventory
	jobs    *Jobs
	compose *Compose
	checks  *Updates
	store   *updateStore

	one        sync.Mutex // one update at a time
	annotating sync.Mutex

	// fields so tests don't have to wait
	tick          time.Duration // how often to look for something to do
	poll, settle  time.Duration // health check: how often, and how long it must stay good
	healthTimeout time.Duration
	hookTimeout   time.Duration
	now           func() time.Time
}

func NewUpdater(d *Docker, inv *Inventory, jobs *Jobs, compose *Compose, checks *Updates, dataDir string) *Updater {
	u := &Updater{
		d: d, inv: inv, jobs: jobs, compose: compose, checks: checks, store: newUpdateStore(dataDir),
		tick: time.Minute, poll: 2 * time.Second, settle: 30 * time.Second,
		healthTimeout: 5 * time.Minute, hookTimeout: 10 * time.Minute, now: time.Now,
	}
	checks.observe = u.store.Observe
	checks.now = func() time.Time { return u.now() }
	checks.checked = u.Annotate
	compose.loaded = u.Annotate
	inv.onLoad = u.Annotate
	return u
}

// ---- what is true about a service ----

func serviceKey(project, service string) string { return project + "/" + service }

// byService groups containers by compose service, leaving out `compose run` ones.
func byService(all []*Container) map[string][]*Container {
	out := map[string][]*Container{}
	for _, c := range all {
		if c.Project != "" && c.Service != "" && !c.Oneoff {
			k := serviceKey(c.Project, c.Service)
			out[k] = append(out[k], c)
		}
	}
	return out
}

// modes returns what was set in the web page, what the compose file's
// thebar.update label says, and which of them counts.
func (u *Updater) modes(project, service string, info *projectInfo) (set, label, effective string) {
	set = u.store.Service(serviceKey(project, service)).Mode
	// The label is read from the compose file. A container's labels also include
	// its image's, so an image could otherwise opt itself into updates.
	if info != nil {
		if l := strings.ToLower(strings.TrimSpace(info.services[service].Labels["thebar.update"])); validMode(l) {
			label = l
		}
	}
	switch {
	case set != "":
		return set, label, set
	case label != "":
		return set, label, label
	}
	return set, label, modeNotify
}

// missingFile names the first compose or env file TheBar can't read, "" if
// all of them are there.
func missingFile(c *Container) string {
	if c.WorkingDir == "" || len(c.ConfigFiles) == 0 {
		return "the container doesn't say where they are"
	}
	if st, err := os.Stat(c.WorkingDir); err != nil || !st.IsDir() {
		return c.WorkingDir
	}
	for _, f := range append(slices.Clone(c.ConfigFiles), c.EnvFiles...) {
		st, err := os.Stat(f)
		if err != nil || !st.Mode().IsRegular() {
			return f
		}
	}
	return ""
}

func pinned(ref string) bool { return hexID.MatchString(ref) || strings.Contains(ref, "@sha256:") }

// blocked says why a service (with containers own) can't be updated
// automatically, "" if it can. noManual: not with the Update button either.
// Without info (not read yet) only what's certain without it is reported.
func (u *Updater) blocked(own, all []*Container, info *projectInfo) (reason string, noManual bool) {
	project, service := own[0].Project, own[0].Service
	// env files apply to the whole project, so one such container is enough
	for _, c := range all {
		if c.Project == project && c.EnvFileUntrusted {
			return envRefusal(c.Name), true
		}
	}
	for _, c := range own {
		if c.Self {
			return "this is TheBar itself", true
		}
		if f := missingFile(c); f != "" {
			return "compose files not found (" + f + ")", true
		}
	}
	if info == nil {
		return "", false
	}
	if info.failed {
		return "docker compose can't read the compose files", false
	}
	cfg, ok := info.services[service]
	switch {
	case !ok:
		return "the service is no longer in the compose file", false
	case len(cfg.Build) > 0 && string(cfg.Build) != "null":
		return "built from source (build:)", false
	case cfg.PullPolicy == "never" || cfg.PullPolicy == "build":
		return "pull_policy is " + cfg.PullPolicy, false
	}
	for _, c := range own {
		switch {
		case pinned(c.Image) || pinned(cfg.Image):
			return "the image is pinned to a digest", false
		case u.checks.Status(c) == "local":
			return "the image doesn't come from a registry", false
		}
	}
	hash := info.hashes[service]
	for _, c := range own {
		if hash == "" || c.ConfigHash != hash {
			return "the compose file has changes that aren't applied yet", false
		}
	}
	for _, c := range own {
		if c.State != "running" {
			return "the container isn't running", false
		}
	}
	// Recreating a container cuts off whatever lives in its network namespace.
	for name, other := range info.services {
		if name != service && other.NetworkMode == "service:"+service {
			return name + " uses its network (network_mode)", false
		}
	}
	mine := map[string]bool{}
	for _, c := range own {
		mine[c.ID], mine[c.Name] = true, true
	}
	for _, c := range all {
		if ref, ok := strings.CutPrefix(c.NetworkMode, "container:"); ok && mine[ref] && (c.Project != project || c.Service != service) {
			return c.Name + " uses its network (network_mode)", false
		}
	}
	return "", false
}

func (u *Updater) pending(own []*Container) bool {
	for _, c := range own {
		if st := u.checks.Status(c); st == "available" || st == "recreate" {
			return true
		}
	}
	return false
}

func (u *Updater) due(seen imageSeen, waitDays int) time.Time {
	return time.UnixMilli(seen.FirstSeen).Add(time.Duration(waitDays) * 24 * time.Hour)
}

type updateNote struct {
	mode, blocked string
	noManual      bool
	wait          *UpdateWait
}

// Annotate writes mode, "can't update" reason and waiting time onto the
// containers, for the web page.
func (u *Updater) Annotate() {
	u.annotating.Lock()
	defer u.annotating.Unlock()
	all := u.inv.List()
	set := u.store.Settings()
	notes := map[string]updateNote{}
	for _, c := range all {
		if c.Project == "" || c.Service == "" {
			notes[c.ID] = updateNote{blocked: "not part of a compose project", noManual: true}
		}
	}
	for key, own := range byService(all) {
		info := u.compose.Info(own[0].Project)
		var n updateNote
		_, _, n.mode = u.modes(own[0].Project, own[0].Service, info)
		n.blocked, n.noManual = u.blocked(own, all, info)
		if n.mode == modeAuto && n.blocked == "" && u.pending(own) {
			if seen, ok := u.store.Seen(own[0].Image); ok {
				switch due := u.due(seen, set.WaitDays); {
				case u.store.Attempt(key).Failed == seen.Digest:
					n.blocked = "the last update to this image failed"
				case set.Enabled && u.now().Before(due):
					n.wait = &UpdateWait{Due: due.UnixMilli(), Since: seen.Since, Replaced: seen.Replaced}
				}
			}
		}
		for _, c := range own {
			notes[c.ID] = n
		}
	}
	u.inv.Update(func(c *Container) bool {
		n, ok := notes[c.ID]
		if !ok {
			return false
		}
		sameWait := (c.UpdateWait == nil && n.wait == nil) || (c.UpdateWait != nil && n.wait != nil && *c.UpdateWait == *n.wait)
		if c.UpdateMode == n.mode && c.UpdateBlocked == n.blocked && c.UpdateNoManual == n.noManual && sameWait {
			return false
		}
		c.UpdateMode, c.UpdateBlocked, c.UpdateNoManual, c.UpdateWait = n.mode, n.blocked, n.noManual, n.wait
		return true
	})
}

// containers reads them from Docker right now rather than from the inventory,
// which may lag behind. match picks by label; nil takes all.
func (u *Updater) containers(ctx context.Context, match func(map[string]string) bool) ([]*Container, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	list, err := u.d.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Container
	for _, s := range list {
		if match != nil && !match(s.Labels) {
			continue
		}
		in, err := u.d.Inspect(ctx, s.ID)
		var gone *apiError
		if errors.As(err, &gone) && gone.Status == http.StatusNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		c := u.d.container(ctx, in)
		c.Self = u.inv.self != "" && c.Name == u.inv.self
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ---- one update ----

type updateItem struct {
	service, image string
	oldID, newID   string
	want           string // automatic: the digest that has waited long enough
	oneShot        bool   // had run to completion before (a setup job, not a server)
	hooks          ServiceUpdate
	entry          int64
	hooked         bool  // got past its before-command
	err            error // this service's own failure
}

func (u *Updater) newItem(project, service string, own []*Container) *updateItem {
	return &updateItem{
		service: service, image: own[0].Image, oldID: own[0].ImageID,
		hooks:   u.store.Service(serviceKey(project, service)),
		oneShot: !slices.ContainsFunc(own, func(c *Container) bool { return !finished(c) }),
	}
}

// finished is a container that is meant to be over: exited cleanly, and not
// set up to be restarted.
func finished(c *Container) bool {
	return c.State == "exited" && c.ExitCode == 0 && (c.RestartPolicy == "" || c.RestartPolicy == "no")
}

func shortImage(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return id[:min(len(id), 12)]
}

var notRepoChars = regexp.MustCompile(`[^a-z0-9]+`)

// previousRepo is where the replaced image of a service is kept.
func previousRepo(project, service string) string {
	sum := sha256.Sum256([]byte(serviceKey(project, service)))
	name := strings.Trim(notRepoChars.ReplaceAllString(strings.ToLower(project+"-"+service), "-"), "-")
	return "thebar-previous/" + name + "-" + hex.EncodeToString(sum[:3])
}

// keepPrevious moves the service's "previous" tag to the replaced image and
// removes the one before it, unless that image has other names or is in use.
func (u *Updater) keepPrevious(ctx context.Context, project string, it *updateItem) error {
	repo := previousRepo(project, it.service)
	before, _ := u.d.ImageInspect(ctx, repo+":previous")
	if err := u.d.TagImage(ctx, it.oldID, repo, "previous"); err != nil {
		return err
	}
	if before == nil || before.ID == it.oldID {
		return nil
	}
	img, err := u.d.ImageInspect(ctx, before.ID)
	if err != nil {
		return nil
	}
	for _, tag := range img.RepoTags {
		if !strings.HasPrefix(tag, "<none>") {
			return nil
		}
	}
	if err := u.d.RemoveImage(ctx, before.ID); err != nil {
		log.Printf("old image of %s/%s stays: %v", project, it.service, err)
	}
	return nil
}

// command runs a before- or after-command inside TheBar's own container.
func (u *Updater) command(job *Job, p *Project, it *updateItem, stage, command string, extra ...string) error {
	env := append(composeEnv(p.Dir),
		"UPDATE_PROJECT="+p.Name, "UPDATE_SERVICE="+it.service, "UPDATE_IMAGE="+it.image)
	title := fmt.Sprintf("(%s-update command of %s)", stage, it.service)
	return u.jobs.Step(job, step{dir: p.Dir, env: append(env, extra...), args: []string{"sh", "-c", command}, title: title}, u.hookTimeout)
}

// healthy waits until the service's containers have stayed up (and report
// healthy, if they have a check) for a while. A one-shot service may also
// have run to completion.
func (u *Updater) healthy(ctx context.Context, project, service string, oneShot bool) error {
	ctx, cancel := context.WithTimeout(ctx, u.healthTimeout)
	defer cancel()
	var mark string
	var since time.Time
	state := "no container"
	for {
		cs, err := u.containers(ctx, func(l map[string]string) bool {
			return l["com.docker.compose.project"] == project && l["com.docker.compose.service"] == service &&
				!strings.EqualFold(l["com.docker.compose.oneoff"], "true")
		})
		if err == nil {
			good, now := len(cs) > 0, ""
			for _, c := range cs {
				if c.Health == "unhealthy" {
					return fmt.Errorf("%s is unhealthy", c.Name)
				}
				if !(oneShot && finished(c)) && (c.State != "running" || (c.Health != "" && c.Health != "healthy")) {
					good, state = false, c.Name+": "+c.Status
				}
				now += fmt.Sprintf("%s %s %d;", c.ID, c.StartedAt, c.RestartCount)
			}
			switch {
			case !good:
				mark = ""
			case now != mark: // first good look, or it restarted in between
				mark, since = now, time.Now()
				state = "it keeps restarting"
			case time.Since(since) >= u.settle:
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not up and running after %s (%s)", u.healthTimeout, state)
		case <-time.After(u.poll):
		}
	}
}

// update runs one update of some services of a project and records it. The
// caller holds u.one and the project.
func (u *Updater) update(job *Job, p *Project, items []*updateItem, auto bool) error {
	ctx := context.Background()
	trigger := "manual"
	if auto {
		trigger = "auto"
	}
	var names []string
	for _, it := range items {
		names = append(names, it.service)
		it.entry = u.store.Begin(HistoryEntry{Project: p.Name, Service: it.service, Image: it.image, From: shortImage(it.oldID), Trigger: trigger})
	}
	compose := func(args ...string) error {
		return u.jobs.Step(job, p.args(nil, "", append(args, names...)...), composeTimeout)
	}
	after := func(ok bool) {
		for _, it := range items {
			if !it.hooked || it.hooks.After == "" {
				continue
			}
			result := "UPDATE_OK=1"
			if !ok || it.err != nil {
				result = "UPDATE_OK=0"
			}
			if err := u.command(job, p, it, "after", it.hooks.After, result); err != nil {
				it.err = errors.Join(it.err, fmt.Errorf("after-update command failed: %w", err))
				u.jobs.publish(job, it.service+": "+it.err.Error())
			}
		}
	}
	// stop: nothing was changed on the running containers
	stop := func(result string, err error) error {
		after(false)
		for _, it := range items {
			u.store.Finish(it.entry, result, "", errors.Join(err, it.err).Error())
			u.d.RemoveImage(ctx, previousRepo(p.Name, it.service)+":pending")
		}
		return err
	}

	for _, it := range items {
		if it.hooks.Before != "" {
			if err := u.command(job, p, it, "before", it.hooks.Before); err != nil {
				return stop("cancelled", fmt.Errorf("before-update command of %s failed, nothing was updated: %w", it.service, err))
			}
		}
		it.hooked = true
	}
	// hold on to the current images before anything can drop them
	for _, it := range items {
		if it.oldID == "" {
			continue
		}
		if err := u.d.TagImage(ctx, it.oldID, previousRepo(p.Name, it.service), "pending"); err != nil {
			return stop("failed", fmt.Errorf("can't keep the current image of %s: %w", it.service, err))
		}
	}
	if err := compose("pull"); err != nil {
		return stop("failed", fmt.Errorf("pull: %w", err))
	}
	for _, it := range items {
		img, err := u.d.ImageInspect(ctx, it.image)
		if err != nil {
			continue
		}
		it.newID = img.ID
		if it.want != "" && !hasDigest(img, it.want) {
			u.checks.Lookup(ctx, it.image) // restarts the waiting clock
			return stop("cancelled", fmt.Errorf("a newer image of %s arrived during the update; it has to wait again", it.service))
		}
	}

	up := []string{"up", "-d"}
	if auto {
		up = append(up, "--no-deps") // only what is allowed to be updated
	}
	err := compose(up...)
	if err != nil {
		err = fmt.Errorf("up: %w", err)
	} else {
		for _, it := range items {
			u.jobs.publish(job, "checking that "+it.service+" stays up…")
			if it.err = u.healthy(ctx, p.Name, it.service, it.oneShot); it.err != nil {
				u.jobs.publish(job, it.service+": "+it.err.Error())
			}
		}
		if !auto {
			// like before: drop dangling images (the kept ones have a name)
			if e := u.jobs.Step(job, step{dir: p.Dir, env: composeEnv(p.Dir), args: []string{"docker", "image", "prune", "-f"}}, composeTimeout); e != nil {
				u.jobs.publish(job, "prune: "+e.Error())
			}
		}
	}
	after(err == nil)

	var failed []error
	for _, it := range items {
		to, message := shortImage(it.newID), ""
		if it.newID != "" && it.oldID != "" && it.newID != it.oldID {
			if e := u.keepPrevious(ctx, p.Name, it); e != nil {
				message = "the previous image couldn't be kept: " + e.Error()
				u.jobs.publish(job, it.service+": "+message)
			} else {
				u.jobs.publish(job, it.service+": previous image kept as "+previousRepo(p.Name, it.service)+":previous")
			}
		} else {
			message = "the image didn't change"
		}
		u.d.RemoveImage(ctx, previousRepo(p.Name, it.service)+":pending")

		result := "ok"
		if e := errors.Join(err, it.err); e != nil {
			result, message = "failed", e.Error()
			failed = append(failed, fmt.Errorf("%s: %w", it.service, e))
		}
		u.store.Finish(it.entry, result, to, message)
		u.remember(p.Name, it, result == "failed")
	}
	u.inv.Refresh()
	u.checks.RefreshLocal()
	return errors.Join(failed...)
}

// remember keeps a failed image from being installed automatically again.
func (u *Updater) remember(project string, it *updateItem, failed bool) {
	key := serviceKey(project, it.service)
	a := u.store.Attempt(key)
	a.Failed = ""
	if seen, ok := u.store.Seen(it.image); ok && failed {
		a.Failed = seen.Digest
	}
	u.store.SetAttempt(key, a)
}

func hasDigest(img *dImage, digest string) bool {
	for _, rd := range img.RepoDigests {
		if strings.HasSuffix(rd, "@"+digest) {
			return true
		}
	}
	return false
}

// ---- by hand ----

// Manual is the Update button: the named services (none: all), now.
func (u *Updater) Manual(name string, services []string) (*Job, error) {
	p, err := u.compose.Project(name)
	if err != nil {
		return nil, err
	}
	if p.Distrusted != "" {
		return nil, errors.New("can't update: " + envRefusal(p.Distrusted))
	}
	what := name
	if len(services) > 0 {
		what = name + " / " + strings.Join(services, ", ")
	} else {
		for s := range p.Services {
			services = append(services, s)
		}
		sort.Strings(services)
	}
	own := byService(u.inv.List())
	var todo []string
	for _, s := range services {
		cs := own[serviceKey(name, s)]
		if len(cs) == 0 {
			return nil, fmt.Errorf("unknown service %q", s)
		}
		if slices.ContainsFunc(cs, func(c *Container) bool { return c.Self }) {
			continue // it can't recreate itself
		}
		if f := missingFile(cs[0]); f != "" {
			return nil, fmt.Errorf("can't update %s: compose files not found (%s)", s, f)
		}
		todo = append(todo, s)
	}
	if len(todo) == 0 {
		return nil, errors.New("TheBar can't update itself from here")
	}

	job := u.jobs.create("Pull & recreate: " + what)
	go u.jobs.finish(job, func(job *Job) error {
		if !u.one.TryLock() {
			u.jobs.publish(job, "waiting for another update to finish…")
			u.one.Lock()
		}
		defer u.one.Unlock()
		defer u.jobs.Exclusive(name)()

		all, err := u.containers(context.Background(), nil)
		if err != nil {
			return err
		}
		now := byService(all)
		var items []*updateItem
		for _, s := range todo {
			cs := now[serviceKey(name, s)]
			if len(cs) == 0 {
				return fmt.Errorf("%s has no container any more", s)
			}
			items = append(items, u.newItem(name, s, cs))
		}
		return u.update(job, p, items, false)
	})
	u.compose.afterJob(name, job)
	return job, nil
}

// ---- automatically ----

func (u *Updater) Run(ctx context.Context) {
	t := time.NewTicker(u.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u.pass(ctx)
		}
	}
}

// open reports whether automatic updates may start now, and in which window.
func (u *Updater) open() (string, bool) {
	set := u.store.Settings()
	if !set.Enabled {
		return "", false
	}
	return set.window(u.now())
}

// pass updates whatever is due, one service after the other.
func (u *Updater) pass(ctx context.Context) {
	window, ok := u.open()
	if !ok {
		return
	}
	services := byService(u.inv.List())
	keys := make([]string, 0, len(services))
	for k := range services {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		own := services[key]
		if _, _, mode := u.modes(own[0].Project, own[0].Service, u.compose.Info(own[0].Project)); mode != modeAuto {
			continue
		}
		seen, ok := u.store.Seen(own[0].Image)
		a := u.store.Attempt(key)
		if !ok || !u.pending(own) || a.Window == window || a.Failed == seen.Digest ||
			u.now().Before(u.due(seen, u.store.Settings().WaitDays)) {
			continue
		}
		if w, ok := u.open(); !ok || w != window || ctx.Err() != nil {
			return
		}
		u.auto(ctx, own[0].Project, own[0].Service, window)
	}
}

// auto updates one service, after checking everything again.
func (u *Updater) auto(ctx context.Context, project, service, window string) {
	key := serviceKey(project, service)
	u.one.Lock()
	defer u.one.Unlock()
	defer u.jobs.Exclusive(project)()
	// waiting for those may have taken a while
	if w, ok := u.open(); !ok || w != window {
		return
	}
	a := u.store.Attempt(key)
	a.Window = window // once per window, whatever happens
	u.store.SetAttempt(key, a)

	skip := func(why string) { log.Printf("automatic update of %s skipped: %s", key, why) }
	all, err := u.containers(ctx, nil)
	if err != nil {
		skip(err.Error())
		return
	}
	own := byService(all)[key]
	if len(own) == 0 {
		return
	}
	c := own[0]
	p := &Project{Name: project, Dir: c.WorkingDir, Files: c.ConfigFiles, EnvFiles: c.EnvFiles}
	var info *projectInfo
	if missingFile(c) == "" {
		if info, err = u.compose.load(ctx, p, service); err != nil {
			skip(err.Error())
			return
		}
	}
	if reason, _ := u.blocked(own, all, info); reason != "" {
		skip(reason)
		return
	}
	if _, _, mode := u.modes(project, service, info); mode != modeAuto {
		return
	}
	// what the registry serves right now must be what has been waiting
	digest, local, err := u.checks.Lookup(ctx, c.Image)
	if err != nil {
		skip(err.Error())
		return
	}
	seen, ok := u.store.Seen(c.Image)
	if !ok || seen.Digest != digest || u.now().Before(u.due(seen, u.store.Settings().WaitDays)) {
		skip("a newer image restarted the waiting time")
		u.Annotate()
		return
	}
	if seen.Current && !slices.ContainsFunc(own, func(c *Container) bool { return c.ImageID != local }) {
		return // already up to date
	}
	if a.Failed == digest {
		return
	}
	it := u.newItem(project, service, own)
	it.want = digest
	job := u.jobs.create("Automatic update: " + project + " / " + service)
	u.compose.afterJob(project, job)
	u.jobs.finish(job, func(job *Job) error { return u.update(job, p, []*updateItem{it}, true) })
}

// ---- API (behind the login, like everything under /api/) ----

func (u *Updater) HandleSettings(w http.ResponseWriter, r *http.Request) {
	set := u.store.Settings()
	writeJSON(w, map[string]any{
		"enabled": set.Enabled, "from": set.From, "to": set.To, "waitDays": set.WaitDays,
		"now":     u.now().Format("15:04 MST"), // the window is in TheBar's time
		"history": u.store.History(50),
	})
}

func (u *Updater) HandleSetSettings(w http.ResponseWriter, r *http.Request) {
	var body UpdateSettings
	if err := readJSON(r, &body); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if err := u.store.SetGlobal(body.Enabled, body.From, body.To, body.WaitDays); err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	log.Printf("automatic updates: enabled=%v %s-%s, wait %d days", body.Enabled, body.From, body.To, body.WaitDays)
	u.Annotate()
	writeJSON(w, map[string]bool{"ok": true})
}

func (u *Updater) HandleService(w http.ResponseWriter, r *http.Request) {
	project, service := r.PathValue("project"), r.PathValue("service")
	all := u.inv.List()
	own := byService(all)[serviceKey(project, service)]
	if len(own) == 0 {
		jsonError(w, 404, "no such service")
		return
	}
	info := u.compose.Info(project)
	set := u.store.Service(serviceKey(project, service))
	_, label, effective := u.modes(project, service, info)
	reason, noManual := u.blocked(own, all, info)
	if reason == "" {
		reason = own[0].UpdateBlocked // also knows about a failed image
	}
	writeJSON(w, map[string]any{
		"mode": set.Mode, "before": set.Before, "after": set.After,
		"labelMode": label, "effective": effective, "blocked": reason, "noManual": noManual,
		"enabled": u.store.Settings().Enabled,
	})
}

func (u *Updater) HandleSetService(w http.ResponseWriter, r *http.Request) {
	project, service := r.PathValue("project"), r.PathValue("service")
	if len(byService(u.inv.List())[serviceKey(project, service)]) == 0 {
		jsonError(w, 404, "no such service")
		return
	}
	var body ServiceUpdate
	if err := readJSON(r, &body); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if err := u.store.SetService(serviceKey(project, service), body); err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	log.Printf("update settings of %s/%s changed (mode %q)", project, service, body.Mode)
	u.Annotate()
	writeJSON(w, map[string]bool{"ok": true})
}
