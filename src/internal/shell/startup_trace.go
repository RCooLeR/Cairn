package shell

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/RCooLeR/Cairn/internal/logging"
)

type startupStage struct {
	name    string
	elapsed time.Duration
}

type startupTrace struct {
	started time.Time
	mu      sync.Mutex
	stages  chan startupStage
	done    chan struct{}
}

func windowsStartupTrace() *startupTrace {
	if runtime.GOOS != "windows" {
		return nil
	}
	root, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return startTrace(filepath.Join(root, appName, "startup.log"))
}

// Only fixed stage names and timings go to disk. File operations must never
// hold up the message thread, even if opening the log itself stalls.
func startTrace(path string) *startupTrace {
	stages := make(chan startupStage, 16)
	trace := &startupTrace{started: time.Now(), stages: stages, done: make(chan struct{})}
	go func() {
		defer close(trace.done)
		logger, file, err := logging.NewRotatingLogger(path, 64*1024, 1, nil)
		if err != nil {
			return
		}
		defer func() { _ = file.Close() }()
		for stage := range stages {
			logger.Info(stage.name, "started", trace.started.UTC(), "elapsed_ms", stage.elapsed.Milliseconds())
		}
	}()
	return trace
}

func (t *startupTrace) mark(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case t.stages <- startupStage{name: name, elapsed: time.Since(t.started)}:
	default:
	}
}

func (t *startupTrace) close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	close(t.stages)
	t.stages = nil // Ignore a late WebView ready event.
	t.mu.Unlock()
	select {
	case <-t.done:
	case <-time.After(200 * time.Millisecond):
	}
}
