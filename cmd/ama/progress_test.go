package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/sarumont/ama/internal/manifest"
)

func TestProgressRecorderThrottles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rip.manifest.json")
	if err := manifest.Write(path, manifest.New(manifest.DiscTypeBluRay, "/dev/sr0")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	r := newProgressRecorder(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.now = func() time.Time { return now }

	steps := []struct {
		advance time.Duration
		op      string
		percent float64
		wantOp  string
		wantPct float64
	}{
		{0, "Scanning", 10, "Scanning", 10},            // first report always lands
		{time.Second, "Saving", 20, "Scanning", 10},    // within interval: dropped
		{progressInterval, "Saving", 30, "Saving", 30}, // interval elapsed
		{progressInterval - time.Nanosecond, "Saving", 40, "Saving", 30},
		{0, "Saving", 100, "Saving", 100}, // completion always lands
		{0, "Saving", 50, "Saving", 100},  // within interval: dropped
		{progressInterval, "Saving", 100, "Saving", 100},
		{0, "Analyzing", 100, "Analyzing", 100}, // new operation's completion lands
	}
	for i, s := range steps {
		now = now.Add(s.advance)
		r.record(s.op, s.percent)
		m, err := manifest.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		if p := m.Progress; p == nil || p.Operation != s.wantOp || p.Percent != s.wantPct {
			t.Errorf("step %d: progress = %+v, want {%s %v}", i, p, s.wantOp, s.wantPct)
		}
	}
}
