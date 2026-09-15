package feed

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NOAA NDBC — the ocean, as the buoys report it.
//
// Eight hundred-odd moored buoys and coastal stations, each reporting wave
// height, wind, pressure and sea temperature within the hour. This is the
// layer that says what the sea is DOING under the vessels and around the
// cyclones — a nine-metre swell off Hatteras is a fact a ship's track alone
// does not carry. Keyless, one 100 KB text file for the whole network.
//
// The station file is the only bulk endpoint; per-station history is one
// file each. So the series — wave height over the last two days — is fetched
// for the stations where the sea is rough, not for the calm ones, which keeps
// it to a few dozen requests every half hour.
const (
	ndbcLatestURL   = "https://www.ndbc.noaa.gov/data/latest_obs/latest_obs.txt"
	ndbcStationURL  = "https://www.ndbc.noaa.gov/data/realtime2/%s.txt"
	ndbcSeriesHours = 48
	ndbcSeriesStep  = 6 * time.Hour
	ndbcSeriesMax   = 40
	ndbcWorkers     = 4
)

type Buoys struct {
	client *http.Client
}

func NewBuoys() *Buoys {
	return &Buoys{client: NewClient(60 * time.Second)}
}

func (b *Buoys) Name() string { return "buoys" }

// Buoys report hourly or every ten minutes; the roll-up file lags by a few
// minutes. Thirty is current without hammering a public science service.
func (b *Buoys) Interval() time.Duration { return 30 * time.Minute }

func (b *Buoys) Timeout() time.Duration { return 4 * time.Minute }

type buoyObs struct {
	id              string
	lat, lon        float64
	at              time.Time
	wdir, wspd      *float64 // deg, m/s
	gust, wvht      *float64 // m/s, m
	dpd, pres       *float64 // s, hPa
	ptdy            *float64 // hPa / 3 h
	atmp, wtmp      *float64 // °C
	hasWind, hasSea bool
}

func (b *Buoys) Fetch(ctx context.Context) ([]Point, error) {
	body, err := getBody(ctx, b.client, ndbcLatestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("buoys: %w", err)
	}
	obs, err := parseNDBC(string(body))
	if err != nil {
		return nil, fmt.Errorf("buoys: %w", err)
	}

	// Rough water first, so the series budget goes where the sea is doing
	// something.
	sort.Slice(obs, func(i, j int) bool { return deref(obs[i].wvht) > deref(obs[j].wvht) })

	series := b.seriesFor(ctx, obs)

	points := make([]Point, 0, len(obs))
	for _, o := range obs {
		state := seaState(deref(o.wvht))
		props := map[string]any{
			"sea_state": state,
			"station":   o.id,
		}
		put := func(k string, v *float64) {
			if v != nil {
				props[k] = *v
			}
		}
		put("wave_height_m", o.wvht)
		put("wave_period_s", o.dpd)
		put("wind_ms", o.wspd)
		put("gust_ms", o.gust)
		put("wind_dir", o.wdir)
		put("pressure_hpa", o.pres)
		put("pressure_tendency", o.ptdy)
		put("air_temp_c", o.atmp)
		put("sea_temp_c", o.wtmp)
		if o.wspd != nil && *o.wspd >= 17.2 {
			props["gale"] = true // Beaufort 8 and above
		}
		if s, ok := series[o.id]; ok {
			props["series"] = s
			props["series_unit"] = "wave height, m"
		}

		label := "Buoy " + o.id
		if o.wvht != nil {
			label = fmt.Sprintf("Buoy %s — %.1f m seas", o.id, *o.wvht)
		} else if o.wspd != nil {
			label = fmt.Sprintf("Buoy %s — %.0f m/s wind", o.id, *o.wspd)
		}
		points = append(points, Point{
			ID:    "ndbc-" + o.id,
			Lat:   o.lat,
			Lon:   o.lon,
			Label: label,
			Time:  o.at,
			Props: props,
		})
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("buoys: no usable stations")
	}
	return points, nil
}

// parseNDBC reads the fixed-column station file. Columns are named in the
// header; "MM" is missing. Rows with neither wind nor waves are dropped —
// they are tide gauges and land stations that happen to be in the file.
func parseNDBC(text string) ([]buoyObs, error) {
	sc := bufio.NewScanner(strings.NewReader(text))
	var cols map[string]int
	var out []buoyObs
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#STN") {
			cols = map[string]int{}
			for i, c := range strings.Fields(strings.TrimPrefix(line, "#")) {
				cols[c] = i
			}
			continue
		}
		if strings.HasPrefix(line, "#") || cols == nil {
			continue
		}
		f := strings.Fields(line)
		get := func(name string) *float64 {
			i, ok := cols[name]
			if !ok || i >= len(f) || f[i] == "MM" {
				return nil
			}
			v, err := strconv.ParseFloat(f[i], 64)
			if err != nil {
				return nil
			}
			return &v
		}
		lat, lon := get("LAT"), get("LON")
		if lat == nil || lon == nil {
			continue
		}
		o := buoyObs{
			id: f[0], lat: *lat, lon: *lon,
			wdir: get("WDIR"), wspd: get("WSPD"), gust: get("GST"), wvht: get("WVHT"),
			dpd: get("DPD"), pres: get("PRES"), ptdy: get("PTDY"), atmp: get("ATMP"), wtmp: get("WTMP"),
		}
		o.hasWind, o.hasSea = o.wspd != nil, o.wvht != nil
		if !o.hasWind && !o.hasSea {
			continue
		}
		y, mo, d, h, mi := get("YYYY"), get("MM"), get("DD"), get("hh"), get("mm")
		if y != nil && mo != nil && d != nil && h != nil && mi != nil {
			o.at = time.Date(int(*y), time.Month(*mo), int(*d), int(*h), int(*mi), 0, 0, time.UTC)
		} else {
			o.at = time.Now().UTC()
		}
		out = append(out, o)
	}
	if cols == nil {
		return nil, fmt.Errorf("no header row")
	}
	return out, nil
}

// seriesFor fetches two days of wave height for the roughest stations.
func (b *Buoys) seriesFor(ctx context.Context, obs []buoyObs) map[string]map[string]float64 {
	var want []string
	for _, o := range obs {
		if len(want) >= ndbcSeriesMax {
			break
		}
		if o.wvht != nil && *o.wvht >= 2.5 {
			want = append(want, o.id)
		}
	}
	out := map[string]map[string]float64{}
	if len(want) == 0 {
		return out
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string)
	for i := 0; i < ndbcWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				s, err := b.station(ctx, id)
				if err != nil {
					slog.Debug("buoys: station history unavailable", "station", id, "err", err)
					continue
				}
				mu.Lock()
				out[id] = s
				mu.Unlock()
			}
		}()
	}
	for _, id := range want {
		jobs <- id
	}
	close(jobs)
	wg.Wait()
	return out
}

// station reads one buoy's realtime file and samples wave height every six
// hours over the last two days. The file is newest-first with its own header
// — a different column order from the roll-up, so it is parsed by name too.
func (b *Buoys) station(ctx context.Context, id string) (map[string]float64, error) {
	body, err := getBody(ctx, b.client, fmt.Sprintf(ndbcStationURL, id), nil)
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	var cols map[string]int
	cutoff := time.Now().UTC().Add(-ndbcSeriesHours * time.Hour)
	var lastBucket time.Time
	series := map[string]float64{}

	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#YY") {
			cols = map[string]int{}
			for i, c := range strings.Fields(strings.TrimPrefix(line, "#")) {
				cols[c] = i
			}
			continue
		}
		if strings.HasPrefix(line, "#") || cols == nil {
			continue
		}
		f := strings.Fields(line)
		wi, ok := cols["WVHT"]
		if !ok || wi >= len(f) || f[wi] == "MM" {
			continue
		}
		y, _ := strconv.Atoi(f[cols["YY"]])
		mo, _ := strconv.Atoi(f[cols["MM"]])
		d, _ := strconv.Atoi(f[cols["DD"]])
		h, _ := strconv.Atoi(f[cols["hh"]])
		at := time.Date(y, time.Month(mo), d, h, 0, 0, 0, time.UTC)
		if at.Before(cutoff) {
			break // newest first; everything after this is older
		}
		bucket := at.Truncate(ndbcSeriesStep)
		if bucket.Equal(lastBucket) {
			continue // one sample per step, the first (newest) in the bucket
		}
		lastBucket = bucket
		if v, err := strconv.ParseFloat(f[wi], 64); err == nil {
			series[bucket.Format("01-02 15h")] = v
		}
	}
	return series, nil
}

// seaState names wave height on the Douglas scale, which is what mariners
// and forecasts use.
func seaState(wvht float64) string {
	switch {
	case wvht >= 9:
		return "very high"
	case wvht >= 6:
		return "high"
	case wvht >= 4:
		return "very rough"
	case wvht >= 2.5:
		return "rough"
	case wvht >= 1.25:
		return "moderate"
	case wvht > 0:
		return "slight"
	}
	return "wind only" // coastal stations with an anemometer and no wave sensor
}

func deref(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}
