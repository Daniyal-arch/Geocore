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

// WRI Global Power Plant Database — where the world's electricity is generated.
//
// 34,936 plants worldwide with capacity, fuel type and commissioning year. This
// is the layer that makes an earthquake or a cyclone mean something beyond its
// own magnitude: what it is near.
//
// A 12 MB CSV, verified with a real request.
const powerPlantURL = "https://raw.githubusercontent.com/wri/global-power-plant-database/" +
	"master/output_database/global_power_plant_database.csv"

// minCapacityMW is an editorial threshold, not a technical one.
//
// All 34,936 plants would more than triple the point count of the entire globe
// for a layer that changes about once a year, and the frontend would carry the
// weight on every refresh. 500 MW keeps every plant that matters at the scale
// this map is read at — roughly 3,200 of them, still the largest layer here.
//
// This is a stopgap. When bbox-scoped loading lands (see memory/DATA.md) the
// threshold should drop to zero and the viewport should do the filtering, which
// is where that decision actually belongs.
const minCapacityMW = 500

type PowerPlants struct {
	client *http.Client
}

func NewPowerPlants() *PowerPlants {
	return &PowerPlants{client: NewClient(180 * time.Second)}
}

func (p *PowerPlants) Name() string            { return "power_plants" }
func (p *PowerPlants) Interval() time.Duration { return 24 * time.Hour }
func (p *PowerPlants) Timeout() time.Duration  { return 180 * time.Second }

func (p *PowerPlants) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, powerPlantURL, nil)
	if err != nil {
		return nil, fmt.Errorf("power plants: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("power plants: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("power plants: status %d", resp.StatusCode)
	}

	r := csv.NewReader(resp.Body)
	// The database has grown columns over time and some rows are ragged.
	// Refusing to parse the whole file over one short row would be brittle.
	r.FieldsPerRecord = -1
	r.ReuseRecord = true

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("power plants: read header: %w", err)
	}
	// COLUMNS ARE LOOKED UP BY NAME, NEVER BY POSITION. A column inserted
	// upstream would silently shift every positional index and produce a map of
	// plausible-looking nonsense.
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}
	need := []string{"name", "capacity_mw", "latitude", "longitude", "primary_fuel", "country_long", "gppd_idnr"}
	for _, n := range need {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("power plants: upstream CSV has no %q column", n)
		}
	}
	get := func(rec []string, name string) string {
		i := col[name]
		if i >= len(rec) {
			return ""
		}
		return rec[i]
	}

	now := time.Now().UTC()
	points := make([]Point, 0, 4000)

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// One malformed row must not lose the other 34,000.
			continue
		}

		capMW, err := strconv.ParseFloat(get(rec, "capacity_mw"), 64)
		if err != nil {
			continue
		}
		fuel := get(rec, "primary_fuel")

		// Nuclear is kept at any size. There are only a few hundred worldwide,
		// several sit below the capacity threshold, and every one of them is of
		// interest when something happens nearby — which is the whole reason
		// this layer exists.
		if capMW < minCapacityMW && !strings.EqualFold(fuel, "Nuclear") {
			continue
		}

		lat, err1 := strconv.ParseFloat(get(rec, "latitude"), 64)
		lon, err2 := strconv.ParseFloat(get(rec, "longitude"), 64)
		if err1 != nil || err2 != nil {
			continue
		}

		points = append(points, Point{
			ID:    "gppd-" + get(rec, "gppd_idnr"),
			Lat:   lat,
			Lon:   lon,
			Label: get(rec, "name"),
			Time:  now,
			Props: map[string]any{
				"capacity_mw": capMW,
				"fuel":        fuel,
				"country":     get(rec, "country_long"),
			},
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("power plants: parsed 0 usable rows")
	}
	return points, nil
}
