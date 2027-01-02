package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
)

// TestRuntimeHandle_WaitReturnsTheCachedExit pins the half of the startup
// watch the foreground path depends on: the readiness loop may already have
// consumed the runtime's result, and the caller still gets it back.
func TestRuntimeHandle_WaitReturnsTheCachedExit(t *testing.T) {
	boom := errors.New("runtime stopped")
	h := &runtimeHandle{exited: make(chan error, 1)}
	h.exited <- boom
	for i := range 2 {
		if _, exited := h.exitedNow(); !exited {
			t.Fatalf("look %d did not observe the finished runtime", i+1)
		}
	}
	if err := h.wait(); !errors.Is(err, boom) {
		t.Fatalf("wait = %v, want the cached %v", err, boom)
	}
	if err := h.wait(); !errors.Is(err, boom) {
		t.Fatalf("second wait = %v, want the same result", err)
	}
}

func TestAwaitReady_ReportsCallerCancellation(t *testing.T) {
	s := &stubService{neverServes: true, block: true}
	d := Deps{newClient: func(string) controlClient { return s }}.withDefaults()
	d.runService = s.run
	ctx, cancel := context.WithCancel(context.Background())
	h := d.startRuntime(ctx, svc.Config{})
	cancel()

	err := d.awaitReady(ctx, make(chan struct{}), h)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	h.wait()
}

func TestExitedBeforeServing_NamesACleanStop(t *testing.T) {
	if err := exitedBeforeServing(nil); err == nil || !strings.Contains(err.Error(), "before it began serving") {
		t.Fatalf("err = %v, want a failed-start error", err)
	}
}

func TestReadLogTail_KeepsTheEndOfTheOutputOnOneLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), logFileName)
	if _, ok := readPIDFile(path); ok {
		t.Fatal("precondition: the log must not exist yet")
	}
	if tail := readLogTail(path); tail != "" {
		t.Errorf("a missing log has no tail, got %q", tail)
	}
	body := "dropped-prefix\n" + strings.Repeat("x", logTailBytes) + "\nfirst line\n\nsecond line\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	tail := readLogTail(path)
	if !strings.Contains(tail, "first line / second line") {
		t.Errorf("tail = %q, want the closing lines joined", tail)
	}
	if strings.Contains(tail, "dropped-prefix") {
		t.Error("the tail must drop everything beyond the quoted window")
	}
}

func TestSleepUntilNextProbe_WaitsWhenTheContextIsLive(t *testing.T) {
	start := time.Now()
	if err := sleepUntilNextProbe(context.Background()); err != nil {
		t.Fatalf("sleepUntilNextProbe: %v", err)
	}
	if elapsed := time.Since(start); elapsed < readyPollInterval {
		t.Errorf("returned after %s, want at least one poll interval", elapsed)
	}
}
