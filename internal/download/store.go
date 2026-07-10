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

type entry struct {
	job   Job
	timer *time.Timer
}

type Store struct {
	mu    sync.Mutex
	jobs  map[string]*entry
	ttl   time.Duration
	now   func() time.Time
	limit chan struct{}
}

func NewStore(ttl time.Duration, maxConcurrent int) *Store {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &Store{
		jobs: make(map[string]*entry), ttl: ttl, now: time.Now,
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
	item := &entry{job: Job{Prepared: prepared, Expires: expires}}
	s.jobs[token] = item
	item.timer = time.AfterFunc(s.ttl, func() { s.expire(token, item) })
	return token, expires, nil
}

func (s *Store) Claim(token string) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	item, ok := s.jobs[token]
	if !ok {
		return Job{}, ErrNotFound
	}
	delete(s.jobs, token)
	if item.timer != nil {
		item.timer.Stop()
	}
	return item.job, nil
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
	for token, item := range s.jobs {
		if !item.job.Expires.After(now) {
			delete(s.jobs, token)
			if item.timer != nil {
				item.timer.Stop()
			}
		}
	}
}

func (s *Store) expire(token string, expected *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.jobs[token]; ok && current == expected {
		delete(s.jobs, token)
	}
}
