package harness_test

import (
	"syscall"
	"testing"
	"time"
)

// A process that adopts orphans sees the agent's dead descendants as zombies in
// its group. Close must not mistake them for work in progress.
func TestLocalCloseGraceSubreaper(t *testing.T) {
	const prSetChildSubreaper = 36
	set := func(on uintptr) {
		if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, on, 0); errno != 0 {
			t.Fatal(errno)
		}
	}
	set(1)
	defer set(0)
	s := openLingering(t.Context(), t, t.TempDir(), "0")
	start := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("Close took %v, waiting for a zombie", d)
	}
}
