package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// WHO Disease Outbreak News — the outbreaks WHO considers worth a bulletin.
//
// Not every case count on Earth; the events WHO's own epidemiologists judge
// significant enough to publish on — Ebola, cholera, mpox, avian influenza,
// polio — each with a country, a date and a written assessment. Country-level
// by nature, so the mark goes on the country and says so.
//
// The endpoint is the CMS behind who.int, in OData form. Keyless, fast, and
// the title carries both the disease and the country in a fixed shape:
//
//	"Ebola disease caused by Bundibugyo virus - Democratic Republic of the Congo"
//	"Avian Influenza A(H5N1), Cambodia & Viet Nam"
//
// A bulletin is often an UPDATE on an outbreak already covered, so the same
// disease-country pair appears weekly; the mark carries the latest and counts
// the rest.
const whoDONURL = "https://www.who.int/api/news/diseaseoutbreaknews?$top=60&$orderby=PublicationDate%20desc"

// Bulletins older than this are history, not situational awareness.
const whoWindow = 120 * 24 * time.Hour

type WHO struct {
	client *http.Client
	geo    *geocoder
}

func NewWHO() *WHO {
	return &WHO{
		client: NewClient(30 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (w *WHO) Name() string { return "disease_outbreaks" }

// Bulletins are weekly at most.
func (w *WHO) Interval() time.Duration { return 1 * time.Hour }

type whoItem struct {
	Title    string `json:"Title"`
	Date     string `json:"PublicationDate"`
	Summary  string `json:"Summary"`
	URL      string `json:"ItemDefaultUrl"`
	Response string `json:"Response"`
}

var (
	htmlTag  = regexp.MustCompile(`<[^>]+>`)
	whoSplit = regexp.MustCompile(`\s+[-–]\s+|,\s+`)
)

func (w *WHO) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, w.client, whoDONURL, nil)
	if err != nil {
		return nil, fmt.Errorf("who: %w", err)
	}
	var out struct {
		Value []whoItem `json:"value"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("who: decode %d bytes: %w", len(b), err)
	}

	type outbreak struct {
		disease, country string
		latest           whoItem
		latestAt         time.Time
		bulletins        int
	}
	byKey := map[string]*outbreak{}
	cutoff := time.Now().Add(-whoWindow)

	for _, it := range out.Value {
		at, _ := time.Parse(time.RFC3339, it.Date)
		if at.IsZero() || at.Before(cutoff) {
			continue
		}
		disease, countries := whoParseTitle(it.Title)
		if disease == "" || len(countries) == 0 {
			continue
		}
		for _, c := range countries {
			key := strings.ToLower(disease + "|" + c)
			o := byKey[key]
			if o == nil {
				o = &outbreak{disease: disease, country: c}
				byKey[key] = o
			}
			o.bulletins++
			if at.After(o.latestAt) {
				o.latest, o.latestAt = it, at
			}
		}
	}

	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	points := make([]Point, 0, len(keys))
	unplaced := 0
	for _, k := range keys {
		o := byKey[k]
		id := "country-name:" + strings.ToLower(o.country)
		loc, ok := w.geo.lookup(id)
		if !ok {
			loc, ok = w.geo.resolve(ctx, id, o.country, "")
		}
		if !ok {
			unplaced++
			slog.Warn("who: country could not be placed", "country", o.country)
			continue
		}
		summary := strings.TrimSpace(htmlTag.ReplaceAllString(o.latest.Summary, ""))
		if len(summary) > 400 {
			summary = summary[:400] + "…"
		}
		props := map[string]any{
			"disease":   o.disease,
			"country":   o.country,
			"published": o.latestAt.Format("2006-01-02"),
			"bulletins": o.bulletins,
			"summary":   summary,
			"precision": "country",
		}
		if o.latest.URL != "" {
			props["link"] = "https://www.who.int/emergencies/disease-outbreak-news/item" + o.latest.URL
		}
		points = append(points, Point{
			ID:    "who-" + strings.NewReplacer(" ", "-", "|", "-").Replace(k),
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: o.disease + " — " + o.country,
			Time:  o.latestAt,
			Props: props,
		})
	}
	w.geo.save()

	if len(points) == 0 && len(byKey) > 0 {
		return nil, fmt.Errorf("who: %d outbreaks, none placeable (%d unplaced)", len(byKey), unplaced)
	}
	return points, nil
}

// whoParseTitle splits "Disease - Country" or "Disease, Country & Country".
// The disease is everything before the first separator; countries are the
// rest, split on "&" and "and".
func whoParseTitle(title string) (disease string, countries []string) {
	parts := whoSplit.Split(strings.TrimSpace(title), 2)
	if len(parts) < 2 {
		return "", nil
	}
	disease = strings.TrimSpace(parts[0])
	rest := strings.NewReplacer(" & ", "|", " and ", "|", ", ", "|").Replace(parts[1])
	for _, c := range strings.Split(rest, "|") {
		c = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(c), "."))
		// "the Democratic Republic of the Congo" / "Region of the Americas"
		c = strings.TrimPrefix(c, "the ")
		// "Global", "Multi-locations", "Region of the Americas": WHO's words
		// for "not one country". Nothing to place, and not worth a warning
		// every hour.
		lc := strings.ToLower(c)
		if c == "" || strings.Contains(lc, "region") || strings.Contains(lc, "global") ||
			strings.Contains(lc, "multi") {
			continue
		}
		countries = append(countries, c)
	}
	return disease, countries
}
