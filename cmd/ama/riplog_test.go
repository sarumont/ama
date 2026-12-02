package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/manifest"
)

func TestRipLogTeesOnlyWhileStarted(t *testing.T) {
	var stdout bytes.Buffer
	rl := &ripLog{}
	log := slog.New(rl.handler(slog.NewTextHandler(&stdout, nil)))
	path := filepath.Join(t.TempDir(), "rip.log")

	log.Info("before start")
	stop, err := rl.start(path)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	log.With("device", "/dev/sr1").Warn("during rip")
	stop()
	log.Info("after stop")

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading rip log: %v", err)
	}
	if s := string(got); !strings.Contains(s, `msg="during rip" device=/dev/sr1`) ||
		strings.Contains(s, "before start") || strings.Contains(s, "after stop") {
		t.Errorf("rip log = %q, want only the during-rip record with its attrs", s)
	}
	for _, msg := range []string{"before start", "during rip", "after stop"} {
		if !strings.Contains(stdout.String(), msg) {
			t.Errorf("stdout missing %q: %q", msg, stdout.String())
		}
	}
}

func TestNewDaemonLogsIntoRipLog(t *testing.T) {
	d, err := newDaemon(config.Default(), newTestLogger())
	if err != nil {
		t.Fatalf("newDaemon: %v", err)
	}
	manifestPath := filepath.Join(t.TempDir(), "x.manifest.json")

	stop := d.startRipLog(manifestPath)
	d.log.Info("CD detected", "device", "/dev/sr1")
	stop()

	got, err := os.ReadFile(manifest.LogPath(manifestPath))
	if err != nil || !strings.Contains(string(got), `msg="CD detected" device=/dev/sr1`) {
		t.Errorf("rip log = %q, %v; want the daemon's record", got, err)
	}
}

func TestRelocateMovesRipLog(t *testing.T) {
	root := t.TempDir()
	m := manifest.New(manifest.DiscTypeCD, "/dev/sr1")
	oldPath := manifest.Path(root, m)
	if err := manifest.Write(oldPath, m); err != nil {
		t.Fatalf("writing initial manifest: %v", err)
	}
	if err := os.WriteFile(manifest.LogPath(oldPath), []byte("log\n"), 0o644); err != nil {
		t.Fatalf("writing log: %v", err)
	}

	m.Identification.Artist, m.Identification.Album = "Artist", "Album"
	newPath, err := relocate(root, m, oldPath)
	if err != nil {
		t.Fatalf("relocate: %v", err)
	}
	if got, err := os.ReadFile(manifest.LogPath(newPath)); err != nil || string(got) != "log\n" {
		t.Errorf("log at new path = %q, %v; want moved log", got, err)
	}
	if _, err := os.Stat(filepath.Dir(oldPath)); !os.IsNotExist(err) {
		t.Errorf("old directory still exists after the log moved out: %v", err)
	}
}
