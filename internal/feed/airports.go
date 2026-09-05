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

// OurAirports — the world's airports, community-maintained and public domain.
//
// The globe already tracks military aircraft in flight; this is where they land.
// It also gives the ADS-B layer somewhere to be anchored: a track heading for a
// named airfield reads very differently from a track heading for open water.
//
// A 12.7 MB CSV of 86,042 entries, verified with a real request.
const airportURL = "https://davidmegginson.github.io/ourairports-data/airports.csv"

// LARGE AIRPORTS ONLY — 1,173 of the 86,042.
//
// The full file is mostly private strips, heliports and 13,499 CLOSED fields.
// Drawing all of them would bury every event on the map under airfields, and
// "closed" entries would actively mislead: an airport that no longer exists is
// worse than one that is missing.
//
// Medium airports (a further 4,108) are the obvious next tier and should come in
// with bbox-scoped loading rather than as a bigger global blob.
var airportTypes = map[string]bool{"large_airport": true}

type Airports struct {
	client *http.Client
}

func NewAirports() *Airports {
	return &Airports{client: NewClient(180 * time.Second)}
}

func (a *Airports) Name() string            { return "airports" }
func (a *Airports) Interval() time.Duration { return 24 * time.Hour }
func (a *Airports) Timeout() time.Duration  { return 180 * time.Second }

func (a *Airports) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, airportURL, nil)
	if err != nil {
		return nil, fmt.Errorf("airports: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("airports: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("airports: status %d", resp.StatusCode)
	}

	r := csv.NewReader(resp.Body)
	r.FieldsPerRecord = -1
	r.ReuseRecord = true

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("airports: read header: %w", err)
	}
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}
	for _, n := range []string{"ident", "type", "name", "latitude_deg", "longitude_deg"} {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("airports: upstream CSV has no %q column", n)
		}
	}
	get := func(rec []string, name string) string {
		i, ok := col[name]
		if !ok || i >= len(rec) {
			return ""
		}
		return rec[i]
	}

	now := time.Now().UTC()
	points := make([]Point, 0, 1300)

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue
		}

		if !airportTypes[get(rec, "type")] {
			continue
		}

		lat, err1 := strconv.ParseFloat(get(rec, "latitude_deg"), 64)
		lon, err2 := strconv.ParseFloat(get(rec, "longitude_deg"), 64)
		if err1 != nil || err2 != nil {
			continue
		}

		props := map[string]any{
			"country":      get(rec, "iso_country"),
			"municipality": get(rec, "municipality"),
		}
		// IATA is the code a person recognises ("LHR"). It is blank for plenty
		// of large airports, so it is emitted as null rather than an empty
		// string — absent and "" are different claims.
		if iata := get(rec, "iata_code"); iata != "" {
			props["iata"] = iata
		} else {
			props["iata"] = nil
		}

		points = append(points, Point{
			ID:    "apt-" + get(rec, "ident"),
			Lat:   lat,
			Lon:   lon,
			Label: get(rec, "name"),
			Time:  now,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("airports: parsed 0 usable rows")
	}
	return points, nil
}
