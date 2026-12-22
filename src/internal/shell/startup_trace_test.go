package shell

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupTraceWritesStagesAndIgnoresLateEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "startup.log")
	trace := startTrace(path)
	trace.mark("starting")
	trace.mark("entering event loop")
	trace.close()
	trace.mark("late event")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("startup trace contains %d stages", len(lines))
	}
	for i, name := range []string{"starting", "entering event loop"} {
		var stage struct {
			Name    string `json:"msg"`
			Elapsed *int64 `json:"elapsed_ms"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &stage); err != nil || stage.Name != name || stage.Elapsed == nil {
			t.Fatalf("unexpected stage %s: %v", lines[i], err)
		}
	}
}

func TestStartupTraceUnavailable(t *testing.T) {
	trace := startTrace(t.TempDir()) // Opening a directory as a log fails.
	<-trace.done
	for range 32 {
		trace.mark("starting")
	}
	trace.close()
}
