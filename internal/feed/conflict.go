package feed

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UCDP GED — organised political violence, hand-coded.
//
// # WHY THIS AND NOT ACLED, AND NOT GDELT
//
// ACLED is the obvious choice and is closed to us twice over. Its API returns
// 403 without a Research-tier entitlement, and — the harder problem — its EULA
// forbids what we would do with it even if granted: published derivatives must be
// "transformative, such that they cannot be reverse engineered", and it is
// explicitly "not sufficient for Licensed Content to simply be... made available
// through Licensee's own dashboard". An event-level layer on a public globe is
// precisely the thing that clause describes.
//
// GDELT is the usual suggested substitute and it is not one. Its licence is
// excellent — unlimited redistribution — but it is a news-mention firehose, not
// an event dataset. Measured on one live 15-minute slice: 1,487 rows from only
// 286 articles (the same story exploded into ~5 actor-pair rows), 34% geocoded
// to a COUNTRY CENTROID rather than a place, and 90% not conflict at all. In the
// best-filtered subset, an obituary had been coded as two "coercion" events and
// a diplomacy story as a battle in Kyiv. Plotted as conflict it would be a map
// of what articles mentioned a place name near a verb.
//
// UCDP is hand-verified, actor-coded, death-counted, and CC BY 4.0 — genuinely
// redistributable. The API now demands a token, but the BULK FILES DO NOT, which
// suits a Go backend better anyway.
//
// WHAT IS LOST, and the UI should say so: UCDP codes only events with at least
// one death, so non-lethal protests, riots and strikes — a large part of what
// ACLED covers — are simply absent. And it publishes monthly, so events run
// roughly two months behind. This is a considered history layer, not a live one.
const ucdpBase = "https://ucdp.uu.se/downloads/candidateged/GEDEvent_v%s.csv"

// Candidate releases are monthly and the version is in the FILENAME, with no
// index to ask. Probing downward from a high guess finds the newest without
// hardcoding a number that silently goes stale — v26_0_8 is a 404 today and will
// be the right answer next month.
var ucdpVersions = []string{
	"26_0_12", "26_0_11", "26_0_10", "26_0_9", "26_0_8", "26_0_7", "26_0_6",
}

type Conflict struct {
	client *http.Client
	// Remembered so the monthly probe is paid once, not on every poll.
	version string
}

func NewConflict() *Conflict {
	return &Conflict{client: NewClient(180 * time.Second)}
}

func (c *Conflict) Name() string { return "ucdp_conflict" }

// Published monthly. Twelve hours keeps us current without re-downloading a
// multi-megabyte file for nothing.
func (c *Conflict) Interval() time.Duration { return 12 * time.Hour }

func (c *Conflict) Timeout() time.Duration { return 240 * time.Second }

func (c *Conflict) Fetch(ctx context.Context) ([]Point, error) {
	version, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf(ucdpBase, version), nil)
	if err != nil {
		return nil, fmt.Errorf("ucdp: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ucdp: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ucdp: status %d for v%s", resp.StatusCode, version)
	}

	r := csv.NewReader(resp.Body)
	// Rows carry embedded quoted commas in the source_article field; the reader
	// handles that, but the field count is not perfectly stable across releases.
	r.FieldsPerRecord = -1

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("ucdp: read header: %w", err)
	}

	// COLUMNS BY NAME. This file has 49 of them and their order has changed
	// between releases.
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.TrimSpace(strings.ToLower(h))] = i
	}
	for _, need := range []string{"id", "latitude", "longitude", "date_start", "best"} {
		if _, ok := col[need]; !ok {
			return nil, fmt.Errorf("ucdp: missing column %q", need)
		}
	}
	get := func(rec []string, name string) string {
		i, ok := col[name]
		if !ok || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}

	// Only recent events. The candidate file carries the whole year, and a globe
	// showing January alongside last week is not showing "what is happening".
	cutoff := time.Now().UTC().AddDate(0, -6, 0)

	points := make([]Point, 0, 4000)

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue // one malformed row must not lose the file
		}

		lat, err1 := strconv.ParseFloat(get(rec, "latitude"), 64)
		lon, err2 := strconv.ParseFloat(get(rec, "longitude"), 64)
		if err1 != nil || err2 != nil {
			continue
		}

		when := ucdpDate(get(rec, "date_start"))
		if when.Before(cutoff) {
			continue
		}

		best, _ := strconv.Atoi(get(rec, "best"))

		label := get(rec, "conflict_name")
		if label == "" {
			label = get(rec, "dyad_name")
		}
		if label == "" {
			label = "Armed conflict event"
		}

		props := map[string]any{
			// UCDP's own fatality estimate. `best` is the coded figure; low/high
			// bound it. Carrying all three keeps the uncertainty visible instead
			// of presenting one number as fact.
			"deaths":   best,
			"violence": ucdpViolence(get(rec, "type_of_violence")),
		}
		if v := get(rec, "side_a"); v != "" {
			props["side_a"] = v
		}
		if v := get(rec, "side_b"); v != "" {
			props["side_b"] = v
		}
		if v := get(rec, "country"); v != "" {
			props["country"] = v
		}
		if v := get(rec, "source_headline"); v != "" {
			props["headline"] = v
		}
		// where_prec 1-2 is a named place; 4+ means the coder could only place it
		// in a province or country. Surfaced so a viewer can tell a precise
		// location from a regional guess.
		if v := get(rec, "where_prec"); v != "" {
			props["location_precision"] = v
		}
		if v := get(rec, "low"); v != "" {
			props["deaths_low"] = v
		}
		if v := get(rec, "high"); v != "" {
			props["deaths_high"] = v
		}

		points = append(points, Point{
			ID:    "ucdp-" + get(rec, "id"),
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Time:  when,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("ucdp: no events since %s in v%s", cutoff.Format("2006-01"), version)
	}
	return points, nil
}

// latest finds the newest published candidate file.
//
// HEAD requests, newest first, stopping at the first that exists. The result is
// remembered: this costs a handful of requests once, then nothing until the
// process restarts or the file 404s.
func (c *Conflict) latest(ctx context.Context) (string, error) {
	if c.version != "" {
		return c.version, nil
	}

	for _, v := range ucdpVersions {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead,
			fmt.Sprintf(ucdpBase, v), nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", userAgent)

		resp, err := c.client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			c.version = v
			return v, nil
		}
	}
	return "", fmt.Errorf("ucdp: no candidate release found among %d probed versions", len(ucdpVersions))
}

// ucdpDate parses the date_start field, which is a plain date.
func ucdpDate(s string) time.Time {
	// Some releases carry a time component, most do not.
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04:05.000", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// ucdpViolence names the type_of_violence codes.
func ucdpViolence(code string) string {
	switch code {
	case "1":
		return "state-based"
	case "2":
		return "non-state"
	case "3":
		return "one-sided against civilians"
	}
	return "unknown"
}
