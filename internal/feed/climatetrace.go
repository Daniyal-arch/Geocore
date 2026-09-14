package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Climate TRACE — emissions, per facility, per year.
//
// WHY THIS IS A DECISION LAYER AND NOT A PRETTY ONE
// Every other industrial layer here says where something IS: a power plant, a
// datacenter, a dam. This one says what it DOES — tonnes of CO2e a year, from
// satellite and sensor observation rather than self-reporting, for the
// individual facility. That is the difference between "there is a coal plant
// at Vindhyachal" and "Vindhyachal emitted 33 million tonnes last year, down
// from 35". Keyless, no terms beyond attribution.
//
// WHAT IS DELIBERATELY LEFT OUT
// The API's top emitters overall are dominated by `net-forest-land`,
// `removals` and `forest-land-clearing` — country-scale land areas whose
// "centroid" is the middle of a nation. Plotting them as points would put the
// largest marks on the map in the geographic centre of Brazil and Russia,
// meaning nothing. Only sectors whose assets are places are fetched.
//
// Verified live: /v6/assets sorts by CO2e descending with no sort parameter,
// pages correctly on offset, and answers 300 rows in ~8 s. 1,000 rows timed
// out at 90 s mid-stream — the page size is measured, not guessed.
const ctBase = "https://api.climatetrace.org/v6/assets"

// Sectors whose assets are individual facilities with a real location.
var ctSectors = []string{
	"power",
	"fossil-fuel-operations",
	"manufacturing",
	"mineral-extraction",
	"waste",
	"transportation",
}

const (
	// Top emitters per sector. 300 x 6 sectors is 1,800 facilities, which is
	// the set that matters — the tail of a sector is small plants that would
	// only add clutter at globe scale.
	ctPerSector = 300

	// How many complete years of history to carry. The API holds 2021 onward;
	// five years is enough to see a trend without the series becoming a wall.
	ctYears = 5

	ctWorkers = 3
)

type ClimateTrace struct {
	client *http.Client
}

func NewClimateTrace() *ClimateTrace {
	return &ClimateTrace{client: NewClient(120 * time.Second)}
}

func (c *ClimateTrace) Name() string { return "emissions" }

// Annual data, published with a lag of months. A day is already generous.
func (c *ClimateTrace) Interval() time.Duration { return 24 * time.Hour }

// 6 sectors x 5 years = 30 requests at ~8 s each over three workers.
func (c *ClimateTrace) Timeout() time.Duration { return 10 * time.Minute }

// Cached so a restart does not re-pull thirty requests' worth of a dataset that
// changes once a month. Just under the poll interval, as with the others.
const (
	ctCacheFile = "climatetrace-assets.json"
	ctCacheTTL  = 20 * time.Hour
)

type ctAsset struct {
	ID        int64  `json:"Id"`
	Name      string `json:"Name"`
	Country   string `json:"Country"`
	Sector    string `json:"Sector"` // actually the SUBSECTOR, e.g. "oil-and-gas-production"
	AssetType string `json:"AssetType"`
	Emissions []struct {
		Gas      string   `json:"Gas"`
		Quantity *float64 `json:"EmissionsQuantity"`
	} `json:"EmissionsSummary"`
	Centroid struct {
		Geometry []float64 `json:"Geometry"` // [lon, lat]
	} `json:"Centroid"`
}

type ctPage struct {
	Assets []ctAsset `json:"assets"`
}

// ctRecord is what goes to disk: one facility with its whole series, so the
// cache holds the JOINED result rather than thirty raw pages.
type ctRecord struct {
	ID        int64              `json:"id"`
	Name      string             `json:"name"`
	Country   string             `json:"country"`
	Sector    string             `json:"sector"`
	Subsector string             `json:"subsector"`
	AssetType string             `json:"asset_type,omitempty"`
	Lat       float64            `json:"lat"`
	Lon       float64            `json:"lon"`
	Series    map[string]float64 `json:"series"` // year -> tonnes CO2e (100yr)
}

func (c *ClimateTrace) Fetch(ctx context.Context) ([]Point, error) {
	var records []ctRecord
	if err := cachedJSON("emissions", ctCacheFile, ctCacheTTL, func() ([]byte, error) {
		recs, err := c.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("emissions: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))

	for _, r := range records {
		latest, latestYear := latestOf(r.Series)
		if latestYear == "" {
			continue
		}
		props := map[string]any{
			"sector":    r.Sector,
			"subsector": r.Subsector,
			"country":   r.Country,
			// The current figure, as a plain number the sizing rules can read.
			"co2e_t": latest,
			"year":   latestYear,
			// THE SERIES. Every year we hold for this facility, so the viewer
			// can pick a year in the layer panel and see the trend in the
			// tooltip. `series_unit` is what the panel prints beside the value.
			"series":      r.Series,
			"series_unit": "t CO2e/yr",
		}
		if r.AssetType != "" {
			// For power plants this is the fuel mix — "coal", "gas, oil" — and
			// the most useful single category the layer has.
			props["fuel"] = r.AssetType
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("ct-%d", r.ID),
			Lat:   r.Lat,
			Lon:   r.Lon,
			Label: r.Name,
			Time:  now,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("emissions: no facilities in %d records", len(records))
	}
	return points, nil
}

// collect walks sectors x years and joins the pages by asset id.
//
// The set of facilities is the top N of the LATEST year; earlier years are
// fetched at the same N and matched by id. A facility that was in the top 300
// in 2025 but not in 2022 simply has no 2022 value — a gap in its series, which
// the tooltip shows as a gap. That is more honest than fetching every facility
// for every year to fill it, which would be thousands of requests for a number
// nobody is deciding anything on.
func (c *ClimateTrace) collect(ctx context.Context) ([]ctRecord, error) {
	years := c.years(ctx)
	if len(years) == 0 {
		return nil, fmt.Errorf("no year with data")
	}
	latest := years[len(years)-1]

	type job struct {
		sector string
		year   int
	}
	jobs := make(chan job)
	type result struct {
		job    job
		assets []ctAsset
		err    error
	}
	results := make(chan result)

	var wg sync.WaitGroup
	for i := 0; i < ctWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				assets, err := c.page(ctx, j.sector, j.year)
				results <- result{j, assets, err}
			}
		}()
	}
	go func() {
		for _, s := range ctSectors {
			for _, y := range years {
				jobs <- job{s, y}
			}
		}
		close(jobs)
	}()
	go func() { wg.Wait(); close(results) }()

	byID := map[int64]*ctRecord{}
	failed := 0
	for r := range results {
		if r.err != nil {
			failed++
			slog.Warn("emissions: page failed", "sector", r.job.sector, "year", r.job.year, "err", r.err)
			continue
		}
		for _, a := range r.assets {
			if len(a.Centroid.Geometry) != 2 {
				continue
			}
			q, ok := co2e(a)
			if !ok {
				continue
			}
			rec := byID[a.ID]
			if rec == nil {
				rec = &ctRecord{
					ID: a.ID, Name: a.Name, Country: a.Country,
					Sector: r.job.sector, Subsector: a.Sector, AssetType: a.AssetType,
					Lon: a.Centroid.Geometry[0], Lat: a.Centroid.Geometry[1],
					Series: map[string]float64{},
				}
				byID[a.ID] = rec
			}
			rec.Series[fmt.Sprint(r.job.year)] = q
		}
	}

	if len(byID) == 0 {
		return nil, fmt.Errorf("all %d pages failed", len(ctSectors)*len(years))
	}
	if failed > 0 {
		slog.Warn("emissions: some pages unavailable", "failed", failed, "of", len(ctSectors)*len(years))
	}

	// Keep only facilities present in the latest year — the earlier years are
	// history FOR the current set, not a second set of their own.
	out := make([]ctRecord, 0, len(byID))
	latestKey := fmt.Sprint(latest)
	for _, rec := range byID {
		if _, ok := rec.Series[latestKey]; ok {
			out = append(out, *rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// years returns the complete years to fetch, oldest first.
//
// "Complete" is the year before this one: Climate TRACE publishes the current
// year as it goes, and a partial year sorts as if every facility had halved its
// emissions. If last year is not yet published — it appears around March — the
// window slides back one.
func (c *ClimateTrace) years(ctx context.Context) []int {
	latest := time.Now().UTC().Year() - 1
	for tries := 0; tries < 2; tries++ {
		if assets, err := c.fetch(ctx, ctSectors[0], latest, 1, 0); err == nil && len(assets) > 0 {
			break
		}
		latest--
	}
	ys := make([]int, 0, ctYears)
	for y := latest - ctYears + 1; y <= latest; y++ {
		if y >= 2021 { // nothing before this in the API
			ys = append(ys, y)
		}
	}
	return ys
}

// page fetches a sector's top emitters for one year.
func (c *ClimateTrace) page(ctx context.Context, sector string, year int) ([]ctAsset, error) {
	return c.fetch(ctx, sector, year, ctPerSector, 0)
}

func (c *ClimateTrace) fetch(ctx context.Context, sector string, year, limit, offset int) ([]ctAsset, error) {
	q := url.Values{}
	q.Set("sectors", sector)
	q.Set("year", fmt.Sprint(year))
	q.Set("limit", fmt.Sprint(limit))
	q.Set("offset", fmt.Sprint(offset))

	b, err := getBody(ctx, c.client, ctBase+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var p ctPage
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	return p.Assets, nil
}

// co2e picks the 100-year CO2-equivalent figure, which is the one comparable
// number across gases and the one every headline quotes.
func co2e(a ctAsset) (float64, bool) {
	for _, e := range a.Emissions {
		if strings.EqualFold(e.Gas, "co2e_100yr") && e.Quantity != nil && *e.Quantity > 0 {
			return *e.Quantity, true
		}
	}
	return 0, false
}

// latestOf returns the most recent value in a year-keyed series.
func latestOf(series map[string]float64) (float64, string) {
	best := ""
	for y := range series {
		if y > best {
			best = y
		}
	}
	if best == "" {
		return 0, ""
	}
	return series[best], best
}
