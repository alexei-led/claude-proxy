package managed

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// The Go runtime preempts goroutines with SIGURG, which interrupts kevent.
func TestProcessWatchSurvivesSignals(t *testing.T) {
	watch, err := watchProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer watch.close()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = syscall.Kill(os.Getpid(), syscall.SIGURG)
			}
		}
	}()
	defer func() { close(stop); <-done }()
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		if alive, err := watch.alive(); err != nil || !alive {
			t.Fatalf("alive=%t err=%v", alive, err)
		}
	}
}
