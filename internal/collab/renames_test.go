package collab

import (
	"testing"
	"time"
)

// A page that keeps failing is tried again later and later, up to the cap, and a run that
// works resets the wait.
func TestRenameBackoff(t *testing.T) {
	s := &SyncServer{renames: newRenameQueue()}
	due := func() time.Duration {
		t.Helper()
		s.renames.mu.Lock()
		defer s.renames.mu.Unlock()
		at, ok := s.renames.due["p"]
		if !ok {
			t.Fatal("page not scheduled")
		}
		// the worker takes the page off the queue before it runs it
		delete(s.renames.due, "p")
		return time.Until(at)
	}
	near := func(got time.Duration, want time.Duration) bool {
		return got <= want && got > want-time.Second
	}

	want := renameRetryDelay
	for range 12 {
		s.renameFailed("p")
		if got := due(); !near(got, want) {
			t.Fatalf("wait %v, want %v", got, want)
		}
		want = min(want*2, renameMaxRetryDelay)
	}
	if want != renameMaxRetryDelay {
		t.Fatalf("the wait never reached the cap: %v", want)
	}
	for range 30 {
		s.renameFailed("p")
		_ = due()
	}
	s.renameFailed("p")
	if got := due(); !near(got, renameMaxRetryDelay) {
		t.Fatalf("wait after many failures %v, want %v", got, renameMaxRetryDelay)
	}

	s.renameSucceeded("p")
	s.renameFailed("p")
	if got := due(); !near(got, renameRetryDelay) {
		t.Fatalf("wait after a success %v, want %v", got, renameRetryDelay)
	}
}
