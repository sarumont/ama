package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/sarumont/ama/internal/manifest"
	"github.com/sarumont/ama/internal/subtitle"
)

// readBundle unpacks a debug bundle body into name -> contents.
func readBundle(t *testing.T, body []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("reading %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = string(data)
	}
}

func TestHandleDebugBundleUnknownID404s(t *testing.T) {
	srv := newHandlerTestServer(t, testdataMovies, testdataMusic)
	rec := get(t, srv, "/history/no-such-id/debug.tgz")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandleDebugBundle(t *testing.T) {
	root := copyFixtureDir(t, testdataMovies)
	srv := newHandlerTestServer(t, root, "")
	const id = "11111111-1111-1111-1111-111111111111"
	manifestPath := filepath.Join(root, "Iron Man 3 (2013)", "Iron Man 3 (2013).manifest.json")
	sidecarPath := filepath.Join(root, "Iron Man 3 (2013)", "Iron Man 3 (2013)"+subtitle.SidecarSuffix)

	// Manifest only: a rip from before per-rip logs and subtitle sidecars.
	rec := get(t, srv, "/history/"+id+"/debug.tgz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/gzip" {
		t.Errorf("Content-Type = %q, want application/gzip", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="Iron Man 3 (2013).debug.tgz"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	files := readBundle(t, rec.Body.Bytes())
	if got := keys(files); !reflect.DeepEqual(got, []string{"manifest.json"}) {
		t.Fatalf("manifest-only bundle files = %v, want [manifest.json]", got)
	}
	want, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if files["manifest.json"] != string(want) {
		t.Errorf("manifest.json in bundle differs from the manifest on disk")
	}

	// Full rip: log and subtitle sidecar alongside the manifest.
	if err := os.WriteFile(manifest.LogPath(manifestPath), []byte("rip log\n"), 0o644); err != nil {
		t.Fatalf("writing log: %v", err)
	}
	if err := os.WriteFile(sidecarPath, []byte(`{"streams":[]}`), 0o644); err != nil {
		t.Fatalf("writing sidecar: %v", err)
	}
	files = readBundle(t, get(t, srv, "/history/"+id+"/debug.tgz").Body.Bytes())
	if got := keys(files); !reflect.DeepEqual(got, []string{"manifest.json", "rip.txt", "subtitles.json"}) {
		t.Fatalf("full bundle files = %v, want manifest.json, rip.txt, subtitles.json", got)
	}
	if files["rip.txt"] != "rip log\n" || files["subtitles.json"] != `{"streams":[]}` {
		t.Errorf("bundle contents = %v", files)
	}
}

func TestHandleHistoryDetailLinksDebugBundle(t *testing.T) {
	root := copyFixtureDir(t, testdataMovies)
	srv := newHandlerTestServer(t, root, "")
	const id = "11111111-1111-1111-1111-111111111111"
	mustContain(t, get(t, srv, "/history/"+id).Body.String(), `href="/history/`+id+`/debug.tgz"`)
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
