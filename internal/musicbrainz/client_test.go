package musicbrainz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("reading fixture %s: %v", name, err)
	}
	return data
}

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New("ama-test/0.0 ( https://example.invalid )", srv.Client(), srv.URL)
}

func TestByDiscIDReturnsReleases(t *testing.T) {
	var got *http.Request
	body := fixture(t, "discid_match.json")
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})

	releases, err := client.ByDiscID(context.Background(), "T3STmatchD1scIDXXXXXXXXXXXX-")
	if err != nil {
		t.Fatalf("ByDiscID: %v", err)
	}

	want := []Release{
		{
			MBReleaseID:      "22222222-2222-2222-2222-222222222222",
			MBReleaseGroupID: "33333333-3333-3333-3333-333333333333",
			Artist:           "Jamestown Revival",
			Album:            "The Education of a Wandering Man (Early CD pressing) (Disc 2 of 2)",
			Year:             2014,
			Date:             "2014-06-10",
			Country:          "US",
			Status:           "Official",
			Barcode:          "888750534922",
			Packaging:        "Digipak",
			Format:           "CD",
			MediaPosition:    2,
			TrackCount:       2,
			Label:            "Republic Records",
			CatalogNumber:    "88875053492",
			CoverArtURL:      "https://coverartarchive.org/release/22222222-2222-2222-2222-222222222222/front-250",
			Tracks: []Track{
				{Number: 1, Title: "Where I Need to Be", DurationSeconds: 207},
				{Number: 2, Title: "California (Cast Iron Soul)", DurationSeconds: 231},
			},
		},
		{
			MBReleaseID:      "44444444-4444-4444-4444-444444444444",
			MBReleaseGroupID: "33333333-3333-3333-3333-333333333333",
			Artist:           "Jamestown Revival & Friends",
			Album:            "The Education of a Wandering Man (Deluxe) (Deluxe edition)",
			Year:             2015,
			Date:             "2015",
			Country:          "US",
			Status:           "Official",
			Barcode:          "888750535220",
			Packaging:        "Jewel Case",
			Format:           "CD",
			MediaPosition:    1,
			TrackCount:       1,
			Label:            "Republic Records",
			CatalogNumber:    "88875053522",
			Tracks: []Track{
				{Number: 1, Title: "Where I Need to Be", DurationSeconds: 207},
			},
		},
	}
	if len(releases) != len(want) {
		t.Fatalf("ByDiscID returned %d releases, want %d: %+v", len(releases), len(want), releases)
	}
	for i := range want {
		if !equalRelease(releases[i], want[i]) {
			t.Errorf("releases[%d] = %+v, want %+v", i, releases[i], want[i])
		}
	}

	if path := "/discid/T3STmatchD1scIDXXXXXXXXXXXX-"; got.URL.Path != path {
		t.Errorf("path = %q, want %q", got.URL.Path, path)
	}
	if inc := got.URL.Query().Get("inc"); inc != "recordings+artist-credits+release-groups+labels" {
		t.Errorf("inc param = %q, want %q", inc, "recordings+artist-credits+release-groups+labels")
	}
	if ua := got.Header.Get("User-Agent"); ua == "" {
		t.Error("User-Agent header was not sent")
	}
}

func TestToReleaseKeepsLabelInfoTogether(t *testing.T) {
	tests := []struct {
		name          string
		labelInfo     []labelInfoJSON
		wantLabel     string
		wantCatalogNo string
	}{
		{
			name: "prefers complete pair",
			labelInfo: []labelInfoJSON{
				{Label: labelJSON{Name: "Sparse Label"}},
				{CatalogNumber: "SPARSE-CAT"},
				{Label: labelJSON{Name: "Complete Label"}, CatalogNumber: "COMPLETE-CAT"},
			},
			wantLabel:     "Complete Label",
			wantCatalogNo: "COMPLETE-CAT",
		},
		{
			name: "fallback does not combine entries",
			labelInfo: []labelInfoJSON{
				{Label: labelJSON{Name: "Label A"}},
				{CatalogNumber: "CAT-B"},
			},
			wantLabel: "Label A",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := (releaseJSON{LabelInfo: tt.labelInfo}).toRelease("")
			if got.Label != tt.wantLabel || got.CatalogNumber != tt.wantCatalogNo {
				t.Errorf("label/catalog = %q/%q, want %q/%q",
					got.Label, got.CatalogNumber, tt.wantLabel, tt.wantCatalogNo)
			}
		})
	}
}

// TestByDiscIDAlbumMatchesWhipperReleaseTitle pins Album to whipper's %d
// rendering (disambiguation, disc N of M, medium title) and Tracks to the
// medium the disc ID actually matched, not the release's first medium.
func TestByDiscIDAlbumMatchesWhipperReleaseTitle(t *testing.T) {
	body := fixture(t, "discid_multidisc.json")
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	})

	releases, err := client.ByDiscID(context.Background(), "fycwEKoS8tQPZ0v307GDz3bEytA-")
	if err != nil {
		t.Fatalf("ByDiscID: %v", err)
	}

	disc2 := []Track{{Number: 1, Title: "Where Boys Fear to Tread", DurationSeconds: 262}}
	want := []struct {
		album  string
		tracks []Track
	}{
		{"Mellon Collie and the Infinite Sadness (Disc 2 of 2): Twilight to Starlight", disc2},
		{"Mellon Collie and the Infinite Sadness (30th anniversary edition, remastered) (Disc 2 of 4): Twilight to Starlight", disc2},
		{"Weezer (Gold Album)", []Track{{Number: 1, Title: "My Name Is Jonas", DurationSeconds: 205}}},
	}
	if len(releases) != len(want) {
		t.Fatalf("ByDiscID returned %d releases, want %d", len(releases), len(want))
	}
	for i, w := range want {
		if releases[i].Album != w.album {
			t.Errorf("releases[%d].Album = %q, want %q", i, releases[i].Album, w.album)
		}
		if !slices.Equal(releases[i].Tracks, w.tracks) {
			t.Errorf("releases[%d].Tracks = %+v, want %+v", i, releases[i].Tracks, w.tracks)
		}
	}
}

func TestByDiscIDNotFoundIsNotAnError(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error": "Not Found"}`))
	})

	releases, err := client.ByDiscID(context.Background(), "N0MATCHd1scIDYYYYYYYYYYYY-")
	if err != nil {
		t.Fatalf("ByDiscID: %v", err)
	}
	if len(releases) != 0 {
		t.Errorf("ByDiscID returned %d releases for a 404, want 0", len(releases))
	}
}

// recordSleeps swaps client's retry sleep for one that records each delay
// instead of waiting.
func recordSleeps(client *Client) *[]time.Duration {
	var slept []time.Duration
	client.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	return &slept
}

func TestByDiscIDRetriesRateLimitThenSucceeds(t *testing.T) {
	limited := fixture(t, "rate_limited.json")
	match := fixture(t, "discid_match.json")
	requests := 0
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(limited)
			return
		}
		_, _ = w.Write(match)
	})
	slept := recordSleeps(client)

	releases, err := client.ByDiscID(context.Background(), "anything")
	if err != nil {
		t.Fatalf("ByDiscID: %v", err)
	}
	if len(releases) == 0 {
		t.Fatal("got no releases after retrying")
	}
	if requests != 3 {
		t.Errorf("requests = %d, want 3", requests)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !slices.Equal(*slept, want) {
		t.Errorf("slept %v, want %v (doubling backoff with no Retry-After)", *slept, want)
	}
}

func TestByDiscIDRateLimited(t *testing.T) {
	body := fixture(t, "rate_limited.json")
	requests := 0
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(body)
	})
	slept := recordSleeps(client)

	_, err := client.ByDiscID(context.Background(), "anything")
	if requests != maxAttempts {
		t.Errorf("requests = %d, want %d", requests, maxAttempts)
	}
	if want := []time.Duration{2 * time.Second, 2 * time.Second}; !slices.Equal(*slept, want) {
		t.Errorf("slept %v, want %v (Retry-After honoured)", *slept, want)
	}
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want errors.Is(err, ErrRateLimited)", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError in the chain", err)
	}
	if apiErr.RetryAfter.Seconds() != 2 {
		t.Errorf("RetryAfter = %v, want 2s", apiErr.RetryAfter)
	}
}

func TestByDiscIDRequiresDiscID(t *testing.T) {
	client := New("", nil, "")
	if _, err := client.ByDiscID(context.Background(), ""); err == nil {
		t.Fatal("ByDiscID: want error for an empty disc id, got nil")
	}
}

func equalRelease(a, b Release) bool {
	if a.MBReleaseID != b.MBReleaseID || a.MBReleaseGroupID != b.MBReleaseGroupID ||
		a.Artist != b.Artist || a.Album != b.Album || a.Year != b.Year ||
		a.Date != b.Date || a.Country != b.Country || a.Status != b.Status ||
		a.Barcode != b.Barcode || a.Packaging != b.Packaging || a.Format != b.Format ||
		a.MediaPosition != b.MediaPosition || a.TrackCount != b.TrackCount ||
		a.Label != b.Label || a.CatalogNumber != b.CatalogNumber || a.CoverArtURL != b.CoverArtURL {
		return false
	}
	if len(a.Tracks) != len(b.Tracks) {
		return false
	}
	for i := range a.Tracks {
		if a.Tracks[i] != b.Tracks[i] {
			return false
		}
	}
	return true
}
