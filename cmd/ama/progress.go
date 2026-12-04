package main

import (
	"log/slog"
	"time"

	"github.com/sarumont/ama/internal/manifest"
)

// progressInterval is the minimum gap between progress writes to a
// manifest. Rip tools report progress many times a second; the queue page
// polls every 3s, so writing more often than this only costs disk I/O on
// the rip tool's output path.
const progressInterval = 2 * time.Second

// progressRecorder writes rip progress into a manifest, throttled to one
// write per progressInterval. It is called from a rip tool's output
// callback, so it must stay cheap: everything between writes is dropped.
type progressRecorder struct {
	path string
	log  *slog.Logger
	now  func() time.Time
	last time.Time
	// lastDone is the operation last written at 100%, so MakeMKV's
	// repeated final PRGV records don't each cost a write.
	lastDone string
}

func newProgressRecorder(path string, log *slog.Logger) *progressRecorder {
	return &progressRecorder{path: path, log: log, now: time.Now}
}

// record stores operation and percent (0–100) in the manifest, unless the
// previous write was less than progressInterval ago. An operation's first
// 100% report is always written, so a finished operation never sits at a
// stale 98% while the pipeline moves on. A failed write is logged, not
// returned: progress is advisory and must never fail a rip.
func (r *progressRecorder) record(operation string, percent float64) {
	now := r.now()
	done := percent >= 100
	if done && operation == r.lastDone {
		return
	}
	if !done && !r.last.IsZero() && now.Sub(r.last) < progressInterval {
		return
	}
	r.last = now
	r.lastDone = ""
	if done {
		r.lastDone = operation
	}
	p := &manifest.Progress{Operation: operation, Percent: percent, UpdatedAt: now.UTC()}
	if err := manifest.Update(r.path, func(mm *manifest.Manifest) error {
		mm.Progress = p
		return nil
	}); err != nil {
		r.log.Warn("recording rip progress", "path", r.path, "err", err)
	}
}
