package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
)

// ripLog tees the daemon's log records into a per-rip file (manifest.LogPath)
// while a rip is in flight, so the web UI's history detail page can show the
// full log for that rip. The daemon drives a single drive, one disc at a
// time ("the drive is the queue", docs/CLAUDE.md), so at most one file is
// open; records logged while none is open go to the daemon's normal output
// only.
type ripLog struct {
	mu   sync.Mutex
	f    *os.File
	file slog.Handler
}

// start opens (appending) the log file at path and tees records into it until
// the returned stop func is called.
func (r *ripLog) start(path string) (stop func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening rip log %s: %w", path, err)
	}
	r.mu.Lock()
	r.f = f
	// No level option: ripLogHandler.Enabled already gates on the daemon's
	// own level, and Handle does not re-check it.
	r.file = slog.NewTextHandler(f, nil)
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.f == f {
			r.f, r.file = nil, nil
		}
		_ = f.Close()
	}, nil
}

// handler wraps inner so every record it handles is also written to the
// active rip's log file, if any.
func (r *ripLog) handler(inner slog.Handler) slog.Handler {
	return &ripLogHandler{inner: inner, rl: r}
}

// ripLogHandler is the slog.Handler ripLog.handler returns. ops replays any
// WithAttrs/WithGroup calls onto the file handler, which is created per rip
// and so cannot be derived once up front the way inner is.
type ripLogHandler struct {
	inner slog.Handler
	rl    *ripLog
	ops   []func(slog.Handler) slog.Handler
}

func (h *ripLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *ripLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	err := h.inner.Handle(ctx, rec)

	h.rl.mu.Lock()
	defer h.rl.mu.Unlock()
	if h.rl.file != nil {
		fh := h.rl.file
		for _, op := range h.ops {
			fh = op(fh)
		}
		_ = fh.Handle(ctx, rec.Clone())
	}
	return err
}

func (h *ripLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h.with(h.inner.WithAttrs(attrs), func(fh slog.Handler) slog.Handler { return fh.WithAttrs(attrs) })
}

func (h *ripLogHandler) WithGroup(name string) slog.Handler {
	return h.with(h.inner.WithGroup(name), func(fh slog.Handler) slog.Handler { return fh.WithGroup(name) })
}

func (h *ripLogHandler) with(inner slog.Handler, op func(slog.Handler) slog.Handler) slog.Handler {
	return &ripLogHandler{inner: inner, rl: h.rl, ops: append(append([]func(slog.Handler) slog.Handler{}, h.ops...), op)}
}
