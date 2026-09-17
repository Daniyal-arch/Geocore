package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NOAA CO-OPS — storm surge, as the tide gauges measure it.
//
// WHAT THIS LAYER CLAIMS, AND HOW IT DIFFERS FROM THE BUOYS NEXT DOOR
// buoys.go draws NOAA NDBC: moored buoys in open water reporting WAVE height,
// wind and sea temperature — what the sea surface is doing OFFSHORE. This is a
// different instrument answering a different question. CO-OPS gauges are bolted
// to piers and bulkheads ON THE COAST, and they measure the HEIGHT OF THE WATER
// against a surveyed vertical datum. A nine-metre swell at a buoy is a hazard to
// a ship; a metre of unexpected water at a gauge is a hazard to a city. The two
// layers overlap geographically and share an agency, and they are not the same
// claim.
//
// WHY THE NUMBER HERE IS A DIFFERENCE AND NOT A LEVEL
// A tide gauge on its own is uninteresting: most of what it reads is the moon,
// and the moon is not news. The astronomical tide is PREDICTED years ahead from
// each station's harmonic constituents, so the residual — observed minus
// predicted — is the part the atmosphere is responsible for. That residual IS
// storm surge. It is the number that decides whether a hurricane floods a
// downtown, and it is what this layer puts on the globe. A negative residual is
// equally real: offshore wind can blow the water OUT of a bay and ground ships
// at the dock.
//
// Keyless, no registration. Two separate services are involved, and conflating
// them is the first thing that goes wrong: `mdapi` serves STATION METADATA
// (who and where), `api/prod/datagetter` serves MEASUREMENTS (one station per
// request). See the fan-out note on coopsSelect for what that costs and how
// this file keeps the cost honest.
const (
	// Station metadata: 777 KB describing every water-level station. Static —
	// gauges are surveyed structures, not things that move.
	coopsStationsURL  = "https://api.tidesandcurrents.noaa.gov/mdapi/prod/webapi/stations.json?type=waterlevels"
	coopsStationCache = "coops_stations.json"
	coopsStationTTL   = 7 * 24 * time.Hour

	// Measurements. One station per request, always.
	coopsDataURL = "https://api.tidesandcurrents.noaa.gov/api/prod/datagetter"

	// The predicted tide is a closed-form function of time, so a table of it
	// can be fetched once and reused. See predictions().
	coopsPredCache = "coops_predictions.json"
	coopsPredTTL   = 6 * time.Hour
	coopsPredBack  = 48 * time.Hour
	coopsPredAhead = 18 * time.Hour

	// Politeness. Measured, not guessed — see the throttling note below.
	coopsWorkers = 2
	coopsSpacing = 650 * time.Millisecond

	// A 48-hour surge series, for the handful of gauges actually doing
	// something. Same shape as the buoy wave series next door.
	coopsSeriesHours = 48
	coopsSeriesStep  = 3 * time.Hour
	coopsSeriesMax   = 8
	coopsSeriesFloor = 0.30 // metres of |surge| worth charting

	// Two gauges inside one harbour are one piece of information. 25 km keeps
	// distinct stretches of coast and collapses the ship-channel clusters.
	coopsThinKm = 25.0
)

// WaterLevels polls a bounded set of CO-OPS tide gauges.
//
// # THE THROTTLE, AND HOW WE FOUND IT
//
// The datagetter has no bulk mode. This was not assumed — it was checked:
// comma-separated station lists are rejected ("The Station ID is a seven digit
// number"), station=all likewise, omitting the station returns HTTP 500, and
// the dpapi service exposes only metadata and long-term sea-level trends. The
// decisive evidence is that NOAA'S OWN STATION MAP fetches one station per
// request, lazily, when you click a marker. There is no bulk endpoint to find.
//
// Fetching all 302 stations was then measured directly: 212 requests in 44
// seconds across 4 workers earned a CLIENT-WIDE BLOCK. Every station — including
// ones that had answered seconds earlier — returned HTTP 403 with a bare
// {"message":"Forbidden"}. That is an AWS API Gateway burst throttle, and note
// what it is NOT: it is not 429, it carries no Retry-After, and so the Throttled
// machinery in diskcache.go never sees it and the poller's backoff learns
// nothing. It cleared on its own in about a minute.
//
// So the budget is a rate, not just a count, and both are bounded here:
// coopsWorkers concurrent requests spaced coopsSpacing apart is ~1.5 req/s,
// roughly a third of the rate that tripped the block.
type WaterLevels struct {
	client *http.Client
	pace   coopsPacer
}

func NewWaterLevels() *WaterLevels {
	// Generous per-request budget: the datagetter answers in ~1 s normally but
	// a 66-hour prediction pull is 25 KB and has been seen to take several.
	return &WaterLevels{client: NewClient(60 * time.Second)}
}

func (w *WaterLevels) Name() string { return "water_levels" }

// Interval: CO-OPS publishes a new six-minute reading every six minutes, so
// there is always something newer. That is not a reason to ask every six
// minutes.
//
// Surge is a multi-hour signal — it builds over a tide cycle and peaks around
// high water — so twenty minutes loses nothing operationally while cutting the
// request count to a third of what chasing the native cadence would cost. It
// also keeps a whole poll (~62 measurements, paced) comfortably inside one
// interval with room for the occasional prediction refresh on top.
func (w *WaterLevels) Interval() time.Duration { return 20 * time.Minute }

// Timeout: one poll is ~62 paced requests at ~1.5/s, so roughly 45 s, and a poll
// that also refreshes the prediction table is about double that. The default
// 30 s deadline would cancel every single one.
func (w *WaterLevels) Timeout() time.Duration { return 4 * time.Minute }

// coopsPacer spreads request STARTS across time.
//
// A worker pool alone does not bound the rate: two workers against a fast
// endpoint is still a fast client. The pool caps how many requests are in
// flight, this caps how often a new one begins, and the throttle above cares
// about the second one.
type coopsPacer struct {
	mu   sync.Mutex
	next time.Time
}

func (p *coopsPacer) wait(ctx context.Context) error {
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	at := p.next
	p.next = at.Add(coopsSpacing)
	p.mu.Unlock()

	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// --- station metadata -------------------------------------------------------

type coopsMeta struct {
	Count    int `json:"count"`
	Stations []struct {
		ID           string  `json:"id"`
		Name         string  `json:"name"`
		State        string  `json:"state"`
		Lat          float64 `json:"lat"`
		Lng          float64 `json:"lng"`
		GreatLakes   bool    `json:"greatlakes"`
		Affiliations string  `json:"affiliations"`
	} `json:"stations"`
}

type coopsStation struct {
	ID     string
	Name   string
	State  string
	Lat    float64
	Lon    float64
	Region string
	Ports  bool
}

// coopsRegions bounds the work and guarantees no coast goes dark.
//
// A single global cap would not do: ranked by hurricane exposure it would spend
// every slot on the Gulf and leave the Pacific, Alaska and Hawaii with nothing,
// so a West Coast event would be invisible. Per-region quotas buy coverage
// everywhere and still weight the total toward the coasts where surge kills.
//
// The Great Lakes are deliberately absent, and not for lack of interest — lake
// seiche is real. They are excluded because SURGE IS UNDEFINED THERE: those
// stations have no MLLW datum ("There is no MLLW for the station") and no
// predictions at all ("Great Lakes stations don't have Predictions data"),
// because there is no astronomical tide to predict. Observed minus predicted
// cannot be computed, so the claim this layer makes cannot be made about them.
var coopsRegions = []struct {
	name   string
	states []string
	quota  int
}{
	{"gulf", []string{"TX", "LA", "MS", "AL", "FL"}, 20},
	{"southeast", []string{"GA", "SC", "NC"}, 7},
	{"midatlantic", []string{"VA", "MD", "DC", "DE", "NJ", "NY", "PA"}, 8},
	{"northeast", []string{"CT", "RI", "MA", "ME", "NH"}, 5},
	{"caribbean", []string{"PR", "VI", "Bermuda"}, 5},
	{"westcoast", []string{"CA", "OR", "WA"}, 8},
	{"alaska", []string{"AK"}, 5},
	{"pacific", []string{"HI", "American Samoa", "Guam", "United States of America"}, 4},
}

// stations returns the bounded, cached set this feed polls.
//
// The metadata is 777 KB and describes surveyed structures, so it is cached for
// a week. This is exactly the case the cachedJSON doc comment warns about: the
// interval lives in memory, so without a disk cache every process restart pulls
// the whole file again, and in development that is a restart every few minutes.
func (w *WaterLevels) stations(ctx context.Context) ([]coopsStation, error) {
	var meta coopsMeta
	err := cachedJSON("water_levels", coopsStationCache, coopsStationTTL, func() ([]byte, error) {
		return getBody(ctx, w.client, coopsStationsURL, nil)
	}, &meta)
	if err != nil {
		return nil, fmt.Errorf("water_levels: stations: %w", err)
	}
	if len(meta.Stations) == 0 {
		return nil, fmt.Errorf("water_levels: station list decoded to nothing")
	}
	sel := coopsSelect(meta)
	if len(sel) == 0 {
		return nil, fmt.Errorf("water_levels: no stations selected from %d", len(meta.Stations))
	}
	return sel, nil
}

// coopsSelect picks the stations to poll: per-region quotas, spatially thinned,
// preferring PORTS gauges.
//
// PORTS (Physical Oceanographic Real-Time System) is NOAA's own marker for the
// gauges installed at major commercial ports because somebody needs the water
// level to move a ship. Using it beats hand-curating a list of "important"
// harbours: it is upstream's judgement, it is in the metadata already, and it
// does not rot when a port is added.
//
// The station-level `stormsurge` flag looks like the obvious filter and is a
// trap — it is true for exactly two stations in the entire network, both in the
// Bering Sea.
//
// Thinning matters more than it sounds. Texas alone has 38 gauges, most of them
// strung along the Houston Ship Channel within a few kilometres of each other;
// without a separation rule a quota of 20 would buy twenty readings of the same
// piece of water.
func coopsSelect(meta coopsMeta) []coopsStation {
	var out []coopsStation
	for _, reg := range coopsRegions {
		want := map[string]bool{}
		for _, s := range reg.states {
			want[s] = true
		}
		var pool []coopsStation
		for _, s := range meta.Stations {
			if s.GreatLakes || !want[s.State] {
				continue
			}
			if s.Lat == 0 && s.Lng == 0 {
				continue
			}
			pool = append(pool, coopsStation{
				ID: s.ID, Name: s.Name, State: s.State,
				Lat: s.Lat, Lon: s.Lng, Region: reg.name,
				Ports: strings.Contains(s.Affiliations, "PORTS"),
			})
		}
		// PORTS first, then by id. CO-OPS ids run along the coast, so id order
		// is roughly geographic order and the result is a stable, even sweep.
		sort.Slice(pool, func(i, j int) bool {
			if pool[i].Ports != pool[j].Ports {
				return pool[i].Ports
			}
			return pool[i].ID < pool[j].ID
		})

		// Greedy max-min: take the best-ranked station that is far enough from
		// everything already taken.
		//
		// THE QUOTA IS A CAP, NOT A TARGET, and the separation is never relaxed
		// to meet it. An earlier version dropped the separation to zero when a
		// region came up short, which sounds harmless and is the exact opposite
		// of the point: on a coast whose gauges are clustered it back-filled the
		// remaining slots with the very duplicates the thinning had just
		// rejected, spending eighteen requests on one ship channel. If a region
		// only supports six well-separated gauges then six is the right answer
		// and the other fourteen requests are better not made at all.
		taken := make([]coopsStation, 0, reg.quota)
		for _, c := range pool {
			if len(taken) >= reg.quota {
				break
			}
			ok := true
			for _, t := range taken {
				if coopsKm(c.Lat, c.Lon, t.Lat, t.Lon) < coopsThinKm {
					ok = false
					break
				}
			}
			if ok {
				taken = append(taken, c)
			}
		}
		out = append(out, taken...)
	}
	return out
}

// coopsKm is great-circle distance in kilometres.
func coopsKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp := (lat2 - lat1) * math.Pi / 180
	dl := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// --- the datagetter ---------------------------------------------------------

// coopsErr is how this API reports failure, and it does NOT always use the
// status code to do it.
//
// TRAP: "No data was found. This product may not be offered at this station at
// the requested time." arrives as HTTP 200 with an error object and no data
// array. getBody is perfectly happy with it and so is encoding/json — the
// struct simply decodes with an empty Data, and the station silently vanishes
// from the layer with nothing logged. A bad datum or a bad station id, by
// contrast, is a genuine 400. Both have to be checked, and only the body
// distinguishes the first from a real but empty answer.
type coopsErr struct {
	Message string `json:"message"`
}

type coopsObsResp struct {
	Error *coopsErr `json:"error"`
	Data  []struct {
		T string `json:"t"`
		V string `json:"v"`
		S string `json:"s"`
		F string `json:"f"`
		Q string `json:"q"`
	} `json:"data"`
}

type coopsPredResp struct {
	Error       *coopsErr `json:"error"`
	Predictions []struct {
		T string `json:"t"`
		V string `json:"v"`
	} `json:"predictions"`
}

// coopsQuery builds a datagetter URL. Every measurement request shares these:
// GMT so the timestamps from the two products are directly comparable, metric
// so surge is in metres, and MLLW so observation and prediction are measured
// from the SAME vertical datum — a surge computed across two datums is just the
// offset between them.
func coopsQuery(station, product string, extra map[string]string) string {
	q := url.Values{}
	q.Set("station", station)
	q.Set("product", product)
	q.Set("datum", "MLLW")
	q.Set("time_zone", "gmt")
	q.Set("units", "metric")
	q.Set("format", "json")
	q.Set("application", "geocore")
	for k, v := range extra {
		q.Set(k, v)
	}
	return coopsDataURL + "?" + q.Encode()
}

// coopsTimeLayout is what the API emits. Because time_zone=gmt, it is UTC
// despite carrying no zone.
const coopsTimeLayout = "2006-01-02 15:04"

func coopsParseTime(s string) (time.Time, bool) {
	t, err := time.ParseInLocation(coopsTimeLayout, s, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// --- predictions ------------------------------------------------------------

// coopsPredTable is station id -> CO-OPS timestamp -> predicted metres.
//
// Keyed by the API's own timestamp STRING on purpose. The observation carries
// the same string, both products are on the same six-minute grid, and both are
// requested in GMT, so matching is an exact map lookup with no parsing, no
// interpolation and no opportunity to get a time zone wrong.
type coopsPredTable map[string]map[string]float64

// predictions returns the predicted tide for every polled station, cached.
//
// WHY THIS IS CACHEABLE AND THE OBSERVATIONS ARE NOT
// The predicted tide is astronomy. It is computed from harmonic constituents
// that are revised about once a year, so the prediction for a given minute is
// fixed long in advance and re-fetching it hourly would buy literally nothing.
// Caching it is what turns the steady-state cost of this feed from two requests
// per station per poll into one.
//
// This is also the rare case where "a stale cache beats an empty layer" costs
// nothing at all: a table fetched hours ago is not degraded, it is still exactly
// right. The only thing staleness can do is run off the END of the window, which
// is why the window reaches coopsPredAhead into the future — well past the TTL,
// so even a badly stale table still covers the present moment.
func (w *WaterLevels) predictions(ctx context.Context, sts []coopsStation) (coopsPredTable, error) {
	table := coopsPredTable{}
	err := cachedJSON("water_levels", coopsPredCache, coopsPredTTL, func() ([]byte, error) {
		built := w.fetchPredictions(ctx, sts)
		// Do not let a throttled or half-failed sweep become the cached copy:
		// it would be served for the whole TTL and most stations would show no
		// surge at all, with the cache looking perfectly healthy. Refusing here
		// makes cachedJSON fall back to the previous good table, which for this
		// data is still correct.
		if len(built) < len(sts)*3/5 {
			return nil, fmt.Errorf("only %d/%d stations returned predictions", len(built), len(sts))
		}
		return json.Marshal(built)
	}, &table)
	if err != nil {
		return nil, err
	}
	return table, nil
}

// fetchPredictions pulls one prediction window per station, paced.
func (w *WaterLevels) fetchPredictions(ctx context.Context, sts []coopsStation) coopsPredTable {
	begin := time.Now().UTC().Add(-coopsPredBack)
	hours := int((coopsPredBack + coopsPredAhead) / time.Hour)

	out := coopsPredTable{}
	var mu sync.Mutex
	w.fanOut(ctx, len(sts), func(i int) {
		st := sts[i]
		u := coopsQuery(st.ID, "predictions", map[string]string{
			"begin_date": begin.Format("20060102 15:04"),
			"range":      strconv.Itoa(hours),
		})
		body, err := getBody(ctx, w.client, u, nil)
		if err != nil {
			slog.Debug("water_levels: predictions unavailable", "station", st.ID, "err", err)
			return
		}
		var r coopsPredResp
		if err := json.Unmarshal(body, &r); err != nil {
			slog.Debug("water_levels: predictions did not decode", "station", st.ID, "err", err)
			return
		}
		if r.Error != nil {
			slog.Debug("water_levels: predictions refused", "station", st.ID, "msg", r.Error.Message)
			return
		}
		m := make(map[string]float64, len(r.Predictions))
		for _, p := range r.Predictions {
			if v, err := strconv.ParseFloat(p.V, 64); err == nil {
				m[p.T] = v
			}
		}
		if len(m) == 0 {
			return
		}
		mu.Lock()
		out[st.ID] = m
		mu.Unlock()
	})
	return out
}

// --- fan-out ----------------------------------------------------------------

// fanOut runs job(i) for i in [0,n) across coopsWorkers goroutines, with every
// request start spaced by the pacer. Same shape as the buoy series fan-out next
// door; the pacer is the addition this upstream demands.
func (w *WaterLevels) fanOut(ctx context.Context, n int, job func(i int)) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < coopsWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := w.pace.wait(ctx); err != nil {
					return
				}
				job(idx)
			}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()
}

// --- fetch ------------------------------------------------------------------

type coopsReading struct {
	st        coopsStation
	at        time.Time
	observed  float64
	predicted float64
	surge     float64
	sigma     *float64
	verified  bool
}

func (w *WaterLevels) Fetch(ctx context.Context) ([]Point, error) {
	sts, err := w.stations(ctx)
	if err != nil {
		return nil, err
	}
	preds, err := w.predictions(ctx, sts)
	if err != nil {
		return nil, fmt.Errorf("water_levels: predictions: %w", err)
	}

	// A fixed-size slice plus a parallel ok[] rather than a mutex-guarded
	// append: each worker owns exactly one index, so there is nothing to lock
	// and the output keeps the station order.
	readings := make([]coopsReading, len(sts))
	ok := make([]bool, len(sts))
	w.fanOut(ctx, len(sts), func(i int) {
		r, err := w.latest(ctx, sts[i], preds[sts[i].ID])
		if err != nil {
			slog.Debug("water_levels: station unavailable", "station", sts[i].ID, "err", err)
			return
		}
		readings[i], ok[i] = *r, true
	})

	live := make([]coopsReading, 0, len(readings))
	for i := range readings {
		if ok[i] {
			live = append(live, readings[i])
		}
	}
	if len(live) == 0 {
		// Every station failing at once is the throttle, not the weather.
		return nil, fmt.Errorf("water_levels: no station returned a reading (throttled?)")
	}

	series := w.seriesFor(ctx, live, preds)

	points := make([]Point, 0, len(live))
	for _, r := range live {
		props := map[string]any{
			"surge_m":     coopsRound(r.surge),
			"surge_state": coopsSurgeState(r.surge),
			"observed_m":  coopsRound(r.observed),
			"predicted_m": coopsRound(r.predicted),
			"station":     r.st.ID,
			"region":      r.st.Region,
			"datum":       "MLLW",
			"observed_at": r.at.Format(time.RFC3339),
			// A CO-OPS gauge is a surveyed structure on a pier, levelled to a
			// network of benchmarks — a real position for a real object, not a
			// centroid, a geocode or a grid cell.
			"precision": "tide gauge, surveyed position",
		}
		if r.st.State != "" {
			props["state"] = r.st.State
		}
		if r.st.Ports {
			props["ports"] = true // NOAA-designated major port gauge
		}
		if r.sigma != nil {
			props["sigma_m"] = coopsRound(*r.sigma)
		}
		// Recent readings are preliminary: quality-controlled weeks later. Worth
		// saying, because this layer is read during the event, never after.
		if r.verified {
			props["quality"] = "verified"
		} else {
			props["quality"] = "preliminary"
		}
		if s, has := series[r.st.ID]; has && len(s) > 1 {
			props["series"] = s
			props["series_unit"] = "surge, m"
		}
		points = append(points, Point{
			ID:    "coops-" + r.st.ID,
			Lat:   r.st.Lat,
			Lon:   r.st.Lon,
			Label: fmt.Sprintf("%s — surge %+.2f m", r.st.Name, r.surge),
			Time:  r.at,
			Props: props,
		})
	}
	return points, nil
}

// latest reads one gauge's most recent six-minute observation and matches it to
// the prediction for the same instant.
func (w *WaterLevels) latest(ctx context.Context, st coopsStation, pred map[string]float64) (*coopsReading, error) {
	if len(pred) == 0 {
		return nil, fmt.Errorf("no prediction table")
	}
	u := coopsQuery(st.ID, "water_level", map[string]string{"date": "latest"})
	body, err := getBody(ctx, w.client, u, nil)
	if err != nil {
		return nil, err
	}
	var r coopsObsResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(body), err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("upstream: %s", r.Error.Message)
	}
	if len(r.Data) == 0 {
		return nil, fmt.Errorf("no observations")
	}
	// LAST, not [0]. date=latest normally returns a single record, but the same
	// struct is used for windowed requests where data runs oldest-to-newest,
	// and indexing [0] there silently reports a reading two days old as current.
	d := r.Data[len(r.Data)-1]
	obs, err := strconv.ParseFloat(d.V, 64)
	if err != nil {
		// A blank v is a sensor gap, not a malformed response.
		return nil, fmt.Errorf("unparseable level %q", d.V)
	}
	p, hasPred := coopsPredAt(pred, d.T)
	if !hasPred {
		return nil, fmt.Errorf("no prediction at %s", d.T)
	}
	at, okTime := coopsParseTime(d.T)
	if !okTime {
		return nil, fmt.Errorf("unparseable time %q", d.T)
	}
	out := &coopsReading{
		st: st, at: at,
		observed: obs, predicted: p, surge: obs - p,
		verified: d.Q == "v",
	}
	// `s` is the standard deviation of the one-second samples behind the
	// six-minute value — how choppy the water was, not an error bar on surge.
	if v, err := strconv.ParseFloat(d.S, 64); err == nil {
		out.sigma = &v
	}
	return out, nil
}

// coopsPredAt looks up the prediction for an observation timestamp.
//
// TRAP THIS EXISTS FOR: it is tempting to take the LAST entry of a
// predictions&date=latest response as "the prediction now". It is not. That
// response runs a few steps INTO THE FUTURE while the observation lags a few
// minutes behind, so the two are routinely one or two six-minute steps apart —
// at Anchorage, where the tide moves ~0.12 m in six minutes, that mismatch is
// larger than most of the surges this layer exists to show. Match the stamp.
//
// The neighbour search is a small mercy for gauges whose clock lands off the
// six-minute grid; beyond one step, report no surge rather than a wrong one.
func coopsPredAt(pred map[string]float64, stamp string) (float64, bool) {
	if v, ok := pred[stamp]; ok {
		return v, true
	}
	t, ok := coopsParseTime(stamp)
	if !ok {
		return 0, false
	}
	for _, d := range []time.Duration{-6 * time.Minute, 6 * time.Minute} {
		if v, ok := pred[t.Add(d).Format(coopsTimeLayout)]; ok {
			return v, true
		}
	}
	return 0, false
}

// --- series -----------------------------------------------------------------

// seriesFor builds a 48-hour surge history for the gauges where surge is
// actually happening.
//
// The budget rule is the one buoys.go uses for wave height: spend the extra
// requests where the data is interesting. A 48-hour observation pull is 36 KB
// and ~480 six-minute records — two orders of magnitude more than the latest
// reading — so doing it for every station every poll would undo the whole
// design. Doing it for the eight gauges furthest from prediction costs eight
// requests and produces the chart that matters: surge building through a tide
// cycle as a storm closes on the coast.
//
// TRAP: interval=h is SILENTLY IGNORED for product=water_level. It works for
// predictions, so it looks like it should work here, and the response comes back
// 200 with a plausible shape — just still at six-minute resolution and 20x the
// size you budgeted for. The hourly product (hourly_height) is a VERIFIED
// product and returns "No data was found" for anything recent, which is exactly
// the window this layer cares about. So: pull six-minute data and bucket it here.
func (w *WaterLevels) seriesFor(ctx context.Context, live []coopsReading, preds coopsPredTable) map[string]map[string]float64 {
	ranked := make([]coopsReading, len(live))
	copy(ranked, live)
	sort.Slice(ranked, func(i, j int) bool {
		return math.Abs(ranked[i].surge) > math.Abs(ranked[j].surge)
	})

	var want []coopsReading
	for _, r := range ranked {
		if len(want) >= coopsSeriesMax || math.Abs(r.surge) < coopsSeriesFloor {
			break
		}
		want = append(want, r)
	}
	out := map[string]map[string]float64{}
	if len(want) == 0 {
		return out
	}

	var mu sync.Mutex
	w.fanOut(ctx, len(want), func(i int) {
		r := want[i]
		s, err := w.history(ctx, r.st, preds[r.st.ID])
		if err != nil {
			slog.Debug("water_levels: history unavailable", "station", r.st.ID, "err", err)
			return
		}
		mu.Lock()
		out[r.st.ID] = s
		mu.Unlock()
	})
	return out
}

// history samples the last two days of surge at coopsSeriesStep.
//
// Note what this costs upstream and what it does not: the OBSERVATIONS are
// fetched, the PREDICTIONS come from the cached table, so a surge history is one
// request rather than two.
func (w *WaterLevels) history(ctx context.Context, st coopsStation, pred map[string]float64) (map[string]float64, error) {
	if len(pred) == 0 {
		return nil, fmt.Errorf("no prediction table")
	}
	u := coopsQuery(st.ID, "water_level", map[string]string{
		"range": strconv.Itoa(coopsSeriesHours),
	})
	body, err := getBody(ctx, w.client, u, nil)
	if err != nil {
		return nil, err
	}
	var r coopsObsResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(body), err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("upstream: %s", r.Error.Message)
	}

	series := map[string]float64{}
	var lastBucket time.Time
	for _, d := range r.Data {
		at, okTime := coopsParseTime(d.T)
		if !okTime {
			continue
		}
		// Oldest-first here, unlike the NDBC realtime files, so this walks
		// forward and keeps the first sample in each bucket.
		bucket := at.Truncate(coopsSeriesStep)
		if bucket.Equal(lastBucket) {
			continue
		}
		obs, err := strconv.ParseFloat(d.V, 64)
		if err != nil {
			continue
		}
		p, hasPred := coopsPredAt(pred, d.T)
		if !hasPred {
			continue
		}
		lastBucket = bucket
		series[bucket.Format("01-02 15h")] = coopsRound(obs - p)
	}
	return series, nil
}

// --- presentation -----------------------------------------------------------

// coopsSurgeState names the residual.
//
// The thresholds are in metres of departure from prediction, and they are
// deliberately signed: a metre of extra water and a metre of missing water are
// both worth a mark, and they are not the same event. Half a metre of surge is
// already nuisance flooding at high tide in most US harbours; a metre and a half
// is the difference between a wet street and an evacuation.
func coopsSurgeState(s float64) string {
	switch {
	case s >= 1.5:
		return "extreme surge"
	case s >= 1.0:
		return "major surge"
	case s >= 0.5:
		return "moderate surge"
	case s >= 0.25:
		return "minor surge"
	case s <= -0.5:
		return "strong setdown"
	case s <= -0.25:
		return "setdown"
	}
	return "near prediction"
}

// coopsRound trims to millimetres. The gauges resolve about a centimetre, so
// the extra float digits are noise that only makes the tooltip harder to read.
func coopsRound(v float64) float64 {
	return math.Round(v*1000) / 1000
}
