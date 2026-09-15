package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GDELT — the world's news, machine-coded into events with coordinates.
//
// WHAT THIS IS AND IS NOT
// GDELT reads news in a hundred languages every fifteen minutes and codes
// each article into who-did-what-to-whom, with a place. It is the widest net
// there is, and it is a NET: the coding is automatic, an obituary can come out
// as "coercion", and a third of events are placed at a country's centroid
// because the article named no city. An earlier pass measured that and
// rejected the API on those grounds.
//
// This layer takes the other route GDELT itself recommends: the raw
// fifteen-minute export, which is bulk, rate-limit-free, and carries a
// PRECISION CODE per event. Only city-level placements are kept, only conflict
// classes, only events several sources mention. What survives is labelled as
// machine-coded on every point, so it is read as "the news says something
// happened here" — a lead — and never as a verified event.
//
// The API endpoints are not used: the GEO API answers 404 to its own
// documented example and the DOC API throttles below its stated limit.
const gdeltLastUpdateURL = "https://data.gdeltproject.org/gdeltv2/lastupdate.txt"

const (
	// Files kept: six hours of fifteen-minute exports.
	gdeltWindow = 24
	// An event mentioned by fewer sources is one outlet's coding.
	gdeltMinMentions = 3
)

// GDELT 2.0 event columns, zero-based. The file has no header.
const (
	colGlobalEventID = 0
	colDay           = 1
	colActor1Name    = 6
	colActor2Name    = 16
	colEventCode     = 26
	colEventRootCode = 28
	colQuadClass     = 29
	colGoldstein     = 30
	colNumMentions   = 31
	colNumArticles   = 33
	colAvgTone       = 34
	colGeoType       = 51
	colGeoFullname   = 52
	colGeoCountry    = 53
	colGeoLat        = 56
	colGeoLon        = 57
	colDateAdded     = 59
	colSourceURL     = 60
)

type gdeltEvent struct {
	id       string
	added    time.Time
	actor1   string
	actor2   string
	code     string
	root     string
	quad     int
	gold     float64
	mentions int
	articles int
	tone     float64
	place    string
	country  string
	lat, lon float64
	url      string
}

type GDELT struct {
	client *http.Client

	mu     sync.Mutex
	files  []string                // export URLs already ingested, oldest first
	events map[string][]gdeltEvent // per file
}

func NewGDELT() *GDELT {
	return &GDELT{client: NewClient(60 * time.Second), events: map[string][]gdeltEvent{}}
}

func (g *GDELT) Name() string { return "news_events" }

// A new export every fifteen minutes; asking sooner re-reads the same file.
func (g *GDELT) Interval() time.Duration { return 15 * time.Minute }

func (g *GDELT) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, g.client, gdeltLastUpdateURL, nil)
	if err != nil {
		return nil, fmt.Errorf("gdelt: lastupdate: %w", err)
	}
	exportURL := ""
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && strings.HasSuffix(f[2], ".export.CSV.zip") {
			exportURL = strings.Replace(f[2], "http://", "https://", 1)
		}
	}
	if exportURL == "" {
		return nil, fmt.Errorf("gdelt: no export in lastupdate")
	}

	g.mu.Lock()
	seen := g.events[exportURL] != nil
	g.mu.Unlock()
	if !seen {
		evs, err := g.ingest(ctx, exportURL)
		if err != nil {
			return nil, fmt.Errorf("gdelt: %w", err)
		}
		g.mu.Lock()
		g.events[exportURL] = evs
		g.files = append(g.files, exportURL)
		for len(g.files) > gdeltWindow {
			delete(g.events, g.files[0])
			g.files = g.files[1:]
		}
		g.mu.Unlock()
	}

	return g.points(), nil
}

// ingest downloads one export and keeps the events worth drawing.
func (g *GDELT) ingest(ctx context.Context, url string) ([]gdeltEvent, error) {
	b, err := getBody(ctx, g.client, url, nil)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil || len(zr.File) == 0 {
		return nil, fmt.Errorf("export %d bytes is not a zip: %v", len(b), err)
	}
	f, err := zr.File[0].Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.Comma = '\t'
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var out []gdeltEvent
	total := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue
		}
		total++
		if len(rec) <= colSourceURL {
			continue
		}
		// CITY PRECISION ONLY. Type 1 is a country centroid, 2 and 5 are
		// states; a mark in the middle of Brazil says nothing.
		if t := rec[colGeoType]; t != "3" && t != "4" {
			continue
		}
		quad, _ := strconv.Atoi(rec[colQuadClass])
		// Conflict classes only: verbal (threats, protests) and material
		// (assaults, fights). Cooperation is news too, but not the kind a
		// globe of hazards and conflict is for.
		if quad != 3 && quad != 4 {
			continue
		}
		mentions, _ := strconv.Atoi(rec[colNumMentions])
		if mentions < gdeltMinMentions {
			continue
		}
		lat, e1 := strconv.ParseFloat(rec[colGeoLat], 64)
		lon, e2 := strconv.ParseFloat(rec[colGeoLon], 64)
		if e1 != nil || e2 != nil || lat == 0 && lon == 0 {
			continue
		}
		gold, _ := strconv.ParseFloat(rec[colGoldstein], 64)
		tone, _ := strconv.ParseFloat(rec[colAvgTone], 64)
		articles, _ := strconv.Atoi(rec[colNumArticles])
		added, _ := time.Parse("20060102150405", rec[colDateAdded])

		out = append(out, gdeltEvent{
			id: rec[colGlobalEventID], added: added.UTC(),
			actor1: rec[colActor1Name], actor2: rec[colActor2Name],
			code: rec[colEventCode], root: rec[colEventRootCode], quad: quad,
			gold: gold, mentions: mentions, articles: articles, tone: tone,
			place: rec[colGeoFullname], country: rec[colGeoCountry],
			lat: lat, lon: lon, url: rec[colSourceURL],
		})
	}
	slog.Info("gdelt: export ingested", "events", total, "kept", len(out))
	return out, nil
}

// points merges the window into one mark per place-and-kind, so ten outlets
// reporting the same clash are one mark with ten mentions, not ten marks.
func (g *GDELT) points() []Point {
	g.mu.Lock()
	defer g.mu.Unlock()

	type agg struct {
		ev       gdeltEvent
		mentions int
		count    int
		latest   time.Time
	}
	byKey := map[string]*agg{}
	for _, file := range g.files {
		for _, e := range g.events[file] {
			key := fmt.Sprintf("%.2f,%.2f|%s", e.lat, e.lon, e.root)
			a := byKey[key]
			if a == nil {
				a = &agg{ev: e}
				byKey[key] = a
			}
			a.mentions += e.mentions
			a.count++
			if e.added.After(a.latest) {
				a.latest = e.added
			}
			if e.mentions > a.ev.mentions {
				a.ev = e // the most-reported coding speaks for the place
			}
		}
	}

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	points := make([]Point, 0, len(keys))
	for _, k := range keys {
		a := byKey[k]
		e := a.ev
		kind := cameoRoot(e.root)
		label := kind
		if e.actor1 != "" && e.actor2 != "" {
			label = fmt.Sprintf("%s — %s → %s", kind, titleCase(e.actor1), titleCase(e.actor2))
		} else if e.actor1 != "" {
			label = fmt.Sprintf("%s — %s", kind, titleCase(e.actor1))
		}
		props := map[string]any{
			"kind":       kind,
			"cameo_code": e.code,
			"class":      quadName(e.quad),
			"goldstein":  e.gold,
			"mentions":   a.mentions,
			"events":     a.count,
			"tone":       float64(int(e.tone*10)) / 10,
			"place":      e.place,
			"country":    e.country,
			"source":     e.url,
			// What a reader must know before believing it.
			"precision": "city, machine-coded from news",
		}
		if e.actor1 != "" {
			props["actor1"] = titleCase(e.actor1)
		}
		if e.actor2 != "" {
			props["actor2"] = titleCase(e.actor2)
		}
		points = append(points, Point{
			ID:    "gdelt-" + strings.NewReplacer(",", "_", "|", "-", ".", "").Replace(k),
			Lat:   e.lat,
			Lon:   e.lon,
			Label: label,
			Time:  a.latest,
			Props: props,
		})
	}
	return points
}

// cameoRoot names the CAMEO root code, which is the level a viewer can read.
func cameoRoot(root string) string {
	switch root {
	case "10":
		return "demand"
	case "11":
		return "disapproval"
	case "12":
		return "rejection"
	case "13":
		return "threat"
	case "14":
		return "protest"
	case "15":
		return "force posture"
	case "16":
		return "reduced relations"
	case "17":
		return "coercion"
	case "18":
		return "assault"
	case "19":
		return "fighting"
	case "20":
		return "mass violence"
	}
	return "conflict"
}

func quadName(q int) string {
	switch q {
	case 3:
		return "verbal conflict"
	case 4:
		return "material conflict"
	}
	return "other"
}

// GDELT actor names are UPPER CASE; "UNITED STATES" reads better as a name.
func titleCase(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}
