package feed

import (
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// ENTSO-E — the European grid, zone by zone, as it is running now.
//
// WHY THIS IS THE STRONGEST INFRASTRUCTURE LAYER HERE
// The power-plant layer says where generation capacity is; the emissions layer
// says what a facility emitted last year. This says what the grid is DOING
// this quarter-hour: how much load each bidding zone is carrying, and from
// what — nuclear, gas, coal, wind, solar, hydro. When a cold snap hits, a
// reactor trips or an interconnector fails, it shows up here first, in
// megawatts, before it is news.
//
// ENTSO-E is the transmission operators' own transparency platform, so these
// are the numbers the operators themselves publish, not an estimate.
//
// SHAPE OF THE DATA, AND WHY THE PARSER LOOKS LIKE THIS
// The API answers XML, not JSON, and a document is a set of TimeSeries each
// carrying a Period: a start/end interval, a resolution ("PT15M"), and Points
// numbered by POSITION rather than timestamped. Position 1 is the first
// interval after start, so a point's time is start + (position-1) x resolution
// — read any other way the series lands hours off. Generation is split by
// psrType, a B-code per fuel.
//
// One mark per bidding zone, at the zone's centre. A zone is a country or a
// part of one; the mark says so.
const entsoeBase = "https://web-api.tp.entsoe.eu/api"

// The zones worth carrying: the large synchronous areas plus the ones whose
// grid is a geopolitical fact in itself. Each is an EIC code and a place.
var entsoeZones = []struct {
	eic, name string
	lat, lon  float64
}{
	{"10Y1001A1001A83F", "Germany", 51.1, 10.4},
	{"10YFR-RTE------C", "France", 46.6, 2.3},
	{"10YES-REE------0", "Spain", 40.3, -3.7},
	{"10Y1001A1001A73I", "Italy (north)", 45.4, 9.2},
	{"10YGB----------A", "Great Britain", 54.0, -2.0},
	{"10YPL-AREA-----S", "Poland", 52.1, 19.4},
	{"10YNL----------L", "Netherlands", 52.2, 5.3},
	{"10YBE----------2", "Belgium", 50.6, 4.6},
	{"10YAT-APG------L", "Austria", 47.6, 14.1},
	{"10YCH-SWISSGRIDZ", "Switzerland", 46.8, 8.2},
	{"10YCZ-CEPS-----N", "Czechia", 49.8, 15.3},
	{"10YSE-1--------K", "Sweden", 62.0, 15.0},
	{"10YNO-0--------C", "Norway", 61.0, 9.0},
	{"10YFI-1--------U", "Finland", 64.0, 26.0},
	{"10YDK-1--------W", "Denmark (west)", 56.2, 9.0},
	{"10YPT-REN------W", "Portugal", 39.6, -8.0},
	{"10YGR-HTSO-----Y", "Greece", 39.0, 22.0},
	{"10YRO-TEL------P", "Romania", 45.9, 25.0},
	{"10YHU-MAVIR----U", "Hungary", 47.2, 19.5},
	{"10YCA-BULGARIA-R", "Bulgaria", 42.7, 25.5},
	{"10YSK-SEPS-----K", "Slovakia", 48.7, 19.7},
	{"10YIE-1001A00010", "Ireland", 53.3, -8.0},
	// NOT LISTED, and each for a checked reason rather than an oversight:
	// Great Britain left the platform after Brexit, and Ukraine and Turkey are
	// observer members — all three answer "No matching data found" for both
	// load and generation. Ukraine's grid is the one worth wanting here; its
	// operator publishes separately, which is a source of its own, not this one.
}

// psrTypes maps ENTSO-E's B-codes to fuels. Only the ones that appear.
var psrTypes = map[string]string{
	"B01": "biomass", "B02": "lignite", "B03": "coal gas", "B04": "gas",
	"B05": "hard coal", "B06": "oil", "B07": "oil shale", "B08": "peat",
	"B09": "geothermal", "B10": "pumped storage", "B11": "run-of-river hydro",
	"B12": "reservoir hydro", "B13": "marine", "B14": "nuclear",
	"B15": "other renewable", "B16": "solar", "B17": "waste",
	"B18": "wind offshore", "B19": "wind onshore", "B20": "other",
}

// Which fuels count as low-carbon, for the share a viewer actually reads.
var lowCarbon = map[string]bool{
	"nuclear": true, "solar": true, "wind offshore": true, "wind onshore": true,
	"run-of-river hydro": true, "reservoir hydro": true, "geothermal": true,
	"biomass": true, "marine": true,
}

const entsoeWorkers = 4

type ENTSOE struct {
	client *http.Client
	key    string
}

func NewENTSOE(key string) Source {
	if key == "" {
		return nil
	}
	return &ENTSOE{client: NewClient(90 * time.Second), key: key}
}

func (e *ENTSOE) Name() string { return "grid" }

// Quarter-hourly data, published with a lag of minutes. Fifteen matches the
// resolution; asking faster re-reads the same intervals.
func (e *ENTSOE) Interval() time.Duration { return 15 * time.Minute }
func (e *ENTSOE) Timeout() time.Duration  { return 8 * time.Minute }

// glDocument is the XML shape, only as deep as this reads it.
type glDocument struct {
	TimeSeries []struct {
		PSR struct {
			Type string `xml:"psrType"`
		} `xml:"MktPSRType"`
		// A generation document carries inBiddingZone; consumption of storage
		// carries outBiddingZone, and those are SUBTRACTED, not added.
		OutZone string `xml:"outBiddingZone_Domain.mRID"`
		InZone  string `xml:"inBiddingZone_Domain.mRID"`
		Period  struct {
			Interval struct {
				Start string `xml:"start"`
				End   string `xml:"end"`
			} `xml:"timeInterval"`
			Resolution string `xml:"resolution"`
			Points     []struct {
				Position int     `xml:"position"`
				Quantity float64 `xml:"quantity"`
			} `xml:"Point"`
		} `xml:"Period"`
	} `xml:"TimeSeries"`
	Reason struct {
		Text string `xml:"text"`
	} `xml:"Reason"`
}

type zoneState struct {
	loadMW     float64
	byFuel     map[string]float64
	loadSeries map[string]float64
	at         time.Time
}

func (e *ENTSOE) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu     sync.Mutex
		states = map[int]*zoneState{}
		wg     sync.WaitGroup
		failed int
	)
	jobs := make(chan int)
	for w := 0; w < entsoeWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				st, err := e.zone(ctx, entsoeZones[i].eic)
				if err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
					slog.Debug("grid: zone failed", "zone", entsoeZones[i].name, "err", Redact(err, e.key))
					continue
				}
				mu.Lock()
				states[i] = st
				mu.Unlock()
			}
		}()
	}
	go func() {
		for i := range entsoeZones {
			jobs <- i
		}
		close(jobs)
	}()
	wg.Wait()

	if len(states) == 0 {
		return nil, fmt.Errorf("grid: all %d zones failed", len(entsoeZones))
	}
	if failed > 0 {
		slog.Warn("grid: some zones unavailable", "failed", failed, "ok", len(states))
	}

	idxs := make([]int, 0, len(states))
	for i := range states {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)

	points := make([]Point, 0, len(idxs))
	for _, i := range idxs {
		z, st := entsoeZones[i], states[i]

		total, clean := 0.0, 0.0
		for fuel, mw := range st.byFuel {
			if mw <= 0 {
				continue
			}
			total += mw
			if lowCarbon[fuel] {
				clean += mw
			}
		}

		props := map[string]any{
			"zone":      z.name,
			"eic":       z.eic,
			"precision": "bidding zone",
		}
		if st.loadMW > 0 {
			props["load_mw"] = round2(st.loadMW)
		}
		if total > 0 {
			props["generation_mw"] = round2(total)
			props["low_carbon_pct"] = round2(clean / total * 100)
			// Every fuel with output, largest first, as one readable line.
			props["mix"] = fuelMix(st.byFuel, total)
			for fuel, mw := range st.byFuel {
				if mw > 0 {
					props["mw_"+strings.ReplaceAll(fuel, " ", "_")] = round2(mw)
				}
			}
		}
		if len(st.loadSeries) > 1 {
			props["series"] = st.loadSeries
			props["series_unit"] = "load, MW"
		}

		label := z.name + " grid"
		if st.loadMW > 0 {
			label = fmt.Sprintf("%s — %s GW load", z.name, fmtGW(st.loadMW))
		}
		if total > 0 {
			label += fmt.Sprintf(", %.0f%% low-carbon", clean/total*100)
		}

		points = append(points, Point{
			ID:    "grid-" + z.eic,
			Lat:   z.lat,
			Lon:   z.lon,
			Label: label,
			Time:  st.at,
			Props: props,
		})
	}
	return points, nil
}

// zone fetches one bidding zone's load and generation mix.
func (e *ENTSOE) zone(ctx context.Context, eic string) (*zoneState, error) {
	now := time.Now().UTC()
	// Six hours back: enough for a readable load curve, and short enough that
	// a zone publishing late still has something in the window.
	start := now.Add(-6 * time.Hour).Format("200601021500")
	end := now.Format("200601021500")

	st := &zoneState{byFuel: map[string]float64{}, loadSeries: map[string]float64{}}

	// Total load. A65/A16 is "actual total load", the number everyone quotes.
	//
	// NOT EVERY ZONE PUBLISHES IT. Great Britain left the platform after
	// Brexit; Ukraine and Turkey are observer members. They still publish
	// generation, so a missing load is a gap in the mark, not a reason to
	// have no mark — which is what returning here did, and it silently cost
	// three of Europe's most interesting grids.
	var load glDocument
	if err := e.query(ctx, map[string]string{
		"documentType": "A65", "processType": "A16", "outBiddingZone_Domain": eic,
		"periodStart": start, "periodEnd": end,
	}, &load); err != nil {
		slog.Debug("grid: load unavailable", "eic", eic, "err", Redact(err, e.key))
	}
	for _, ts := range load.TimeSeries {
		for t, v := range seriesOfPeriod(ts.Period.Interval.Start, ts.Period.Resolution, tsPoints(ts.Period.Points)) {
			st.loadSeries[t.UTC().Format("15:04")] = round2(v)
			if t.After(st.at) {
				st.at, st.loadMW = t, v
			}
		}
	}

	// Generation per fuel. A75/A16 is "actual generation per production type".
	var gen glDocument
	if err := e.query(ctx, map[string]string{
		"documentType": "A75", "processType": "A16", "in_Domain": eic,
		"periodStart": start, "periodEnd": end,
	}, &gen); err != nil {
		slog.Debug("grid: generation unavailable", "eic", eic, "err", Redact(err, e.key))
		// Load alone is a usable mark; neither is not.
		if st.loadMW == 0 {
			return nil, fmt.Errorf("no load and no generation")
		}
		return st, nil
	}
	for _, ts := range gen.TimeSeries {
		fuel := psrTypes[ts.PSR.Type]
		if fuel == "" {
			continue
		}
		latestT, latestV := time.Time{}, 0.0
		for t, v := range seriesOfPeriod(ts.Period.Interval.Start, ts.Period.Resolution, tsPoints(ts.Period.Points)) {
			if t.After(latestT) {
				latestT, latestV = t, v
			}
		}
		if latestT.IsZero() {
			continue
		}
		// A series carrying outBiddingZone is CONSUMPTION — pumped storage
		// filling, a battery charging. Counting it as generation double-counts
		// the grid and pushes the low-carbon share above 100%.
		if ts.OutZone != "" && ts.InZone == "" {
			st.byFuel[fuel] -= latestV
			continue
		}
		st.byFuel[fuel] += latestV
		if latestT.After(st.at) {
			st.at = latestT
		}
	}
	if st.at.IsZero() {
		st.at = now
	}
	return st, nil
}

func (e *ENTSOE) query(ctx context.Context, params map[string]string, out *glDocument) error {
	u := entsoeBase + "?securityToken=" + e.key
	for k, v := range params {
		u += "&" + k + "=" + v
	}
	b, err := getBody(ctx, e.client, u, nil)
	if err != nil {
		return Redact(err, e.key)
	}
	if err := xml.Unmarshal(b, out); err != nil {
		return fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	// "No matching data found" arrives as an Acknowledgement document with a
	// Reason, HTTP 200. An empty result is not an error worth failing on.
	if len(out.TimeSeries) == 0 && out.Reason.Text != "" {
		return fmt.Errorf("%s", out.Reason.Text)
	}
	return nil
}

type tsPoint struct {
	pos int
	qty float64
}

func tsPoints(ps []struct {
	Position int     `xml:"position"`
	Quantity float64 `xml:"quantity"`
}) []tsPoint {
	out := make([]tsPoint, 0, len(ps))
	for _, p := range ps {
		out = append(out, tsPoint{p.Position, p.Quantity})
	}
	return out
}

// seriesOfPeriod turns positions into times.
//
// POSITION 1 IS THE FIRST INTERVAL AFTER START, not start itself offset by
// zero — so the time is start + (position-1) x resolution. Reading position
// as an offset from zero puts the whole series one interval early, which on a
// quarter-hourly feed is invisible and on an hourly one is an hour of error.
func seriesOfPeriod(start, resolution string, points []tsPoint) map[time.Time]float64 {
	t0, err := time.Parse("2006-01-02T15:04Z", start)
	if err != nil {
		if t0, err = time.Parse(time.RFC3339, start); err != nil {
			return nil
		}
	}
	step := resolutionOf(resolution)
	out := make(map[time.Time]float64, len(points))
	for _, p := range points {
		out[t0.Add(time.Duration(p.pos-1)*step)] = p.qty
	}
	return out
}

// resolutionOf reads the ISO-8601 durations ENTSO-E actually uses.
func resolutionOf(r string) time.Duration {
	switch r {
	case "PT15M":
		return 15 * time.Minute
	case "PT30M":
		return 30 * time.Minute
	case "PT60M", "PT1H":
		return time.Hour
	case "P1D":
		return 24 * time.Hour
	}
	return time.Hour
}

// fuelMix names the fuels carrying the grid, largest first, with their share.
func fuelMix(byFuel map[string]float64, total float64) string {
	type kv struct {
		fuel string
		mw   float64
	}
	var all []kv
	for f, mw := range byFuel {
		if mw > 0 {
			all = append(all, kv{f, mw})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mw > all[j].mw })
	parts := make([]string, 0, 5)
	for i, x := range all {
		if i == 5 {
			break
		}
		parts = append(parts, fmt.Sprintf("%s %.0f%%", x.fuel, x.mw/total*100))
	}
	return strings.Join(parts, ", ")
}

func fmtGW(mw float64) string { return fmt.Sprintf("%.1f", mw/1000) }
