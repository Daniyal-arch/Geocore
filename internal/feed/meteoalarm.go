package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Meteoalarm — official severe-weather warnings for Europe, from the national
// meteorological services, in CAP.
//
// WHY THE TRACKER SAID THIS WAS IMPOSSIBLE, AND WHY IT IS NOT
// The legacy Atom feed the registry pointed at returns 404, and "EU alerts
// remain uncovered" was recorded on that basis. The v1 API works: one JSON
// feed per country, each warning a full CAP alert with an awareness level
// (green to red) and type (wind, rain, thunderstorm, snow...). It is slow —
// 7 s for a quiet country, 54 s for Italy in a stormy week — so the countries
// are fetched in parallel and the interval is generous.
//
// THE CATCH, AND HOW IT IS HANDLED
// Alerts carry NO COORDINATES. Each names a region — "Abruzzo", "Kreis
// Nordfriesland - Küste" — with an EMMA_ID code, and the geometry behind those
// codes lives in Meteoalarm's metadata API, which answers 401. So regions are
// geocoded by name, once, and the table is kept on disk permanently; see
// geocoder.go for the rules that keep a holiday apartment from being mistaken
// for a county. A region that cannot be placed is COUNTED, not silently
// dropped, so coverage is visible in the log and can be improved.
const meteoalarmBase = "https://feeds.meteoalarm.org/api/v1/warnings/feeds-"

// Feed slugs. A country that answers 404 is remembered and not asked again
// until the process restarts, so a wrong or retired slug costs one request.
var meteoalarmCountries = []string{
	"austria", "belgium", "bosnia-herzegovina", "bulgaria", "croatia", "cyprus",
	"czechia", "denmark", "estonia", "finland", "france", "germany", "greece",
	"hungary", "iceland", "ireland", "israel", "italy", "latvia", "lithuania",
	"luxembourg", "malta", "moldova", "montenegro", "netherlands",
	"north-macedonia", "norway", "poland", "portugal", "romania", "serbia",
	"slovakia", "slovenia", "spain", "sweden", "switzerland", "ukraine",
	"united-kingdom",
}

const (
	meteoalarmWorkers = 4

	// Green is "no particular awareness required" — the absence of a warning,
	// published as one. Yellow and above is where a decision starts.
	meteoalarmMinLevel = 2
)

type Meteoalarm struct {
	client *http.Client
	geo    *geocoder

	mu   sync.Mutex
	dead map[string]bool // slugs that answered 404
}

func NewMeteoalarm() *Meteoalarm {
	return &Meteoalarm{
		client: NewClient(120 * time.Second),
		geo:    newGeocoder("meteoalarm-regions.json"),
		dead:   map[string]bool{},
	}
}

func (m *Meteoalarm) Name() string { return "eu_weather_alerts" }

// Warnings are issued hours ahead and updated a few times a day; fifteen
// minutes is prompt without leaning on services that already take a minute
// to answer.
func (m *Meteoalarm) Interval() time.Duration { return 15 * time.Minute }

// Thirty-eight feeds over four workers at up to a minute each, plus a bounded
// budget of geocoding. See Fetch for why the geocoding is bounded.
func (m *Meteoalarm) Timeout() time.Duration { return 12 * time.Minute }

// The CAP shape, only as deep as we read it.
type capFeed struct {
	Warnings []struct {
		Alert struct {
			Identifier string `json:"identifier"`
			Sent       string `json:"sent"`
			Info       []struct {
				Language  string `json:"language"`
				Event     string `json:"event"`
				Headline  string `json:"headline"`
				Severity  string `json:"severity"`
				Onset     string `json:"onset"`
				Expires   string `json:"expires"`
				Parameter []struct {
					ValueName string `json:"valueName"`
					Value     string `json:"value"`
				} `json:"parameter"`
				Area []struct {
					AreaDesc string `json:"areaDesc"`
					Geocode  []struct {
						ValueName string `json:"valueName"`
						Value     string `json:"value"`
					} `json:"geocode"`
				} `json:"area"`
			} `json:"info"`
		} `json:"alert"`
	} `json:"warnings"`
}

// warning is one alert flattened to what the map needs.
type warning struct {
	emma    string
	region  string
	country string // feed slug
	level   int    // 1 green .. 4 red
	kind    string // "Thunderstorm", "Wind", ...
	event   string
	onset   time.Time
	expires time.Time
}

func (m *Meteoalarm) Fetch(ctx context.Context) ([]Point, error) {
	warnings, feedsOK, feedsFailed := m.fetchAll(ctx)
	if feedsOK == 0 {
		return nil, fmt.Errorf("meteoalarm: all %d feeds failed", feedsFailed)
	}

	// ONE POINT PER REGION, carrying its highest warning.
	//
	// A region under a wind warning and a rain warning would otherwise be two
	// marks at the same coordinates, the top one hiding the other. The mark
	// shows the worst of it; the tooltip lists all of it.
	byRegion := map[string][]warning{}
	for _, w := range warnings {
		byRegion[w.emma] = append(byRegion[w.emma], w)
	}

	unplaced := 0
	budget := geocodeBudget

	// Deterministic order, so the geocoding budget is spent on the same
	// regions across restarts rather than on whichever map order came first.
	keys := make([]string, 0, len(byRegion))
	for k := range byRegion {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// THEN ONE POINT PER PLACE, because regions collapse.
	//
	// The four Madeira forecast zones all resolve to Madeira; six Barcelona
	// zones placed at their province all resolve to Barcelona. Emitted per
	// region they would be identical marks stacked on one spot, the top one
	// hiding the rest and the count in the legend quietly wrong. So regions
	// that land on the same coordinates are merged into one mark that carries
	// all of them.
	type placed struct {
		emma   string
		region string
		loc    geoLoc
		ws     []warning
	}
	byLoc := map[string][]placed{}
	order := []string{}

	for _, emma := range keys {
		ws := byRegion[emma]
		sort.Slice(ws, func(i, j int) bool { return ws[i].level > ws[j].level })
		top := ws[0]

		loc, ok := m.geo.lookup(emma)
		if !ok {
			if budget > 0 {
				budget--
				loc, ok = m.geo.resolve(ctx, emma, top.region, isoOfEMMA(emma, top.country))
			}
			if !ok {
				unplaced++
				continue
			}
		}
		key := fmt.Sprintf("%.3f,%.3f", loc.Lat, loc.Lon)
		if _, seen := byLoc[key]; !seen {
			order = append(order, key)
		}
		byLoc[key] = append(byLoc[key], placed{emma, top.region, loc, ws})
	}

	points := make([]Point, 0, len(byLoc))
	for _, key := range order {
		group := byLoc[key]

		var all []warning
		regions := make([]string, 0, len(group))
		approx := false
		for _, g := range group {
			all = append(all, g.ws...)
			regions = append(regions, g.region)
			approx = approx || g.loc.Approx
		}
		sort.Slice(all, func(i, j int) bool { return all[i].level > all[j].level })
		top := all[0]

		kinds := make([]string, 0, 4)
		seen := map[string]bool{}
		latestExpiry := top.expires
		for _, w := range all {
			if !seen[w.kind] {
				seen[w.kind] = true
				kinds = append(kinds, w.kind)
			}
			if w.expires.After(latestExpiry) {
				latestExpiry = w.expires
			}
		}

		label := fmt.Sprintf("%s — %s %s", top.region, levelName(top.level), top.kind)
		if len(group) > 1 {
			label = fmt.Sprintf("%s (+%d zones) — %s %s", top.region, len(group)-1, levelName(top.level), top.kind)
		}
		precision := "region"
		if approx {
			// Placed at the province the zone belongs to, not at the zone.
			precision = "province (approximate)"
		}

		points = append(points, Point{
			ID:    "ma-" + group[0].emma,
			Lat:   group[0].loc.Lat,
			Lon:   group[0].loc.Lon,
			Label: label,
			Time:  top.onset,
			Props: map[string]any{
				"level":     levelName(top.level),
				"level_num": top.level,
				"type":      top.kind,
				"types":     strings.Join(kinds, ", "),
				"warnings":  len(all),
				"zones":     len(group),
				"region":    strings.Join(regions, "; "),
				"country":   top.country,
				"event":     top.event,
				"onset":     top.onset.Format(time.RFC3339),
				"expires":   latestExpiry.Format(time.RFC3339),
				"precision": precision,
			},
		})
	}

	m.geo.save()

	if unplaced > 0 {
		// The number that says how much of Europe this layer is actually
		// showing. It falls with every poll as the geocoding budget is spent.
		placedTotal, missedTotal := m.geo.count()
		slog.Warn("meteoalarm: regions without coordinates yet",
			"unplaced", unplaced, "placed", len(points), "feeds_ok", feedsOK,
			"table_placed", placedTotal, "table_missed", missedTotal)
	}
	if len(points) == 0 && len(byRegion) > 0 {
		return nil, fmt.Errorf("meteoalarm: %d regions warned, none placeable yet", len(byRegion))
	}
	return points, nil
}

// How many regions may be geocoded in ONE poll.
//
// Nominatim's terms are one request per second, and a first run across Europe
// can need well over a thousand lookups — longer than any sensible fetch
// deadline. So each poll places what it can within this budget, persists the
// table, and the next poll continues. Full coverage arrives within a couple of
// hours of the first start and is then permanent.
const geocodeBudget = 150

func (m *Meteoalarm) fetchAll(ctx context.Context) (all []warning, ok, failed int) {
	jobs := make(chan string)
	type result struct {
		slug string
		ws   []warning
		err  error
	}
	results := make(chan result)

	var wg sync.WaitGroup
	for i := 0; i < meteoalarmWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for slug := range jobs {
				ws, err := m.fetchCountry(ctx, slug)
				results <- result{slug, ws, err}
			}
		}()
	}
	go func() {
		for _, slug := range meteoalarmCountries {
			m.mu.Lock()
			dead := m.dead[slug]
			m.mu.Unlock()
			if !dead {
				jobs <- slug
			}
		}
		close(jobs)
	}()
	go func() { wg.Wait(); close(results) }()

	for r := range results {
		if r.err != nil {
			failed++
			slog.Debug("meteoalarm: feed failed", "country", r.slug, "err", r.err)
			continue
		}
		ok++
		all = append(all, r.ws...)
	}
	return all, ok, failed
}

func (m *Meteoalarm) fetchCountry(ctx context.Context, slug string) ([]warning, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, meteoalarmBase+slug, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		m.mu.Lock()
		m.dead[slug] = true
		m.mu.Unlock()
		return nil, fmt.Errorf("no feed for %q", slug)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var feed capFeed
	if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	now := time.Now()
	var out []warning
	for _, w := range feed.Warnings {
		// Each alert carries the same information in two languages. Read the
		// English block when there is one — region names are what get
		// geocoded, and "Abruzzo" matches where "Abruzzen" might not.
		info := w.Alert.Info
		if len(info) == 0 {
			continue
		}
		in := info[0]
		for _, cand := range info {
			if strings.HasPrefix(strings.ToLower(cand.Language), "en") {
				in = cand
				break
			}
		}

		level, kind := awareness(in.Parameter)
		if level < meteoalarmMinLevel {
			continue
		}
		expires := capTime(in.Expires)
		if !expires.IsZero() && expires.Before(now) {
			continue // the feed keeps recently expired alerts for a while
		}
		onset := capTime(in.Onset)
		if onset.IsZero() {
			onset = capTime(w.Alert.Sent)
		}

		for _, a := range in.Area {
			emma := ""
			for _, g := range a.Geocode {
				if g.ValueName == "EMMA_ID" {
					emma = g.Value
				}
			}
			if emma == "" || a.AreaDesc == "" {
				continue
			}
			out = append(out, warning{
				emma: emma, region: a.AreaDesc, country: slug,
				level: level, kind: kind, event: in.Event,
				onset: onset, expires: expires,
			})
		}
	}
	return out, nil
}

// awareness reads the two CAP parameters Meteoalarm adds to every alert:
//
//	awareness_level: "2; yellow; Moderate"
//	awareness_type:  "3; Thunderstorm"
//
// The number is the stable part. The colour word and the type name are
// carried in the same string, separated by semicolons.
func awareness(params []struct {
	ValueName string `json:"valueName"`
	Value     string `json:"value"`
}) (level int, kind string) {
	for _, p := range params {
		parts := strings.Split(p.Value, ";")
		switch p.ValueName {
		case "awareness_level":
			if n, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
				level = n
			}
		case "awareness_type":
			if len(parts) >= 2 {
				kind = strings.TrimSpace(parts[1])
			}
		}
	}
	if kind == "" {
		kind = "Weather"
	}
	return level, kind
}

func levelName(level int) string {
	switch level {
	case 2:
		return "yellow"
	case 3:
		return "orange"
	case 4:
		return "red"
	}
	return "green"
}

// capTime parses CAP's RFC 3339 timestamps, which always carry an offset.
func capTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

var emmaPrefix = regexp.MustCompile(`^([A-Za-z]{2})`)

// isoOfEMMA turns an EMMA_ID prefix into the ISO 3166-1 alpha-2 code the
// geocoder restricts by. The two are the same except where the EU's own
// conventions differ from ISO.
func isoOfEMMA(emma, slug string) string {
	cc := ""
	if m := emmaPrefix.FindStringSubmatch(emma); m != nil {
		cc = strings.ToLower(m[1])
	}
	switch cc {
	case "uk":
		return "gb" // EU code for the United Kingdom
	case "el":
		return "gr" // EU code for Greece
	case "":
		// No usable prefix; fall back to the feed's country.
		return isoOfSlug(slug)
	}
	return cc
}

func isoOfSlug(slug string) string {
	m := map[string]string{
		"austria": "at", "belgium": "be", "bosnia-herzegovina": "ba", "bulgaria": "bg",
		"croatia": "hr", "cyprus": "cy", "czechia": "cz", "denmark": "dk", "estonia": "ee",
		"finland": "fi", "france": "fr", "germany": "de", "greece": "gr", "hungary": "hu",
		"iceland": "is", "ireland": "ie", "israel": "il", "italy": "it", "latvia": "lv",
		"lithuania": "lt", "luxembourg": "lu", "malta": "mt", "moldova": "md",
		"montenegro": "me", "netherlands": "nl", "north-macedonia": "mk", "norway": "no",
		"poland": "pl", "portugal": "pt", "romania": "ro", "serbia": "rs", "slovakia": "sk",
		"slovenia": "si", "spain": "es", "sweden": "se", "switzerland": "ch",
		"ukraine": "ua", "united-kingdom": "gb",
	}
	return m[slug]
}
