//go:build unix

package modelrender

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// an include that is a FIFO would block the include check, and with it the tree build
func TestRevisionIncludeFIFO(t *testing.T) {
	e := newRenderEnv(t, nil)
	if err := syscall.Mkfifo(filepath.Join(e.docs, "pipe.scad"), 0o644); err != nil {
		t.Skip(err)
	}
	res := e.write("holder.scad", "include <pipe.scad>\ncube(1);\n")
	done := make(chan string)
	go func() { done <- e.r.Revision(res) }()
	select {
	case rev := <-done:
		if rev == "" {
			t.Error("no revision")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Revision blocks on a FIFO")
	}
	if _, err := e.r.SCAD(t.Context(), res); err == nil {
		t.Error("a FIFO include rendered")
	}
}
