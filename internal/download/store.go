package download

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"

	"saver/internal/registry"
)

var (
	ErrNotFound = errors.New("download token was not found or has expired")
	ErrBusy     = errors.New("the maximum number of concurrent downloads is active")
)

type Job struct {
	Prepared *registry.PreparedDownload
	Expires  time.Time
}

type Store struct {
	mu    sync.Mutex
	jobs  map[string]Job
	ttl   time.Duration
	now   func() time.Time
	limit chan struct{}
}

func NewStore(ttl time.Duration, maxConcurrent int) *Store {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &Store{
		jobs: make(map[string]Job), ttl: ttl, now: time.Now,
		limit: make(chan struct{}, maxConcurrent),
	}
}

func (s *Store) Create(prepared *registry.PreparedDownload) (token string, expires time.Time, err error) {
	buffer := make([]byte, 32)
	if _, err = rand.Read(buffer); err != nil {
		return "", time.Time{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(buffer)
	expires = s.now().Add(s.ttl)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	s.jobs[token] = Job{Prepared: prepared, Expires: expires}
	return token, expires, nil
}

func (s *Store) Claim(token string) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	job, ok := s.jobs[token]
	if !ok {
		return Job{}, ErrNotFound
	}
	delete(s.jobs, token)
	return job, nil
}

func (s *Store) Acquire() (func(), error) {
	select {
	case s.limit <- struct{}{}:
		return func() { <-s.limit }, nil
	default:
		return nil, ErrBusy
	}
}

func (s *Store) cleanupLocked() {
	now := s.now()
	for token, job := range s.jobs {
		if !job.Expires.After(now) {
			delete(s.jobs, token)
		}
	}
}
