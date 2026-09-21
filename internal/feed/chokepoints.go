package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"
)

// IMF PortWatch — the 28 maritime chokepoints, daily.
//
// WHAT THIS LAYER CLAIMS
// PortWatch (portwatch.imf.org) is the IMF's own AIS-derived monitor of global
// shipping. It tracks 2,065 ports and 28 "chokepoints" — the named straits and
// canals (Suez, Panama, Hormuz, Malacca, Bab el-Mandeb, Bosporus, Gibraltar,
// Dover, ...) through which a disproportionate share of seaborne trade is
// forced to pass. This layer draws those 28, one Point each, carrying BOTH a
// static profile (location, five-year vessel-type baseline, dominant traded
// industries) and the latest DAILY transit-call count and trade-volume
// estimate — the number that answers "how busy is this strait right now",
// which is exactly what a what-if-this-closes scenario needs.
//
// TWO SEPARATE ARCGIS FEATURE SERVICES, NOT ONE
// PortWatch is an ArcGIS Hub site; every dataset it lists is a normal
// ArcGIS Online item whose REST service the /about page never links directly
// — it is filled in client-side by the Hub JS. The reliable way to find it is
// the ArcGIS sharing API's item endpoint, which returns the service `url`
// straight from the item record:
//
//	https://www.arcgis.com/sharing/rest/content/items/<itemId>?f=json
//
// The two items this layer uses:
//
//   - Chokepoints (static): itemId fa9a5800b0ee4855af8b2944ab1e07af ->
//     https://services9.arcgis.com/weJ1QsnbMYJlCHdG/arcgis/rest/services/PortWatch_chokepoints_database/FeatureServer/0
//     28 features. portid, portname, lat, lon, vessel_count_total and a
//     five-way vessel_count_* breakdown (container/dry_bulk/general_cargo/
//     RoRo/tanker) — but these are YEARLY AVERAGES over 2019-2024, not a
//     time series, plus industry_top1/2/3 (dominant traded industries).
//
//   - Daily_Chokepoints_Data: the "Daily Chokepoint Transit Calls and Trade
//     Volume Estimates" dataset. The itemId the task brief supplied
//     (42132aa4e2fc4d41bdaf9a445f688931) 404s — "Item does not exist or is
//     inaccessible" — it has been retired or renamed upstream since that id
//     was recorded. It was relocated by searching the same ArcGIS org
//     (IMF-portwatch_imf_dataviz) for "Daily" feature services:
//
//     https://www.arcgis.com/sharing/rest/search?q=owner:IMF-portwatch_imf_dataviz AND title:"Daily"&f=json
//
// which turns up itemId 3da2b9ca97684916b75c4013f95d18ab, title
// "Daily_Chokepoints_Data", whose item record gives:
//
//	https://services9.arcgis.com/weJ1QsnbMYJlCHdG/arcgis/rest/services/Daily_Chokepoints_Data/FeatureServer/0
//
// One row per chokepoint per day: date, portid, portname, n_container,
// n_dry_bulk, n_general_cargo, n_roro, n_tanker, n_cargo (=sum of those four
// non-tanker categories), n_total (=n_cargo+n_tanker), and the matching
// capacity_* set — TRADE VOLUME IN METRIC TONS, estimated from vessel
// draft/capacity/block-coefficient at time of transit, NOT a dollar figure.
// 78,764 rows as of writing (28 chokepoints x ~2,800 days back to Dec 2018).
//
// Both services are PUBLIC, KEYLESS ArcGIS Online hosted feature layers —
// "access":"public" on the item record, no token in any query used here.
//
// TRAP: THE FIELD NAME FOR RO-RO SHIPS IS NOT CONSISTENT BETWEEN THE TWO
// SERVICES. The static table's field is `vessel_count_RoRo` (capital R,
// capital R — exact case, and Go's json package needs the exact tag if you
// don't want to rely on its case-insensitive fallback). The daily table's
// equivalent is lowercase `n_roro` / `capacity_roro`. Copy-pasting one
// service's casing into the other silently decodes to zero.
//
// TRAP: NO "% OF GLOBAL TRADE" FIELD EXISTS IN EITHER SERVICE. The famous
// figures IMF prose cites elsewhere (Suez ~12%, Hormuz ~20% of seaborne oil)
// are not machine-readable anywhere in this API — share_country_maritime_import
// and share_country_maritime_export are present in the static schema but are
// NULL on every one of the 28 rows, checked directly. Hardcoding the prose
// figures would go stale silently and violate "compute from the live data",
// so this layer omits a pct_of_global_trade prop entirely rather than fake one.
//
// TRAP: THE DAILY DATE FIELD IS esriFieldTypeDateOnly, WHICH IS NOT THE USUAL
// ESRI DATE ENCODING. Ordinary Esri date/timestamp fields serialise as
// Unix-epoch MILLISECONDS in f=json responses — a routine gotcha across every
// ArcGIS source in this package. This field type is the newer, narrower
// "date, no time, no zone" kind and serialises as a plain "YYYY-MM-DD"
// string instead. Treating it like a normal Esri date field (dividing by
// 1000, calling time.Unix) fails immediately; it parses directly with Go
// layout "2006-01-02".
//
// TRAP: THE MOST RECENT 1-8 DAYS OF THE DAILY TABLE ARE SYSTEMATICALLY LOW,
// NOT MISSING — AND SOMETIMES ONE CHOKEPOINT IS MISSING WHILE OTHERS AREN'T.
// Probed live 2026-09-21: the newest date in the table was 2026-09-13 (an
// eight-day lag), and even well-settled dates showed daily counts far below
// what the five-year yearly average implies — Strait of Hormuz averaged
// 2-8 transits/day across several probed dates in August-September 2026,
// against a yearly-average table implying ~89/day. This tracks with AIS
// message processing and vessel-matching lag, not a bug in this layer, and
// it means picking a single "latest date" and querying `where date=X` is
// fragile: a chokepoint whose matching lagged an extra day would silently
// report nothing for that poll. Fetching a LOOKBACK WINDOW and taking, per
// chokepoint, its own most recent row inside that window (see
// chokepointsLatestPerPort) is what makes every point's date genuinely its
// latest available observation rather than a shared date some chokepoints
// hadn't reached yet.
//
// TRAP: exceededTransferLimit / resultOffset PAGING. The task brief warns
// this can appear even at 28 rows; it does not, here — the static query
// returns all 28 features in one page and the ~20-day daily window
// (28 chokepoints x ~20 days =~560 rows) stays comfortably under the
// service's maxRecordCount of 1000. But the daily table itself holds 78,764
// rows and a wider window WOULD paginate, so chokepointsQueryDaily still
// walks resultOffset defensively whenever exceededTransferLimit comes back
// true, rather than assuming a single page forever because it happened to be
// true during this probe.
//
// TRAP: industry_top1/2/3 ARE NULL for four of the 28 chokepoints (Balabac
// Strait, Bering Strait, Mindoro Strait, Kerch Strait, checked directly) —
// genuinely unpublished for those, not a parse failure. Handled with pointer
// fields and a filter, not a placeholder string.
const (
	chokepointsStaticURL = "https://services9.arcgis.com/weJ1QsnbMYJlCHdG/arcgis/rest/services/PortWatch_chokepoints_database/FeatureServer/0/query"
	chokepointsDailyURL  = "https://services9.arcgis.com/weJ1QsnbMYJlCHdG/arcgis/rest/services/Daily_Chokepoints_Data/FeatureServer/0/query"

	// The static table is a five-year rolling average, re-baselined rarely —
	// same order of staleness tolerance as the CO-OPS station list next door.
	chokepointsStaticCache = "chokepoints_static.json"
	chokepointsStaticTTL   = 7 * 24 * time.Hour

	// Daily cache TTL sits well under Interval() so a restart mid-cycle still
	// serves a fresh copy instead of an immediate re-download — same reasoning
	// as satnogs.go's 3h cache against a 6h interval.
	chokepointsDailyCache = "chokepoints_daily.json"
	chokepointsDailyTTL   = 3 * time.Hour

	// How far back to look for each chokepoint's own latest row. 20 days gives
	// more than double the worst publication lag observed (8 days) without
	// risking the transfer limit (28 x 20 =~560 rows, against a 1000-row page).
	chokepointsLookbackDays = 20

	// The service's own maxRecordCount, used to walk resultOffset if a query
	// ever does exceed one page.
	chokepointsPageSize = 1000
)

type Chokepoints struct {
	client *http.Client
}

func NewChokepoints() *Chokepoints {
	return &Chokepoints{client: NewClient(chokepointsTimeout)}
}

func (c *Chokepoints) Name() string { return "chokepoints" }

// Interval: PortWatch republishes the daily table on an upstream cadence of
// roughly once a day (see the lag trap above). Polling a few times a day is
// plenty; six hours matches the brief and this package's usual cadence for
// "daily-updated upstream" sources.
func (c *Chokepoints) Interval() time.Duration { return 6 * time.Hour }

// Timeout: two small, sequential ArcGIS queries — the 28-row static table
// (cached a week) and a ~560-row daily window (cached three hours). Both are
// measured well under 5 s; 60 s leaves generous margin for a cold cache pull
// of both in the same poll.
func (c *Chokepoints) Timeout() time.Duration { return chokepointsTimeout }

const chokepointsTimeout = 60 * time.Second

// --- static: locations + five-year baseline ---------------------------------

type ckStaticAttrs struct {
	PortID   string  `json:"portid"`
	PortName string  `json:"portname"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`

	// Yearly averages, 2019-2024 — a baseline, not a current reading.
	VesselCountTotal        *int `json:"vessel_count_total"`
	VesselCountContainer    *int `json:"vessel_count_container"`
	VesselCountDryBulk      *int `json:"vessel_count_dry_bulk"`
	VesselCountGeneralCargo *int `json:"vessel_count_general_cargo"`
	VesselCountRoRo         *int `json:"vessel_count_RoRo"` // exact case — see trap above
	VesselCountTanker       *int `json:"vessel_count_tanker"`

	// Null for four of the 28 chokepoints — see trap above.
	IndustryTop1 *string `json:"industry_top1"`
	IndustryTop2 *string `json:"industry_top2"`
	IndustryTop3 *string `json:"industry_top3"`
}

type ckStaticFeature struct {
	Attributes ckStaticAttrs `json:"attributes"`
}

type ckStaticResp struct {
	Features              []ckStaticFeature `json:"features"`
	ExceededTransferLimit bool              `json:"exceededTransferLimit"`
}

// fetchStatic returns the 28 chokepoint profiles, cached for a week.
//
// Following the same idiom satnogs.go documents as "cache the parsed reduced
// slice": the download closure unwraps the Esri {features:[{attributes:{}}]}
// envelope and geometry this layer never reads, and hands cachedJSON back
// only the []ckStaticAttrs slice to store and later re-decode directly.
func (c *Chokepoints) fetchStatic(ctx context.Context) ([]ckStaticAttrs, error) {
	var out []ckStaticAttrs
	err := cachedJSON("chokepoints", chokepointsStaticCache, chokepointsStaticTTL, func() ([]byte, error) {
		q := url.Values{}
		q.Set("where", "1=1")
		q.Set("outFields", "*")
		q.Set("returnGeometry", "false") // lat/lon already live in the attributes
		q.Set("f", "json")
		body, err := getBody(ctx, c.client, chokepointsStaticURL+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var r ckStaticResp
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, fmt.Errorf("decode static: %w", err)
		}
		if r.ExceededTransferLimit {
			// Not expected at 28 rows (see trap above) — if it ever fires, the
			// static query needs the same resultOffset walk the daily one has.
			slog.Warn("chokepoints: static query exceeded transfer limit at an unexpectedly small row count",
				"got", len(r.Features))
		}
		if len(r.Features) < 20 {
			// A guard, not the real count check: fewer than 20 of the known 28
			// chokepoints means the query or schema broke, and caching that
			// would serve a half-empty layer for a week. Let cachedJSON fall
			// back to whatever good copy is already on disk instead.
			return nil, fmt.Errorf("only %d chokepoints returned, expected 28", len(r.Features))
		}
		attrs := make([]ckStaticAttrs, len(r.Features))
		for i, f := range r.Features {
			attrs[i] = f.Attributes
		}
		return json.Marshal(attrs)
	}, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// --- daily: transit calls + trade volume -------------------------------------

type ckDailyAttrs struct {
	Date     string `json:"date"` // "YYYY-MM-DD" — esriFieldTypeDateOnly, see trap above
	PortID   string `json:"portid"`
	PortName string `json:"portname"`

	NContainer    int `json:"n_container"`
	NDryBulk      int `json:"n_dry_bulk"`
	NGeneralCargo int `json:"n_general_cargo"`
	NRoro         int `json:"n_roro"` // lowercase here, unlike the static table
	NTanker       int `json:"n_tanker"`
	NTotal        int `json:"n_total"`

	// Metric tons of estimated cargo, NOT a dollar figure — see trap above.
	Capacity int `json:"capacity"`
}

type ckDailyFeature struct {
	Attributes ckDailyAttrs `json:"attributes"`
}

type ckDailyResp struct {
	Features              []ckDailyFeature `json:"features"`
	ExceededTransferLimit bool             `json:"exceededTransferLimit"`
}

// queryDailyWindow pulls every row from sinceDate to now, walking resultOffset
// if the service ever says there is more than one page — see the paging trap
// above for why this is defensive rather than exercised in practice today.
func chokepointsQueryDaily(ctx context.Context, client *http.Client, sinceDate string) ([]ckDailyAttrs, error) {
	var all []ckDailyAttrs
	offset := 0
	for {
		q := url.Values{}
		q.Set("where", fmt.Sprintf("date >= DATE '%s'", sinceDate))
		q.Set("outFields", "date,portid,portname,n_container,n_dry_bulk,n_general_cargo,n_roro,n_tanker,n_total,capacity")
		q.Set("orderByFields", "portid,date")
		q.Set("resultOffset", strconv.Itoa(offset))
		q.Set("resultRecordCount", strconv.Itoa(chokepointsPageSize))
		q.Set("f", "json")

		body, err := getBody(ctx, client, chokepointsDailyURL+"?"+q.Encode(), nil)
		if err != nil {
			return nil, fmt.Errorf("page at offset %d: %w", offset, err)
		}
		var r ckDailyResp
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, fmt.Errorf("decode page at offset %d: %w", offset, err)
		}
		for _, f := range r.Features {
			all = append(all, f.Attributes)
		}
		if !r.ExceededTransferLimit || len(r.Features) == 0 {
			break
		}
		offset += len(r.Features)
	}
	return all, nil
}

// fetchDaily returns every daily row inside the lookback window, cached for
// three hours.
func (c *Chokepoints) fetchDaily(ctx context.Context) ([]ckDailyAttrs, error) {
	var out []ckDailyAttrs
	err := cachedJSON("chokepoints", chokepointsDailyCache, chokepointsDailyTTL, func() ([]byte, error) {
		since := time.Now().UTC().AddDate(0, 0, -chokepointsLookbackDays).Format("2006-01-02")
		rows, err := chokepointsQueryDaily(ctx, c.client, since)
		if err != nil {
			return nil, err
		}
		// Guard against caching a badly truncated window: distinct portids
		// seen should approach 28, not a handful. See the same-shaped guard
		// in water_levels' fetchPredictions for why this beats caching a
		// half-populated table for the whole TTL.
		seen := map[string]bool{}
		for _, r := range rows {
			seen[r.PortID] = true
		}
		if len(seen) < 20 {
			return nil, fmt.Errorf("only %d/28 chokepoints have any row in the last %d days",
				len(seen), chokepointsLookbackDays)
		}
		return json.Marshal(rows)
	}, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// chokepointsLatestPerPort reduces a lookback window to one row per
// chokepoint — its own most recent date, independent of what every other
// chokepoint's most recent date happens to be. String comparison is
// sufficient because the date field is always "YYYY-MM-DD": ISO ordering is
// lexicographic ordering.
func chokepointsLatestPerPort(rows []ckDailyAttrs) map[string]ckDailyAttrs {
	latest := map[string]ckDailyAttrs{}
	for _, r := range rows {
		if cur, ok := latest[r.PortID]; !ok || r.Date > cur.Date {
			latest[r.PortID] = r
		}
	}
	return latest
}

// --- traffic banding ----------------------------------------------------------

// chokepointsBands ranks chokepoints by their latest daily vessel count
// (n_total, not trade volume — capacity swings hard with cargo mix, e.g. a
// tanker-heavy strait dwarfs a container-heavy one in tonnage without
// carrying more ships, and "vessels_daily" is the prop this bands) and
// assigns quartiles computed from THIS poll's live data, never a fixed cutoff.
func chokepointsBands(latest map[string]ckDailyAttrs) map[string]string {
	type ranked struct {
		portID string
		total  int
	}
	rr := make([]ranked, 0, len(latest))
	for pid, d := range latest {
		rr = append(rr, ranked{pid, d.NTotal})
	}
	sort.Slice(rr, func(i, j int) bool { return rr[i].total > rr[j].total })

	n := len(rr)
	band := make(map[string]string, n)
	q1, q2, q3 := n/4, n/2, (3*n)/4
	for i, r := range rr {
		switch {
		case i < q1:
			band[r.portID] = "critical"
		case i < q2:
			band[r.portID] = "high"
		case i < q3:
			band[r.portID] = "moderate"
		default:
			band[r.portID] = "low"
		}
	}
	return band
}

// --- fetch --------------------------------------------------------------------

func (c *Chokepoints) Fetch(ctx context.Context) ([]Point, error) {
	static, err := c.fetchStatic(ctx)
	if err != nil {
		return nil, fmt.Errorf("chokepoints: static: %w", err)
	}
	daily, err := c.fetchDaily(ctx)
	if err != nil {
		return nil, fmt.Errorf("chokepoints: daily: %w", err)
	}

	latest := chokepointsLatestPerPort(daily)
	band := chokepointsBands(latest)

	points := make([]Point, 0, len(static))
	var missing []string
	for _, s := range static {
		props := map[string]any{
			"chokepoint_name": s.PortName,
			"precision":       "chokepoint centroid, IMF PortWatch",
			"source":          "IMF PortWatch, AIS-derived",
		}
		if s.VesselCountTotal != nil {
			// The five-year (2019-2024) yearly-average baseline — context for
			// judging whether today's count is normal or an anomaly.
			props["yearly_avg_vessels_total"] = *s.VesselCountTotal
		}
		if ind := chokepointsIndustries(s); ind != "" {
			props["top_industries"] = ind
		}

		d, ok := latest[s.PortID]
		at := time.Now().UTC()
		label := s.PortName
		if ok {
			props["vessels_daily"] = d.NTotal
			props["trade_volume_daily_tonnes"] = d.Capacity // exact upstream field: "capacity", metric tons — no dollar figure exists
			props["vessel_types"] = map[string]int{
				"container":     d.NContainer,
				"dry_bulk":      d.NDryBulk,
				"general_cargo": d.NGeneralCargo,
				"roro":          d.NRoro,
				"tanker":        d.NTanker,
			}
			props["date"] = d.Date
			props["traffic_band"] = band[s.PortID]
			if t, perr := time.Parse("2006-01-02", d.Date); perr == nil {
				at = t
			}
			label = fmt.Sprintf("%s — %d vessels/day", s.PortName, d.NTotal)
		} else {
			// No row anywhere in the lookback window. Rare (see trap above)
			// but real — band conservatively rather than omitting the
			// categoryProp the client renders on.
			missing = append(missing, s.PortName)
			props["traffic_band"] = "low"
		}

		points = append(points, Point{
			ID:    "portwatch-" + s.PortID,
			Lat:   s.Lat,
			Lon:   s.Lon,
			Label: label,
			Time:  at,
			Props: props,
		})
	}
	if len(missing) > 0 {
		slog.Warn("chokepoints: no daily transit row in the lookback window",
			"chokepoints", missing, "lookback_days", chokepointsLookbackDays)
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("chokepoints: 0 points from %d static chokepoints", len(static))
	}
	return points, nil
}

// chokepointsIndustries joins the non-null industry_top1/2/3 fields. Four of
// the 28 chokepoints carry none at all — see the trap above — and this
// returns "" for those rather than a placeholder.
func chokepointsIndustries(s ckStaticAttrs) string {
	var out []string
	for _, p := range []*string{s.IndustryTop1, s.IndustryTop2, s.IndustryTop3} {
		if p != nil && *p != "" {
			out = append(out, *p)
		}
	}
	if len(out) == 0 {
		return ""
	}
	joined := out[0]
	for _, s := range out[1:] {
		joined += ", " + s
	}
	return joined
}
