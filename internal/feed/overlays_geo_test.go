package feed

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestGeopoliticalOverlaysShape needs no network: every entry must be a
// usable XYZ template with a distinct id that does not collide with the
// existing catalogue.
func TestGeopoliticalOverlaysShape(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range Overlays() {
		seen[o.ID] = true
	}
	for _, o := range GeopoliticalOverlays() {
		if seen[o.ID] {
			t.Errorf("%s: duplicate overlay id", o.ID)
		}
		seen[o.ID] = true
		for _, ph := range []string{"{z}", "{x}", "{y}"} {
			if !strings.Contains(o.URL, ph) {
				t.Errorf("%s: URL missing %s: %s", o.ID, ph, o.URL)
			}
		}
		if o.MaxZoom <= 0 || o.Label == "" || o.Credit == "" || o.Description == "" || o.Updated == "" {
			t.Errorf("%s: incomplete metadata: %+v", o.ID, o)
		}
	}
}

// tileURL substitutes one tile address into an XYZ template.
func tileURL(tmpl string, z, x, y int) string {
	r := strings.NewReplacer("{z}", fmt.Sprint(z), "{x}", fmt.Sprint(x), "{y}", fmt.Sprint(y))
	return r.Replace(tmpl)
}

// fetchTile downloads a tile and asserts it is an image of useful size.
func fetchTile(t *testing.T, ctx context.Context, url string) (string, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		t.Fatalf("%s: read: %v", url, err)
	}
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: HTTP %d %s", url, resp.StatusCode, ct)
	}
	if !strings.HasPrefix(ct, "image/") {
		t.Fatalf("%s: Content-Type %q, want image/*", url, ct)
	}
	png := bytes.HasPrefix(body, []byte("\x89PNG"))
	jpg := bytes.HasPrefix(body, []byte("\xff\xd8\xff"))
	if !png && !jpg {
		t.Fatalf("%s: body is not PNG or JPEG (first bytes % x)", url, body[:min(8, len(body))])
	}
	if len(body) <= 1024 {
		t.Fatalf("%s: only %d bytes — an empty or placeholder tile", url, len(body))
	}
	return ct, len(body)
}

// TestLiveGeopoliticalOverlays fetches one real tile per overlay, and for the
// daily layers a second tile with an explicit ISO date in place of "default",
// so a change to GIBS's path grammar fails here rather than on the globe.
func TestLiveGeopoliticalOverlays(t *testing.T) {
	ctx := liveOrSkip(t)
	// Sea ice is transparent away from the poles, so probe an Arctic tile
	// for it; everything else gets the standard mid-latitude probe.
	probe := map[string][3]int{
		"gibs_sea_ice_concentration": {3, 4, 0},
	}
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	for _, o := range GeopoliticalOverlays() {
		z, x, y := 3, 4, 2
		if p, ok := probe[o.ID]; ok {
			z, x, y = p[0], p[1], p[2]
		}
		u := tileURL(o.URL, z, x, y)
		ct, n := fetchTile(t, ctx, u)
		t.Logf("%s: %s %d bytes  %s", o.ID, ct, n, u)

		if strings.Contains(o.URL, "/default/default/") {
			dated := strings.Replace(o.URL, "/default/default/", "/default/"+yesterday+"/", 1)
			u = tileURL(dated, z, x, y)
			ct, n = fetchTile(t, ctx, u)
			t.Logf("%s: dated %s  %s %d bytes", o.ID, yesterday, ct, n)
		}
	}
}
