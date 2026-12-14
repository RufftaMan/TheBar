package main

// Jobs run docker compose commands and stream their output to the browser.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Job struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	State   string   `json:"state"` // running | ok | failed
	Lines   []string `json:"lines"`
	Started int64    `json:"started"`
	Ended   int64    `json:"ended,omitempty"`
}

type Jobs struct {
	hub *Hub
	mu  sync.Mutex
	all []*Job // newest last, capped
	// one compose operation per project at a time
	locks map[string]*sync.Mutex
	// held by an update while it runs, shared by the quick actions that don't
	// queue (start/stop/restart of one container, saving a compose file)
	gates map[string]*sync.RWMutex
	// exec runs one command of a job; tests replace it
	exec func(ctx context.Context, s step, line func(string)) error
}

func NewJobs(hub *Hub) *Jobs {
	return &Jobs{hub: hub, locks: map[string]*sync.Mutex{}, gates: map[string]*sync.RWMutex{}, exec: execStep}
}

func (j *Jobs) List() []Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]Job, len(j.all))
	for i, x := range j.all {
		out[i] = *x
		out[i].Lines = append([]string(nil), x.Lines...)
	}
	return out
}

// snapshot is a copy that stays put while the job goes on.
func (j *Jobs) snapshot(job *Job) Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := *job
	out.Lines = append([]string(nil), job.Lines...)
	return out
}

func (j *Jobs) lock(project string) *sync.Mutex {
	j.mu.Lock()
	defer j.mu.Unlock()
	m, ok := j.locks[project]
	if !ok {
		m = &sync.Mutex{}
		j.locks[project] = m
	}
	return m
}

func (j *Jobs) gate(project string) *sync.RWMutex {
	j.mu.Lock()
	defer j.mu.Unlock()
	m, ok := j.gates[project]
	if !ok {
		m = &sync.RWMutex{}
		j.gates[project] = m
	}
	return m
}

// Share lets a quick action run next to others, but not during an update of the
// project: ok is false then. Call release when done.
func (j *Jobs) Share(project string) (release func(), ok bool) {
	if project == "" {
		return func() {}, true
	}
	g := j.gate(project)
	if !g.TryRLock() {
		return nil, false
	}
	return g.RUnlock, true
}

// Exclusive waits until nothing else is running on the project.
func (j *Jobs) Exclusive(project string) (release func()) {
	l, g := j.lock(project), j.gate(project)
	l.Lock()
	g.Lock()
	return func() { g.Unlock(); l.Unlock() }
}

type step struct {
	dir   string
	env   []string
	args  []string // full argv, e.g. docker compose ...
	title string   // shown in the job instead of args
}

func (j *Jobs) create(title string) *Job {
	b := make([]byte, 6)
	rand.Read(b)
	job := &Job{ID: hex.EncodeToString(b), Title: title, State: "running", Started: time.Now().UnixMilli()}
	j.mu.Lock()
	j.all = append(j.all, job)
	if len(j.all) > 30 {
		j.all = j.all[len(j.all)-30:]
	}
	j.mu.Unlock()
	j.publish(job, "")
	return job
}

// finish runs fn as the body of a job and records how it went.
func (j *Jobs) finish(job *Job, fn func(job *Job) error) {
	err := fn(job)
	if err != nil {
		j.publish(job, "error: "+err.Error())
	}
	j.mu.Lock()
	job.Ended = time.Now().UnixMilli()
	if err == nil {
		job.State = "ok"
	} else {
		job.State = "failed"
	}
	j.mu.Unlock()
	j.publish(job, "")
}

// Step runs one command, showing it and its output in the job.
func (j *Jobs) Step(job *Job, s step, timeout time.Duration) error {
	title := s.title
	if title == "" {
		title = strings.Join(s.args, " ")
	}
	j.publish(job, "$ "+title)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := j.exec(ctx, s, func(line string) { j.publish(job, line) })
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("stopped after %s: it took too long", timeout)
	}
	return err
}

const composeTimeout = 30 * time.Minute

// Start runs steps sequentially in the background, stopping at the first failure.
func (j *Jobs) Start(project, title string, steps []step) *Job {
	job := j.create(title)
	go j.finish(job, func(job *Job) error {
		l := j.lock(project)
		l.Lock()
		defer l.Unlock()
		for _, s := range steps {
			if err := j.Step(job, s, composeTimeout); err != nil {
				return err
			}
		}
		return nil
	})
	return job
}

// execStep runs a command until it ends or ctx does, passing on its output
// line by line. It gets its own process group, so a timeout also stops
// whatever a shell command has started.
func execStep(ctx context.Context, s step, line func(string)) error {
	cmd := exec.CommandContext(ctx, s.args[0], s.args[1:]...)
	cmd.Dir = s.dir
	cmd.Env = s.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			// compose draws progress with carriage returns; keep the last frame
			text := sc.Text()
			if i := strings.LastIndex(text, "\r"); i >= 0 {
				text = text[i+1:]
			}
			line(stripANSI(text))
		}
		io.Copy(io.Discard, pr) // an endless line must not stall the command
		close(done)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	// the command itself succeeded and only left something running behind
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	return err
}

func (j *Jobs) publish(job *Job, line string) {
	j.mu.Lock()
	if line != "" {
		job.Lines = append(job.Lines, line)
		if len(job.Lines) > 2000 {
			job.Lines = job.Lines[len(job.Lines)-2000:]
		}
	}
	snap := Job{ID: job.ID, Title: job.Title, State: job.State, Started: job.Started, Ended: job.Ended}
	j.mu.Unlock()
	// send only the new line; the browser appends
	j.hub.Broadcast("job", map[string]any{"job": snap, "line": line})
}

// RunQuick runs a short command synchronously and returns combined output.
func RunQuick(ctx context.Context, s step) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.args[0], s.args[1:]...)
	cmd.Dir = s.dir
	cmd.Env = s.env
	out, err := cmd.CombinedOutput()
	return stripANSI(string(out)), err
}

func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b[") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && !(s[i] >= '@' && s[i] <= '~') {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
