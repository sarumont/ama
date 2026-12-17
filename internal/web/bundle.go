package web

// This file implements "GET /history/:id/debug.tgz": one rip's manifest, its
// rip log and its subtitle sidecar, gzipped into a tar, so a rip that went
// wrong can be sent to whoever is debugging it. It is read-only.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/subtitle"
)

// bundleFile is one file to put in a debug bundle: its name inside the
// archive and where it is on disk. A file that does not exist is left out.
type bundleFile struct {
	name string
	path string
}

// handleDebugBundle serves a rip's debug bundle, 404ing for an unknown id. The
// archive is built in memory first, so a read error can still become a 500
// rather than a truncated download.
func (s *Server) handleDebugBundle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entries, err := s.loadManifests()
	if err != nil {
		s.log.Error("loading manifests", "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not read manifests.")
		return
	}
	entry, ok := findManifest(entries, id)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "Not Found", fmt.Sprintf("No manifest with id %q.", id))
		return
	}

	base := strings.TrimSuffix(entry.Path, ".manifest.json")
	var buf bytes.Buffer
	if err := writeDebugBundle(&buf, []bundleFile{
		{name: "manifest.json", path: entry.Path},
		{name: "rip.txt", path: manifest.LogPath(entry.Path)},
		{name: "subtitles.json", path: base + subtitle.SidecarSuffix},
	}); err != nil {
		s.log.Error("building debug bundle", "id", id, "err", err)
		s.renderError(w, r, http.StatusInternalServerError, "Error", "Could not build the debug bundle.")
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	// FormatMediaType quotes the name per RFC 2183, and switches to the
	// RFC 5987 filename*= form for non-ASCII titles.
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(base) + ".debug.tgz"})
	w.Header().Set("Content-Disposition", disposition)
	_, _ = w.Write(buf.Bytes())
}

// writeDebugBundle writes files that exist to w as a gzipped tar. A missing
// file is skipped, since a rip may predate its log or have no subtitle
// sidecar; any other read error fails the bundle.
func writeDebugBundle(w io.Writer, files []bundleFile) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now()
	for _, f := range files {
		data, err := os.ReadFile(f.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", f.path, err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(data)), ModTime: now}); err != nil {
			return fmt.Errorf("writing %s header: %w", f.name, err)
		}
		if _, err := tw.Write(data); err != nil {
			return fmt.Errorf("writing %s: %w", f.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("closing tar: %w", err)
	}
	return gz.Close()
}
