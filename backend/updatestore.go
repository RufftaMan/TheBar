package main

// What automatic updates remember, in three files in the data folder:
// the settings, the waiting clock (with failed attempts) and the history.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	modeOff    = "off"
	modeNotify = "notify"
	modeAuto   = "auto"

	maxHistory = 300
	maxCommand = 4000
)

func validMode(m string) bool { return m == modeOff || m == modeNotify || m == modeAuto }

// ServiceUpdate is what was set in the web page for one compose service.
type ServiceUpdate struct {
	Mode   string `json:"mode,omitempty"` // "": the compose label, else notify
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

type UpdateSettings struct {
	Enabled  bool                     `json:"enabled"` // automatic updates at all
	From     string                   `json:"from"`    // time window, "HH:MM"
	To       string                   `json:"to"`
	WaitDays int                      `json:"waitDays"` // age a new image must reach first
	Services map[string]ServiceUpdate `json:"services,omitempty"`
}

func defaultUpdateSettings() UpdateSettings {
	return UpdateSettings{From: "03:00", To: "05:00", WaitDays: 3, Services: map[string]ServiceUpdate{}}
}

func minutes(clock string) (int, error) {
	t, err := time.Parse("15:04", clock)
	if err != nil {
		return 0, fmt.Errorf("%q isn't a time like 03:00", clock)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (s UpdateSettings) validate() error {
	if _, err := minutes(s.From); err != nil {
		return err
	}
	if _, err := minutes(s.To); err != nil {
		return err
	}
	if s.WaitDays < 0 || s.WaitDays > 90 {
		return errors.New("the waiting time must be between 0 and 90 days")
	}
	return nil
}

// window tells whether updates may start at t, and names the window by the day
// it began on (it may cross midnight). Equal start and end mean any time.
func (s UpdateSettings) window(t time.Time) (id string, inside bool) {
	from, err1 := minutes(s.From)
	to, err2 := minutes(s.To)
	if err1 != nil || err2 != nil {
		return "", false
	}
	m := t.Hour()*60 + t.Minute()
	day := t.Format("2006-01-02")
	switch {
	case from == to:
		return day, true
	case from < to:
		return day, m >= from && m < to
	case m >= from:
		return day, true
	case m < to:
		return t.AddDate(0, 0, -1).Format("2006-01-02"), true
	}
	return "", false
}

// imageSeen is the waiting clock of one image reference.
type imageSeen struct {
	Digest    string `json:"digest"`    // what the registry serves
	FirstSeen int64  `json:"firstSeen"` // when TheBar first saw that digest (ms)
	At        int64  `json:"at"`        // time of the latest lookup that was used
	Current   bool   `json:"current"`   // the local image is that one
	Since     int64  `json:"since"`     // an update has been waiting since (0: none)
	Replaced  int    `json:"replaced"`  // newer images that restarted the clock meanwhile
}

type attempt struct {
	Window string `json:"window,omitempty"` // the last time window it was tried in
	Failed string `json:"failed,omitempty"` // digest that didn't work: not again
}

type HistoryEntry struct {
	ID      int64  `json:"id"`
	Time    int64  `json:"time"`
	Project string `json:"project"`
	Service string `json:"service"`
	Image   string `json:"image"`
	From    string `json:"from,omitempty"` // image IDs, shortened
	To      string `json:"to,omitempty"`
	Trigger string `json:"trigger"` // auto | manual
	Result  string `json:"result"`  // running | ok | failed | cancelled | interrupted
	Message string `json:"message,omitempty"`
}

type updateStore struct {
	dir string

	mu       sync.Mutex
	settings UpdateSettings
	images   map[string]imageSeen
	attempts map[string]attempt
	history  []HistoryEntry // oldest first
}

type updateState struct {
	Images   map[string]imageSeen `json:"images"`
	Attempts map[string]attempt   `json:"attempts"`
}

func newUpdateStore(dir string) *updateStore {
	s := &updateStore{dir: dir, settings: defaultUpdateSettings(), images: map[string]imageSeen{}, attempts: map[string]attempt{}}
	set := defaultUpdateSettings()
	if readJSONFile(s.file("autoupdate.json"), &set) {
		if set.validate() != nil {
			log.Printf("autoupdate.json: invalid, automatic updates are off")
		} else {
			if set.Services == nil {
				set.Services = map[string]ServiceUpdate{}
			}
			s.settings = set
		}
	}
	var st updateState
	if readJSONFile(s.file("update-state.json"), &st) {
		if st.Images != nil {
			s.images = st.Images
		}
		if st.Attempts != nil {
			s.attempts = st.Attempts
		}
	}
	readJSONFile(s.file("update-history.json"), &s.history)
	// TheBar stopped in the middle of these
	for i := range s.history {
		if s.history[i].Result == "running" {
			s.history[i].Result = "interrupted"
			s.history[i].Message = "TheBar was stopped while updating; check the app"
		}
	}
	return s
}

func (s *updateStore) file(name string) string { return filepath.Join(s.dir, name) }

// readJSONFile fills v from the file and reports whether that worked.
func readJSONFile(path string, v any) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if err := json.Unmarshal(b, v); err != nil {
		log.Printf("%s: %v (ignored)", filepath.Base(path), err)
		return false
	}
	return true
}

func writeJSONFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *updateStore) Settings() UpdateSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.settings
	out.Services = map[string]ServiceUpdate{}
	for k, v := range s.settings.Services {
		out.Services[k] = v
	}
	return out
}

func (s *updateStore) Service(key string) ServiceUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.Services[key]
}

// SetGlobal saves the switch, window and waiting time.
func (s *updateStore) SetGlobal(enabled bool, from, to string, waitDays int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.settings
	next.Enabled, next.From, next.To, next.WaitDays = enabled, from, to, waitDays
	if err := next.validate(); err != nil {
		return err
	}
	if err := writeJSONFile(s.file("autoupdate.json"), next); err != nil {
		return err
	}
	s.settings = next
	return nil
}

func (s *updateStore) SetService(key string, v ServiceUpdate) error {
	v.Before, v.After = strings.TrimSpace(v.Before), strings.TrimSpace(v.After)
	if v.Mode != "" && !validMode(v.Mode) {
		return fmt.Errorf("unknown mode %q", v.Mode)
	}
	if len(v.Before) > maxCommand || len(v.After) > maxCommand {
		return fmt.Errorf("a command can be at most %d characters", maxCommand)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.settings
	next.Services = map[string]ServiceUpdate{}
	for k, x := range s.settings.Services {
		next.Services[k] = x
	}
	if v == (ServiceUpdate{}) {
		delete(next.Services, key)
	} else {
		next.Services[key] = v
	}
	if err := writeJSONFile(s.file("autoupdate.json"), next); err != nil {
		return err
	}
	s.settings = next
	return nil
}

func (s *updateStore) saveState() {
	if err := writeJSONFile(s.file("update-state.json"), updateState{s.images, s.attempts}); err != nil {
		log.Printf("update state: %v", err)
	}
}

// Observe takes in a registry answer from time at. A different digest restarts
// the waiting clock.
func (s *updateStore) Observe(ref, digest string, current bool, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, known := s.images[ref]
	e := old
	ms := millis(at)
	if !known || e.Digest != digest {
		if known && ms < e.At {
			return // an older answer than the one already used
		}
		if known && !e.Current {
			e.Replaced++
		}
		e.Digest, e.FirstSeen = digest, ms
	}
	e.Current = current
	e.At = max(e.At, ms)
	switch {
	case current:
		e.Since, e.Replaced = 0, 0
	case e.Since == 0:
		e.Since = ms
	}
	if e != old {
		s.images[ref] = e
		s.saveState()
	}
}

func (s *updateStore) Seen(ref string) (imageSeen, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.images[ref]
	return e, ok
}

func (s *updateStore) Attempt(key string) attempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[key]
}

func (s *updateStore) SetAttempt(key string, a attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempts[key] == a {
		return
	}
	if a == (attempt{}) {
		delete(s.attempts, key)
	} else {
		s.attempts[key] = a
	}
	s.saveState()
}

func (s *updateStore) saveHistory() {
	if err := writeJSONFile(s.file("update-history.json"), s.history); err != nil {
		log.Printf("update history: %v", err)
	}
}

// Begin records an update that is starting and returns its ID.
func (s *updateStore) Begin(e HistoryEntry) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.ID, e.Result = 1, "running"
	if n := len(s.history); n > 0 {
		e.ID = s.history[n-1].ID + 1
	}
	e.Time = time.Now().UnixMilli()
	s.history = append(s.history, e)
	if len(s.history) > maxHistory {
		s.history = s.history[len(s.history)-maxHistory:]
	}
	s.saveHistory()
	return e.ID
}

// Finish records how it went.
func (s *updateStore) Finish(id int64, result, to, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		if s.history[i].ID == id {
			s.history[i].Result, s.history[i].To, s.history[i].Message = result, to, message
		}
	}
	s.saveHistory()
}

// History returns the newest n entries, newest first.
func (s *updateStore) History(n int) []HistoryEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []HistoryEntry{}
	for i := len(s.history) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, s.history[i])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}
