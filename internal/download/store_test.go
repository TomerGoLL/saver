package download

import (
	"testing"
	"time"

	"saver/internal/registry"
)

func TestStoreTokensAreSingleUseAndExpire(t *testing.T) {
	store := NewStore(time.Minute, 1)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	prepared := &registry.PreparedDownload{Filename: "image.tar"}
	token, expires, err := store.Create(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 40 || !expires.Equal(now.Add(time.Minute)) {
		t.Fatalf("unexpected token or expiry: %q %v", token, expires)
	}
	job, err := store.Claim(token)
	if err != nil || job.Prepared != prepared {
		t.Fatalf("Claim = %#v, %v", job, err)
	}
	if _, err := store.Claim(token); err != ErrNotFound {
		t.Fatalf("second Claim error = %v", err)
	}

	expired, _, _ := store.Create(prepared)
	now = now.Add(2 * time.Minute)
	if _, err := store.Claim(expired); err != ErrNotFound {
		t.Fatalf("expired Claim error = %v", err)
	}
}

func TestStoreExpiresJobsWithoutFurtherAccess(t *testing.T) {
	store := NewStore(10*time.Millisecond, 1)
	prepared := &registry.PreparedDownload{
		Filename: "private.tar",
		Auth:     registry.Auth{Mode: "bearer", Token: "sensitive"},
	}
	if _, _, err := store.Create(prepared); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		store.mu.Lock()
		remaining := len(store.jobs)
		store.mu.Unlock()
		if remaining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired job and credentials remained in the store")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStoreConcurrencyLimit(t *testing.T) {
	store := NewStore(time.Minute, 1)
	release, err := store.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(); err != ErrBusy {
		t.Fatalf("second Acquire error = %v", err)
	}
	release()
	if releaseAgain, err := store.Acquire(); err != nil {
		t.Fatal(err)
	} else {
		releaseAgain()
	}
}
