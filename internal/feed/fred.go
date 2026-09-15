package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// FRED — five US macro series, as gauges on the desk.
//
// Exactly the series named when the key was requested, and no more: the
// ten-year yield, the 2s10s spread, the Fed funds rate, WTI crude and the
// trade-weighted dollar. Rates and spreads are what move first when the world
// does, and a month of each shows the direction. Values with no place, so
// gauges, never marks.
//
// One request per series per hour — FRED updates daily — with a thirty-
// observation lookback. Attribution: FRED, Federal Reserve Bank of St. Louis.
const fredURL = "https://api.stlouisfed.org/fred/series/observations?series_id=%s&api_key=%s&file_type=json&sort_order=desc&limit=30"

var fredSeries = []struct{ id, label, unit string }{
	{"DGS10", "US 10-year Treasury", "%"},
	{"T10Y2Y", "2s10s spread", "pts"},
	{"FEDFUNDS", "Fed funds rate", "%"},
	{"DCOILWTICO", "WTI crude", "USD/bbl"},
	{"DTWEXBGS", "Trade-weighted dollar", "index"},
}

type FRED struct {
	gaugeSet
	client *http.Client
	key    string
}

func NewFRED(key string) Source {
	if key == "" {
		return nil
	}
	return &FRED{client: NewClient(30 * time.Second), key: key}
}

func (f *FRED) Name() string { return "macro" }

func (f *FRED) Interval() time.Duration { return 1 * time.Hour }
func (f *FRED) Timeout() time.Duration  { return 2 * time.Minute }

func (f *FRED) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu     sync.Mutex
		gauges []Gauge
		wg     sync.WaitGroup
		failed int
	)
	now := time.Now().UTC()
	for _, s := range fredSeries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			series, latest, err := f.series(ctx, s.id)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				slog.Warn("macro: series failed", "series", s.id, "err", Redact(err, f.key))
				return
			}
			mu.Lock()
			gauges = append(gauges, Gauge{
				ID: "fred-" + s.id, Label: s.label, Value: latest, Unit: s.unit,
				Change: changePct(series), Series: series, Note: "FRED " + s.id,
				Link: "https://fred.stlouisfed.org/series/" + s.id, At: now,
			})
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(gauges) == 0 {
		return nil, fmt.Errorf("macro: all %d series failed", failed)
	}
	f.publish(gauges)
	return []Point{}, nil
}

// series returns date -> value for the last thirty observations, and the
// latest value. FRED writes a missing observation as "." — a weekend for a
// daily series — and those are skipped rather than read as zero.
func (f *FRED) series(ctx context.Context, id string) (map[string]float64, float64, error) {
	b, err := getBody(ctx, f.client, fmt.Sprintf(fredURL, id, f.key), nil)
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		Observations []struct {
			Date  string `json:"date"`
			Value string `json:"value"`
		} `json:"observations"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, 0, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	series := map[string]float64{}
	latest, have := 0.0, false
	for _, o := range out.Observations { // newest first
		v, err := strconv.ParseFloat(o.Value, 64)
		if err != nil {
			continue // "."
		}
		series[o.Date] = v
		if !have {
			latest, have = v, true
		}
	}
	if !have {
		return nil, 0, fmt.Errorf("no numeric observations")
	}
	return series, latest, nil
}
