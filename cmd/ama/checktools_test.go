package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sarumont/ama/config"
	"github.com/sarumont/ama/internal/bluray"
	"github.com/sarumont/ama/internal/cd"
	"github.com/sarumont/ama/internal/disc"
	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/subtitle"
	"github.com/sarumont/ama/internal/web"
)

// toolRunner fakes every external tool checkTools probes: a tool named in
// missing fails as exec does for a binary not on PATH; any other tool
// answers with mkvmerge-shaped version output (the only probe that parses
// it).
type toolRunner struct{ missing string }

func (r toolRunner) out(name string) ([]byte, error) {
	if name == r.missing {
		return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return []byte("mkvmerge v80.0.0 ('Roundabout') 64-bit\n"), nil
}

func (r toolRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	return r.out(name)
}

func (r toolRunner) RunCapture(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
	out, err := r.out(name)
	return out, nil, err
}

// blurayRunner adapts toolRunner to bluray.CommandRunner.
type blurayRunner struct{ toolRunner }

func (r blurayRunner) Run(_ context.Context, name string, _ func([]byte) error, _ ...string) error {
	_, err := r.out(name)
	return err
}

// toolDaemon builds a daemon whose tool probes all go through toolRunner.
// subtitle.Converter looks its tools up on PATH, so they are pointed at sh
// (always present) unless they are the missing one.
func toolDaemon(t *testing.T, missing string) *daemon {
	t.Helper()
	cfg := config.Default()
	srv, err := web.New(web.Options{Config: cfg, Logger: newTestLogger()})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	r := toolRunner{missing: missing}
	lookPath := func(name string) string {
		if name == missing {
			return "ama-test-no-such-" + name
		}
		return "sh"
	}
	return &daemon{
		cfg:               cfg,
		log:               newTestLogger(),
		web:               srv,
		bluray:            &bluray.Client{Runner: blurayRunner{r}},
		cd:                &cd.Client{Runner: r},
		subtitleAnalyzer:  &subtitle.Analyzer{Runner: r},
		subtitleConverter: &subtitle.Converter{FFmpegPath: lookPath("ffmpeg"), PGSRipPath: lookPath("pgsrip")},
		subtitleMuxer:     &subtitle.Muxer{Runner: r},
	}
}

func TestCheckToolsDisablesKindWithMissingTool(t *testing.T) {
	tests := []struct {
		missing  string
		disabled disc.DiscKind
	}{
		{"makemkvcon", disc.KindBluRay},
		{"ffprobe", disc.KindBluRay},
		{"ffmpeg", disc.KindBluRay},
		{"pgsrip", disc.KindBluRay},
		{"mkvmerge", disc.KindBluRay},
		{"whipper", disc.KindCD},
	}
	for _, tt := range tests {
		t.Run(tt.missing, func(t *testing.T) {
			d := toolDaemon(t, tt.missing)
			if err := d.checkTools(context.Background()); err != nil {
				t.Fatalf("checkTools() = %v, want nil: a missing tool must not stop the daemon", err)
			}
			if len(d.disabled) != 1 {
				t.Fatalf("disabled = %v, want only %v", d.disabled, tt.disabled)
			}
			reason := d.disabled[tt.disabled]
			if reason == nil || !strings.Contains(reason.Error(), tt.missing) {
				t.Errorf("disabled[%v] = %v, want a reason naming %s", tt.disabled, reason, tt.missing)
			}

			rec := httptest.NewRecorder()
			d.web.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history", nil))
			if body := rec.Body.String(); !strings.Contains(body, "ripping disabled") || !strings.Contains(body, tt.missing) {
				t.Errorf("web UI shows no banner naming %s", tt.missing)
			}
		})
	}
}

func TestCheckToolsCancelledDisablesNothing(t *testing.T) {
	// whipper is missing, so without the cancellation guard CD would be
	// disabled.
	d := toolDaemon(t, "whipper")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.checkTools(ctx); err != nil {
		t.Fatalf("checkTools() = %v, want nil", err)
	}
	if len(d.disabled) != 0 {
		t.Errorf("disabled = %v, want none after a cancelled startup", d.disabled)
	}
	rec := httptest.NewRecorder()
	d.web.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history", nil))
	if strings.Contains(rec.Body.String(), "tool-banner") {
		t.Error("banner shown after a cancelled startup")
	}
}

func TestCheckToolsAllPresent(t *testing.T) {
	d := toolDaemon(t, "")
	if err := d.checkTools(context.Background()); err != nil {
		t.Fatalf("checkTools() = %v", err)
	}
	if len(d.disabled) != 0 {
		t.Errorf("disabled = %v, want none", d.disabled)
	}
}

func TestCheckToolsMakeMKVHintsAtEULA(t *testing.T) {
	d := toolDaemon(t, "makemkvcon")
	if err := d.checkTools(context.Background()); err != nil {
		t.Fatalf("checkTools() = %v", err)
	}
	if reason := d.disabled[disc.KindBluRay]; reason == nil || !strings.Contains(reason.Error(), "AMA_MAKEMKV_ACCEPT_EULA") {
		t.Errorf("reason = %v, want the EULA hint", reason)
	}
}

func TestRejectDisabled(t *testing.T) {
	tests := []struct {
		kind     disc.DiscKind
		discType manifest.DiscType
	}{
		{disc.KindBluRay, manifest.DiscTypeBluRay},
		{disc.KindCD, manifest.DiscTypeCD},
	}
	for _, tt := range tests {
		t.Run(tt.kind.String(), func(t *testing.T) {
			cfg := config.Default()
			cfg.Output.Movies = t.TempDir()
			cfg.Output.Music = t.TempDir()
			cfg.Disc.EjectOnComplete = false
			d := &daemon{cfg: cfg, log: newTestLogger()}

			d.rejectDisabled(context.Background(), "/dev/sr0", tt.kind, errors.New("whatever-tool not found in PATH"))

			root := cfg.Output.Movies
			if tt.kind == disc.KindCD {
				root = cfg.Output.Music
			}
			paths, _ := filepath.Glob(filepath.Join(root, "*", "*.manifest.json"))
			if len(paths) != 1 {
				t.Fatalf("manifests under %s = %v, want exactly one", root, paths)
			}
			m, err := manifest.Read(paths[0])
			if err != nil {
				t.Fatalf("reading manifest: %v", err)
			}
			if m.Disc.Type != tt.discType {
				t.Errorf("disc type = %q, want %q", m.Disc.Type, tt.discType)
			}
			if m.Status != manifest.StatusError {
				t.Errorf("status = %q, want error", m.Status)
			}
			if len(m.Errors) != 1 || !strings.Contains(m.Errors[0], "whatever-tool") || !strings.Contains(m.Errors[0], "disabled") {
				t.Errorf("errors = %v, want one naming the missing tool", m.Errors)
			}
		})
	}
}
