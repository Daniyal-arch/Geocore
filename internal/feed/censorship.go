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
	"time"
)

// OONI — where the internet is being CENSORED, as measured from inside.
//
// WHY THIS IS NOT THE OUTAGE LAYER AGAIN
// Cloudflare Radar next door answers "is the network up". This answers "is the
// network refusing". They are different facts with different causes: an outage
// is a cut cable, a dead grid or a government pulling the plug, and it is
// visible to anyone watching traffic volume from outside. Censorship is the
// network working perfectly and declining to carry particular things — a
// blockpage where a news site should be, a messaging app whose servers cannot
// be reached from this country and only from this country. Nothing outside the
// country can see that. OONI can, because OONI Probe runs on volunteers'
// machines INSIDE it and reports what they got back.
//
// THE ENDPOINT CHOICE: /aggregation, NOT /measurements
//
// Both were probed live. /api/v1/measurements returns individual measurements —
// one JSON object per URL tested per probe — and there are roughly fourteen
// MILLION of them in a week. Paging that to count how much of it is blocked
// would be thousands of requests to a nonprofit's API to recompute a number
// their database already knows, and the result would still be one mark per
// measurement, which is not a globe, it is a fog.
//
// /api/v1/aggregation does the counting server-side and answers in one request:
//
//	axis_x=probe_cc&axis_y=test_name   163 countries x 23 tests, 300 KB, ~4 s
//
// That single response carries BOTH things this layer needs, which is why there
// is no second counting call: summing its rows per country reproduces the
// one-dimensional axis_x=probe_cc totals EXACTLY — verified field by field
// across all 163 countries — so the breakdown is free.
//
// TRAP, and the reason axis_y=category_code is not used despite being the more
// evocative cut ("news", "human rights", "LGBT"): its rows do NOT sum to the
// per-country totals. Russia came to 87,141 confirmed by category against
// 65,347 by country for the same window — a URL belonging to more than one
// category is counted more than once. It also costs 12 s of query time against
// 2.7 s. A breakdown that contradicts its own total is worse than no breakdown.
//
// CONFIRMED, NOT ANOMALY
// OONI grades a measurement three ways. `failure` means the test itself broke.
// `anomaly` means it looked odd — a DNS answer that disagrees with the control,
// a TCP connection that died — which happens constantly for innocent reasons:
// captive portals, CDN geography, a site that was simply down. `confirmed`
// means OONI matched a known BLOCKPAGE FINGERPRINT: a box on the path served a
// page that says, in so many words, that this is blocked. That is not an
// inference, it is a confession, and it is what this layer counts.
const ooniAggregationURL = "https://api.ooni.io/api/v1/aggregation"

const (
	// A week. Twenty-four hours was tried first and is the wrong window: it
	// found 33 countries against 53 for the same planet, and the twenty that
	// vanished had not stopped censoring — nobody had run a probe there that
	// day. OONI's coverage is volunteers, so it is bursty by country, and a
	// one-day window mostly measures where the volunteers were. Seven days is
	// the shortest window whose answer is about censorship rather than about
	// probe scheduling.
	ooniWindow = 7 * 24 * time.Hour
	ooniDay    = "2006-01-02"

	// Below this a country's confirmed count is one or two odd blockpage
	// matches, not a finding. Five in a week is a floor, not a judgement: the
	// rate per 1,000 measurements is carried in the props so a reader can see
	// the difference between Iran's 277 and the United States' 0.04.
	censorshipMinConfirmed = 5

	// App reachability, from the anomaly rate of the per-app tests. Three
	// numbers, deliberately separated:
	//   Report — list the app on a country that is already on the globe.
	//   Alone  — put a country on the globe on this evidence by itself.
	//   MinN   — measurements below which a percentage means nothing.
	censorshipAppReport = 0.70
	censorshipAppAlone  = 0.90
	censorshipAppMinN   = 50

	// A test whose anomaly rate is this high WORLDWIDE is broken, not
	// evidence. See censorshipApps.
	censorshipDeadTest = 0.40

	censorshipCacheFile = "ooni-censorship.json"
	// Shorter than the poll interval, so an ordinary hourly poll still
	// refreshes, but a burst of restarts during development does not re-run a
	// multi-second ClickHouse scan against a nonprofit's database every time.
	censorshipCacheTTL = 45 * time.Minute
)

// THE APP TESTS, and the ones deliberately left out.
//
// A country blocking Telegram or Signal does it by dropping the app's
// endpoints, and no blockpage is served — so `confirmed` is structurally zero
// for every one of these tests, worldwide. The only signal available is the
// anomaly rate, used here in the one form where it is trustworthy: not "an
// anomaly happened" but "nearly every probe in this country failed to reach
// this app, while the rest of the world reaches it fine".
//
// TRAP, hit hard on the first draft: openvpn and torsf are NOT in this map,
// and the exclusion is measured rather than opinionated. The openvpn test is
// 100.0% anomalous WORLDWIDE (3,747 measurements, every single one an anomaly)
// and torsf is 70.7% — those tests are broken or their targets are dead, not
// censored. Including them put "OpenVPN blocked" on the United States,
// Germany, France, Norway and New Zealand, and "Tor blocked" on the United
// States, France, Canada and Belgium, because 100% of nothing is still 100%.
// The tests kept here have world baselines of 11-17%, so a country at 90% is
// genuinely exceptional.
//
// censorshipDeadTest is the live guard against the same thing happening to a
// test still on this list: anything above 40% worldwide removes itself from
// the layer and says so in the log.
var censorshipApps = map[string]string{
	"telegram":           "Telegram",
	"signal":             "Signal",
	"whatsapp":           "WhatsApp",
	"facebook_messenger": "Facebook Messenger",
	"tor":                "Tor",
	"psiphon":            "Psiphon",
}

type Censorship struct {
	client *http.Client
	geo    *geocoder
}

func NewCensorship() *Censorship {
	return &Censorship{
		// The aggregation query is a scan over ~14 M rows and has been measured
		// between 2.7 s and 15 s depending on the axes and how loaded OONI is.
		client: NewClient(90 * time.Second),
		// SHARED. radar, ransomware, unhcr and who all resolve countries
		// through this same table — see newGeocoder's comment on why one
		// instance per file is not an optimisation but a correctness fix.
		geo: newGeocoder("radar-countries.json"),
	}
}

func (c *Censorship) Name() string { return "censorship" }

// Hourly. The corpus behind it grows continuously, but a SEVEN-DAY aggregate
// does not visibly move in an hour — a day of new measurements shifts the
// total by a seventh at most, and usually far less. Against that, each poll
// costs OONI a multi-second scan over fourteen million rows, and they are a
// nonprofit. Hourly is the rate at which the number could have changed enough
// to be worth asking for, and it matches the other country-level layers.
//
// It buys one more thing: a second pass at geocoding whatever a network blip
// left unplaced, within the hour rather than tomorrow.
func (c *Censorship) Interval() time.Duration { return 1 * time.Hour }

// A cold geocoder is the slow case, not the API. Forty-odd countries at
// Nominatim's process-wide 1.1 s gap is three quarters of a minute on a truly
// empty table; the shared country table usually has most of them already.
func (c *Censorship) Timeout() time.Duration { return 6 * time.Minute }

// ooniRow is one aggregation bucket. The same struct reads both queries: the
// axes that were not asked for simply stay empty.
type ooniRow struct {
	CC        string `json:"probe_cc"`
	Test      string `json:"test_name"`
	Day       string `json:"measurement_start_day"`
	Confirmed int    `json:"confirmed_count"`
	Anomaly   int    `json:"anomaly_count"`
	Failure   int    `json:"failure_count"`
	OK        int    `json:"ok_count"`
	Total     int    `json:"measurement_count"`
}

// censorApp is one app that most probes in a country could not reach.
type censorApp struct {
	Name string  `json:"name"`
	Rate float64 `json:"rate"`
	N    int     `json:"n"`
}

type censorRecord struct {
	CC        string             `json:"cc"`
	Confirmed int                `json:"confirmed"`
	Anomaly   int                `json:"anomaly"`
	Total     int                `json:"total"`
	Apps      []censorApp        `json:"apps,omitempty"`
	Series    map[string]float64 `json:"series,omitempty"`
}

// censorSnapshot is what goes on disk: the records AND the window they describe,
// because a cached copy that cannot say which week it counted is a lie waiting
// to happen.
type censorSnapshot struct {
	Since     string         `json:"since"`
	Until     string         `json:"until"`
	FetchedAt time.Time      `json:"fetched_at"`
	Countries []censorRecord `json:"countries"`
}

func (c *Censorship) Fetch(ctx context.Context) ([]Point, error) {
	var snap censorSnapshot
	if err := cachedJSON("censorship", censorshipCacheFile, censorshipCacheTTL, func() ([]byte, error) {
		s, err := c.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(s)
	}, &snap); err != nil {
		return nil, fmt.Errorf("censorship: %w", err)
	}

	points := make([]Point, 0, len(snap.Countries))
	for _, r := range snap.Countries {
		name := countryNameOf(r.CC)

		// WHERE THE MARK GOES, AND WHY THAT IS ALLOWED.
		// OONI knows probe_cc and nothing finer — a measurement is attributed
		// to a country, never to a place. A country centroid is therefore the
		// only honest position, and it is honest only because the point says
		// so: precision "country", the same word radar, ransomware, who and
		// unhcr use for the same situation. Nothing here invents a coordinate.
		//
		// Resolved LAZILY through the shared table: lookup first, and only a
		// country never seen by any of those four sources costs a Nominatim
		// request. A recorded miss stays a miss for a week, which is what stops
		// a poll queueing forty requests behind a 1.1 s process-wide gap.
		id := "country:" + r.CC
		loc, ok := c.geo.lookup(id)
		if !ok {
			loc, ok = c.geo.resolve(ctx, id, name, strings.ToLower(r.CC))
		}
		if !ok {
			slog.Warn("censorship: country could not be placed", "cc", r.CC, "name", name)
			continue
		}

		apps := make([]string, 0, len(r.Apps))
		names := make([]string, 0, len(r.Apps))
		for _, a := range r.Apps {
			apps = append(apps, fmt.Sprintf("%s %.0f%%", a.Name, a.Rate*100))
			names = append(names, a.Name)
		}

		kind := "confirmed blocking"
		label := fmt.Sprintf("%s — %s confirmed blocks this week",
			name, humanCount(int64(r.Confirmed)))
		if r.Confirmed < censorshipMinConfirmed {
			// Here on app evidence alone. The label must not claim a confirmed
			// count it does not have.
			kind = "apps unreachable"
			label = fmt.Sprintf("%s — %s unreachable", name, strings.Join(names, ", "))
		}

		props := map[string]any{
			"country":          name,
			"country_code":     r.CC,
			"kind":             kind,
			"confirmed_7d":     r.Confirmed,
			"anomalies_7d":     r.Anomaly,
			"measurements_7d":  r.Total,
			"confirmed_per_1k": per1k(r.Confirmed, r.Total),
			"window":           snap.Since + " to " + snap.Until,
			"precision":        "country",
			"link":             "https://explorer.ooni.org/country/" + r.CC,
		}
		// Which of OONI's three grades this mark rests on, said plainly,
		// because "blocked" means two different things in this data — and said
		// only where it is true. Stamping the confirmed basis on a mark whose
		// confirmed count is zero is exactly the overclaim this layer exists
		// to avoid.
		if r.Confirmed > 0 {
			props["basis"] = "confirmed — OONI matched a known blockpage fingerprint, " +
				"not a heuristic anomaly"
		}
		if len(apps) > 0 {
			props["apps_unreachable"] = strings.Join(apps, ", ")
			props["apps_basis"] = "share of probes that could not reach the app — an " +
				"anomaly, not confirmed blocking; these tests meet no blockpage to confirm"
		}
		if len(r.Series) > 0 {
			props["series"] = r.Series
			props["series_unit"] = "confirmed blocks per day"
		}

		points = append(points, Point{
			ID:    "ooni-" + r.CC,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: label,
			Time:  snap.FetchedAt,
			Props: props,
		})
	}
	c.geo.save()

	if len(points) == 0 && len(snap.Countries) > 0 {
		return nil, fmt.Errorf("censorship: %d countries, none placeable", len(snap.Countries))
	}
	return points, nil
}

// per1k is the confirmed rate, which is the number that makes countries
// comparable. Iran's 56,543 confirmed and the United States' 81 are four
// orders of magnitude apart and say almost nothing on their own; 277 per 1,000
// measurements against 0.04 says everything.
func per1k(confirmed, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(int(1000*float64(confirmed)/float64(total)*100+0.5)) / 100
}

// collect runs the two aggregation queries and reduces them to one record per
// country worth a mark.
func (c *Censorship) collect(ctx context.Context) (*censorSnapshot, error) {
	now := time.Now().UTC()
	snap := &censorSnapshot{
		Since: now.Add(-ooniWindow).Format(ooniDay),
		// TRAP: `until` is EXCLUSIVE and refuses a time component outright —
		// "2026-09-17T12:00:00" is HTTP 422, "Datetimes provided to dates
		// should have zero time". The window can only be whole UTC days, so
		// including today means asking for tomorrow. That also catches the
		// measurements from probes with wrong clocks, which OONI stamps in the
		// future and flags in its own scores as "Measurement start time from
		// the future".
		Until:     now.AddDate(0, 0, 1).Format(ooniDay),
		FetchedAt: now,
	}
	today := now.Format(ooniDay)

	rows, err := c.aggregate(ctx, snap.Since, snap.Until, "probe_cc", "test_name")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("aggregation returned no buckets")
	}

	// THE WORLD BASELINE, computed from the same response so it costs nothing
	// and cannot go stale. A test that fails everywhere is measuring itself.
	worldAnom, worldTotal := map[string]int{}, map[string]int{}
	for _, r := range rows {
		if _, ok := censorshipApps[r.Test]; ok {
			worldAnom[r.Test] += r.Anomaly
			worldTotal[r.Test] += r.Total
		}
	}
	dead := map[string]bool{}
	for test, total := range worldTotal {
		if total == 0 {
			continue
		}
		if base := float64(worldAnom[test]) / float64(total); base >= censorshipDeadTest {
			dead[test] = true
			slog.Warn("censorship: app test is anomalous worldwide, ignoring it",
				"test", test, "world_rate", fmt.Sprintf("%.0f%%", base*100), "n", total)
		}
	}

	byCC := map[string]*censorRecord{}
	for _, row := range rows {
		if len(row.CC) != 2 {
			continue // OONI has been clean here, but a non-country code has nowhere to go
		}
		rec := byCC[row.CC]
		if rec == nil {
			rec = &censorRecord{CC: row.CC}
			byCC[row.CC] = rec
		}
		rec.Confirmed += row.Confirmed
		rec.Anomaly += row.Anomaly
		rec.Total += row.Total

		name, isApp := censorshipApps[row.Test]
		if !isApp || dead[row.Test] || row.Total < censorshipAppMinN {
			continue
		}
		if rate := float64(row.Anomaly) / float64(row.Total); rate >= censorshipAppReport {
			rec.Apps = append(rec.Apps, censorApp{
				Name: name,
				Rate: float64(int(rate*1000+0.5)) / 1000,
				N:    row.Total,
			})
		}
	}

	// The daily series is enrichment, not the layer. If it fails the marks are
	// still true — degrade and say so, the way radar does with its anomalies.
	if days, derr := c.aggregate(ctx, snap.Since, snap.Until, "measurement_start_day", "probe_cc"); derr != nil {
		slog.Warn("censorship: daily series unavailable", "err", derr)
	} else {
		for _, row := range days {
			rec := byCC[row.CC]
			day := row.Day
			if len(day) > len(ooniDay) {
				day = day[:len(ooniDay)]
			}
			// TRAP: TODAY IS A PARTIAL DAY. The window runs to the moment of
			// the request, so the last bucket holds however many hours have
			// elapsed — Iran read 7,004 for yesterday and 3,015 for today at
			// the time of writing. Drawn in a sparkline that is a collapse in
			// censorship that did not happen, so the current day is left out
			// of the SERIES while still counting towards the totals.
			if rec == nil || len(day) != len(ooniDay) || day >= today {
				continue
			}
			if rec.Series == nil {
				rec.Series = map[string]float64{}
			}
			rec.Series[day] = float64(row.Confirmed)
		}
	}

	ccs := make([]string, 0, len(byCC))
	for cc := range byCC {
		ccs = append(ccs, cc)
	}
	sort.Strings(ccs)

	out := make([]censorRecord, 0, 64)
	for _, cc := range ccs {
		rec := byCC[cc]
		sort.Slice(rec.Apps, func(i, j int) bool {
			return rec.Apps[i].Rate > rec.Apps[j].Rate ||
				rec.Apps[i].Rate == rec.Apps[j].Rate && rec.Apps[i].Name < rec.Apps[j].Name
		})
		if !censorshipWorthMarking(rec) {
			continue
		}
		// A flat row of zeroes is not a sparkline. A country here on app
		// evidence has no confirmed blocks to plot.
		if rec.Confirmed == 0 {
			rec.Series = nil
		}
		out = append(out, *rec)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no countries above the threshold in %d measured", len(byCC))
	}
	snap.Countries = out
	return snap, nil
}

// censorshipWorthMarking decides whether a country belongs on the globe.
//
// Confirmed blocking is the primary test. The second clause exists because
// without it the map is wrong in a specific, checkable way: Pakistan, Belarus
// and Azerbaijan have ZERO confirmed blocks in a typical week and block
// Signal, Telegram and Tor at 95-100%. They block by dropping packets rather
// than by serving a blockpage, so there is nothing for OONI to confirm — and a
// censorship layer that omits Pakistan because its censorship is too quiet has
// misunderstood its own subject.
//
// The bar for that second route is deliberately higher than the bar for merely
// listing an app on a country already shown: near-total unreachability of a
// well-measured app, or nothing.
func censorshipWorthMarking(r *censorRecord) bool {
	if r.Confirmed >= censorshipMinConfirmed {
		return true
	}
	for _, a := range r.Apps {
		if a.Rate >= censorshipAppAlone && a.N >= censorshipAppMinN {
			return true
		}
	}
	return false
}

// aggregate runs one aggregation query. axisY may be empty for a single axis.
func (c *Censorship) aggregate(ctx context.Context, since, until, axisX, axisY string) ([]ooniRow, error) {
	q := url.Values{}
	q.Set("since", since)
	q.Set("until", until)
	q.Set("axis_x", axisX)
	if axisY != "" {
		q.Set("axis_y", axisY)
	}
	b, err := getBody(ctx, c.client, ooniAggregationURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("%s/%s: %w", axisX, axisY, err)
	}
	var out struct {
		Result []ooniRow `json:"result"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s/%s: decode %d bytes: %w", axisX, axisY, len(b), err)
	}
	return out.Result, nil
}
