package main

// The list of logged-in sessions. It lives on the server so that logging out
// really ends a session, and in the data folder so that restarting TheBar
// doesn't log everyone out.
//
// A session has two secrets: the cookie, and the token the browser keeps in
// localStorage and sends with every API request. Only their SHA-256 hashes are
// stored, so reading the file doesn't give anyone a session.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

const maxSessions = 100 // beyond this the oldest ones go

type session struct {
	Token   string `json:"token"`    // hash of the request token
	Pass    string `json:"password"` // fingerprint of the password it was opened with
	Expires int64  `json:"expires"`
}

type Sessions struct {
	path  string
	mu    sync.Mutex
	all   map[string]session // by hash of the cookie value
	ended chan struct{}      // closed (and replaced) whenever sessions are removed
}

func NewSessions(path string) *Sessions {
	s := &Sessions{path: path, all: map[string]session{}, ended: make(chan struct{})}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &s.all); err != nil {
			log.Printf("sessions: %v (everyone has to log in again)", err)
			s.all = map[string]session{}
		}
	}
	return s
}

// randomSecret is a new 256-bit value, safe for cookies and headers.
func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Open starts a session and returns its cookie value and token. Sessions of an
// earlier password are dropped on the way.
func (s *Sessions) Open(pass string, expires time.Time) (cookie, token string, err error) {
	if cookie, err = randomSecret(); err != nil {
		return "", "", err
	}
	if token, err = randomSecret(); err != nil {
		return "", "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	for k, v := range s.all {
		if v.Expires < now || v.Pass != pass {
			delete(s.all, k)
		}
	}
	for len(s.all) >= maxSessions {
		oldest := ""
		for k, v := range s.all {
			if oldest == "" || v.Expires < s.all[oldest].Expires {
				oldest = k
			}
		}
		delete(s.all, oldest)
	}
	s.all[hashSecret(cookie)] = session{Token: hashSecret(token), Pass: pass, Expires: expires.Unix()}
	if err := s.save(); err != nil {
		delete(s.all, hashSecret(cookie))
		return "", "", err
	}
	return cookie, token, nil
}

// Get returns the session belonging to a cookie value.
func (s *Sessions) Get(cookie string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.all[hashSecret(cookie)]
	if !ok || time.Now().Unix() > v.Expires {
		return session{}, false
	}
	return v, true
}

// Extend moves a session's expiry further out.
func (s *Sessions) Extend(cookie string, expires time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := hashSecret(cookie)
	v, ok := s.all[k]
	if !ok {
		return
	}
	v.Expires = expires.Unix()
	s.all[k] = v
	if err := s.save(); err != nil {
		log.Printf("sessions: %v", err)
	}
}

// Remove ends one session.
func (s *Sessions) Remove(cookie string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := hashSecret(cookie)
	if _, ok := s.all[k]; !ok {
		return nil
	}
	delete(s.all, k)
	s.announce()
	return s.save()
}

// Clear ends every session.
func (s *Sessions) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = map[string]session{}
	s.announce()
	return s.save()
}

// Ended returns a channel that is closed the next time sessions are removed.
func (s *Sessions) Ended() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ended
}

func (s *Sessions) announce() {
	close(s.ended)
	s.ended = make(chan struct{})
}

func (s *Sessions) save() error {
	b, err := json.Marshal(s.all)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
