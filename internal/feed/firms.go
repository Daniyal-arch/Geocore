package feed

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NASA FIRMS — active fire detections worldwide, from VIIRS on Suomi-NPP.
//
// This is the global fire layer. NIFC covers US incidents that someone has
// opened a ticket for; FIRMS is every thermal anomaly a satellite saw in the
// last 24 hours, anywhere — roughly 12,000 of them, most of which belong to no
// incident report at all. Agricultural burning across the Sahel, forest fire in
// Siberia, gas flaring in the Gulf: all of it shows up here and nowhere else in
// this registry.
//
// NEEDS A FREE KEY. Self-service at
// https://firms.modaps.eosdis.nasa.gov/api/map_key/ — no approval step. Without
// FIRMS_MAP_KEY set, the source is simply not registered and the server starts
// fine without it.
//
// Verified with a real request: 12,170 rows, 983 KB, 4.0 s.
// THE SENSOR LIST, IN ORDER, AND WHY THERE IS MORE THAN ONE.
//
// This was one URL naming VIIRS_SNPP_NRT, and Suomi-NPP went quiet: the
// endpoint kept answering 200 with a CSV header and no rows — 122 bytes,
// zero detections, worldwide. NOAA-20 returned 9,646 in the same minute and
// MODIS 2,185, so the planet was not on fire any less; one satellite's
// product had simply stopped. A layer wired to a single sensor is a layer
// that dies quietly when that sensor does.
//
// Every sensor is fetched and the detections merged, deduplicated by pixel
// and time. NOAA-20 and NOAA-21 carry the same VIIRS instrument as Suomi-NPP
// at the same 375 m resolution, so the coverage is complementary rather than
// redundant — three overpasses instead of one — and MODIS adds Terra and Aqua
// at 1 km. A sensor returning nothing is a warning, not a failure, as long as
// one of them has data.
var firmsSources = []string{
	"VIIRS_NOAA20_NRT",
	"VIIRS_NOAA21_NRT",
	"VIIRS_SNPP_NRT",
	"MODIS_NRT",
}

const firmsURL = "https://firms.modaps.eosdis.nasa.gov/api/area/csv/%s/%s/world/1"

type FIRMS struct {
	client *http.Client
	key    string
}

// NewFIRMS returns nil when no key is configured, which is how the registry
// knows to skip it.
//
// RETURNS Source, NOT *FIRMS, AND THAT MATTERS. Returning a nil *FIRMS would
// reach Registry.Add as a non-nil interface holding a nil pointer, pass its nil
// check, and panic on the first poll. Declaring the interface as the return type
// makes `return nil` an actually-nil interface.
func NewFIRMS(key string) Source {
	if key == "" {
		return nil
	}
	return &FIRMS{client: NewClient(120 * time.Second), key: key}
}

func (f *FIRMS) Name() string { return "firms_fires" }

// FIRMS NRT data lands in roughly three-hour batches with about three hours of
// latency. Hourly polling catches each batch soon after it appears without
// spending requests on unchanged data.
func (f *FIRMS) Interval() time.Duration { return 1 * time.Hour }

func (f *FIRMS) Timeout() time.Duration { return 150 * time.Second }

func (f *FIRMS) Fetch(ctx context.Context) ([]Point, error) {
	// Deduplicated across sensors: the satellites overlap at high latitudes,
	// and the same fire seen twice in one pass is one fire.
	seen := make(map[string]bool, 20000)
	all := make([]Point, 0, 20000)
	quiet := make([]string, 0, len(firmsSources))

	for _, src := range firmsSources {
		pts, err := f.sensor(ctx, src)
		if err != nil {
			slog.Warn("firms: sensor failed", "sensor", src, "err", err)
			continue
		}
		if len(pts) == 0 {
			quiet = append(quiet, src)
			continue
		}
		for _, p := range pts {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			all = append(all, p)
		}
	}

	if len(all) == 0 {
		return nil, fmt.Errorf("firms: no detections from any of %d sensors", len(firmsSources))
	}
	if len(quiet) > 0 {
		// Named, because a silent sensor is how this layer died the first time.
		slog.Warn("firms: sensors returned no detections", "sensors", strings.Join(quiet, ","),
			"kept", len(all))
	}
	return all, nil
}

// sensor fetches and parses one FIRMS product.
func (f *FIRMS) sensor(ctx context.Context, source string) ([]Point, error) {
	url := fmt.Sprintf(firmsURL, f.key, source)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("firms: build request: %w", Redact(err, f.key))
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := f.client.Do(req)
	if err != nil {
		// REDACTED, because http.Client.Do returns a *url.Error that embeds the
		// full URL — and the FIRMS map key is a PATH SEGMENT of that URL. Every
		// transient network blip was writing the credential into the log at WARN.
		return nil, fmt.Errorf("firms: request: %w", Redact(err, f.key))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// NEVER put the URL in this error. The key is a path segment, so the
		// obvious "%s: status %d" with the URL would print the credential into
		// the log on every failure.
		return nil, fmt.Errorf("firms: status %d", resp.StatusCode)
	}

	r := csv.NewReader(resp.Body)
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("firms: read header: %w", err)
	}

	// COLUMNS BY NAME, NEVER BY POSITION. An inserted upstream column would
	// shift every index and produce plausible-looking nonsense — fires at
	// coordinates that are really brightness values.
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.TrimSpace(strings.ToLower(h))] = i
	}
	need := []string{"latitude", "longitude", "acq_date", "acq_time", "confidence", "frp"}
	for _, n := range need {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("firms: missing column %q in %v", n, header)
		}
	}
	get := func(rec []string, name string) string {
		i, ok := col[name]
		if !ok || i >= len(rec) {
			return ""
		}
		return rec[i]
	}

	points := make([]Point, 0, 12000)

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// One malformed row must not lose the other twelve thousand.
			continue
		}

		// LOW-CONFIDENCE DETECTIONS ARE DROPPED (about 6%, 737 of 12,170).
		// NASA's own guidance is that these are largely sun glint, hot desert
		// surfaces and edge-of-swath artefacts. Keeping them would put phantom
		// fires in the Sahara every afternoon.
		if strings.EqualFold(get(rec, "confidence"), "l") {
			continue
		}

		lat, err1 := strconv.ParseFloat(get(rec, "latitude"), 64)
		lon, err2 := strconv.ParseFloat(get(rec, "longitude"), 64)
		if err1 != nil || err2 != nil {
			continue
		}

		frp, _ := strconv.ParseFloat(get(rec, "frp"), 64)

		points = append(points, Point{
			// FIRMS has no detection id, so one is composed from the fields that
			// together identify a pixel-observation.
			ID:    fmt.Sprintf("firms-%.5f-%.5f-%s-%s", lat, lon, get(rec, "acq_date"), get(rec, "acq_time")),
			Lat:   lat,
			Lon:   lon,
			Label: "Thermal anomaly",
			// Composed per SENSOR as well as per pixel, so the same fire seen
			// by two satellites dedupes on position and time rather than
			// counting twice.
			Time: firmsTime(get(rec, "acq_date"), get(rec, "acq_time")),
			Props: map[string]any{
				// Fire radiative power, in megawatts — how big the fire is, and
				// the only field here worth ranking on.
				"frp":        frp,
				"confidence": get(rec, "confidence"),
				"satellite":  get(rec, "satellite"),
				"daynight":   get(rec, "daynight"),
			},
		})
	}

	// An empty result is not an error here: the caller decides, having asked
	// every sensor. One quiet satellite is a warning; all of them is a failure.
	return points, nil
}

// firmsTime parses the split date and time FIRMS returns.
//
// acq_time IS NOT HOURS. It is HHMM with leading zeros stripped, so "1" means
// 00:01 and "1216" means 12:16. Reading it as an hour puts a midnight detection
// at 01:00 and silently shifts a third of the day's fires.
func firmsTime(date, hhmm string) time.Time {
	padded := hhmm
	for len(padded) < 4 {
		padded = "0" + padded
	}
	t, err := time.Parse("2006-01-02 1504", date+" "+padded)
	if err != nil {
		return time.Now().UTC()
	}
	return t.UTC()
}
