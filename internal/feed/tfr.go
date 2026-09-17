package feed

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FAA Temporary Flight Restrictions — where the United States has closed its
// own airspace, and why.
//
// WHY THIS LAYER IS WORTH HAVING
// Almost every other layer here reports something that happened. A TFR is the
// rarer thing: a government saying in advance that nobody may fly over a
// particular patch of ground between two particular instants, and filing the
// polygon to prove it. That makes it a leading indicator rather than a
// trailing one.
//
// The VIP restriction is the highest-signal kind and is why this source earns
// its place. 14 CFR 91.141 closes a 30 NM ring around the President wherever
// he happens to be, and the FAA has to publish it before the movement, by
// name, with the dates. A 30 NM ring appearing over a town in Maryland is a
// head-of-state movement announced in public data hours ahead of the press
// pool. The other types are useful in their own right — 91.137 hazard areas
// are where firefighting aircraft are working, which is a live wildfire
// operation; 91.143 is a rocket launch corridor; 99.7 is standing security
// airspace over places the government considers worth protecting.
//
// Keyless, US and US territories only, and the layer says so.
//
// ---------------------------------------------------------------------------
// THE HARD PART: THE LIST HAS NO COORDINATES IN IT
//
// exportTfrList is 24 KB of this, and nothing more:
//
//	{"notam_id":"6/3671","type":"HAZARDS","facility":"ZOA","state":"CA",
//	 "description":"11NM NE TRUCKEE, CA, Thursday, September 17, 2026 ...",
//	 "creation_date":"09/17/2026"}
//
// A state code and a prose description. The obvious thing to do — drop a mark
// on California — is the one thing this codebase does not do, because a pin at
// a state centroid labelled "temporary flight restriction" is not a smaller
// truth than the real polygon, it is a different claim entirely, and a false
// one. There is no TFR at the centroid of California.
//
// So the coordinates have to come from somewhere real. They do:
//
//	https://tfr.faa.gov/download/detail_6_3671.xml
//
// is the per-NOTAM XML the FAA's own map viewer draws from, and it carries the
// actual filed boundary — every vertex, in decimal degrees. All 109 TFRs open
// on the day this was written returned 200 there. (The documented-looking
// /save_pages/detail_<id>.xml path, which is what the old TFR site used and
// what most write-ups still cite, is a 404 on every id tried. /download/ is
// the live one.)
//
// So every point on this layer is placed by one of exactly three rules, and
// says which on the point:
//
//   - 97 of 109: the centre of the FAA's own published outline. Real geometry.
//   - 1 of 109: no geometry filed, but a named city — geocoded through the
//     shared geocoder and marked approximate.
//   - 11 of 109: no geometry and no place. These are the nationwide security
//     NOTAMs ("txtNameUSState: UNITED STATES") that restrict drone flight over
//     a long list of sites across the whole country. There is no honest single
//     point for them, so they are SKIPPED rather than placed anywhere.
//
// ---------------------------------------------------------------------------
// TRAPS, EVERY ONE OF THEM MEASURED AGAINST THE LIVE FEED
//
//  1. THE DOCUMENT IS FULL OF COORDINATES THAT ARE NOT THE TFR. Under
//     aseShapes/Abd/Avx/Frd sit VorUid, DmeUid, TcnUid and DpnUid, each with
//     its own geoLat/geoLong: those are the NAVAIDS the boundary was defined
//     relative to ("36 degrees off the JFK VOR at 5.2 NM"), and they are
//     632 of the ~5,000 geoLat elements in the corpus. A VOR sits wherever the
//     FAA built it, which can be twenty miles from the restriction. Reading
//     "every geoLat in the file" — the natural first implementation — mixes
//     radio beacons into the polygon and drags the centre off the target. The
//     vertex list is read ONLY from abdMergedArea/Avx, which is the merged
//     outer boundary the FAA itself renders.
//
//  2. codeTimeZone IS NOT THE ZONE OF THE TIMESTAMPS. dateEffective and
//     dateExpire are naive ISO strings with no offset, and the NOTAM carries a
//     codeTimeZone of EDT, CDT, PDT, AKDT, PST or "Guam". It is extremely
//     natural to read that as "these times are in that zone". It is wrong.
//     Checked against the NOTAM's own text: 6/1502 has codeTimeZone CDT and
//     dateEffective 2026-09-11T19:00:00, and its text reads "EFFECTIVE
//     2609111900 UTC (1400 LOCAL 09/11/26)". The XML timestamps are ALREADY
//     UTC; codeTimeZone describes the zone the published local times are
//     quoted in. Honouring it would have shifted a third of this layer by four
//     to ten hours, silently, in the direction that makes an expired
//     restriction look current.
//
//     That is also why the date range is taken from the XML and not parsed out
//     of the list's description prose. The prose is parseable, but it carries
//     no times and is explicitly labelled "Local" for some entries and "UTC"
//     for others, so reconstructing an instant from it means guessing a zone.
//     The XML answers exactly, so there is nothing to be robust about.
//
//  3. ONE RESTRICTION CAN BE SEVERAL NOTAMS. The Camp David VIP TFR appears as
//     6/3659, 6/3660 and 6/3665 — one per ARTCC that has to enforce it — with
//     byte-identical geometry. They are published as three points because they
//     are three NOTAMs; collapsing them would mean inventing a rule for which
//     one is "the" NOTAM, and the ARTCC is on the point so the duplication
//     reads as what it is.
//
//  4. ONE NOTAM CAN BE SEVERAL AREAS, AND THEY ARE USUALLY CONCENTRIC. A VIP
//     TFR is an inner 10 NM core inside an outer 30 NM ring; 12 of 109 NOTAMs
//     have between 2 and 5 areas. The point is placed on the LARGEST area,
//     because the outer ring is the extent of the restriction and the inner
//     ring is a rule about it. Every area is still drawn, as a route.
//
//  5. THE LIST IS CHEAP AND THE DETAILS ARE NOT. 109 detail documents is
//     ~3 MB. Re-pulling all of them every fifteen minutes would be 12 MB an
//     hour from a government file server for data that, for any given NOTAM,
//     never changes again — an amendment is issued as a NEW notam_id, with the
//     one it supersedes named in NotUidMod. So details are fetched ONCE per
//     notam_id, ever, and kept in a table on disk that survives restarts. In
//     the steady state this source costs one 24 KB request per poll.
const (
	tfrListURL   = "https://tfr.faa.gov/tfrapi/exportTfrList"
	tfrDetailFmt = "https://tfr.faa.gov/download/detail_%s.xml"
	// The human page, for the "read the actual NOTAM" link on the point.
	tfrPageFmt = "https://tfr.faa.gov/tfr3/?page=detail_%s"
)

const (
	tfrListCacheFile   = "faa-tfr-list.json"
	tfrDetailCacheFile = "faa-tfr-details.json"
	tfrGeocodeFile     = "tfr-cities.json"

	// Just under the poll interval, so a restart inside one interval is served
	// from disk instead of re-asking. See diskcache.go for why that matters.
	tfrListTTL = 13 * time.Minute

	// A cold start has ~109 details to collect, and MEASURED, THIS ENDPOINT IS
	// SLOW AND WILDLY UNEVEN: 1.2 s for a small NOTAM, 5.6 s for a 114 KB one,
	// 16.9 s for one that was simply having a bad minute. The first version of
	// this fetched them one after another and collected TWENTY in a two-minute
	// poll — a cold start would have taken an hour and a half of wall clock to
	// fill a layer whose data is already sitting there.
	//
	// So the requests overlap, but the RATE is still governed: one request is
	// started every tfrDetailGap and no more than tfrDetailWorkers are in
	// flight, which caps this at ~3 requests a second however slow the server
	// is. Concurrency here buys latency hiding, not volume — the server sees
	// the same request rate either way, which is the part that matters to it.
	tfrDetailGap     = 300 * time.Millisecond
	tfrDetailWorkers = 6
	tfrDetailBudget  = 100

	// A detail that would not download or would not parse is remembered as a
	// failure for this long. Without it a permanently broken id is retried on
	// every single poll forever — the same mistake the geocoder's recorded
	// misses exist to prevent.
	tfrDetailRetry = 6 * time.Hour

	// Nominatim is one request per 1.1 s PROCESS-WIDE (see geocoder.go), so an
	// unbounded geocode loop inside one Fetch would block the poll and every
	// other source's geocoding behind it. Only one TFR in the current corpus
	// needs this path at all; the cap is here for the day the FAA stops filing
	// geometry for a whole category.
	tfrGeocodeBudget = 10
)

// TFR is the source. The detail table is the interesting piece of state: it is
// a record of every NOTAM this process has looked up, kept on disk.
type TFR struct {
	client *http.Client
	geo    *geocoder

	mu      sync.Mutex
	details map[string]tfrDetail
	loaded  bool
	dirty   bool

	// Routes are built during Fetch and handed out by FetchRoutes, which the
	// poller calls separately. Same arrangement as sigmets.go.
	routesMu sync.RWMutex
	routes   []Route
}

// NewTFR builds the source. Keyless: no constructor argument, and no reason
// for this to ever return nil.
func NewTFR() *TFR {
	return &TFR{
		client:  NewClient(45 * time.Second),
		geo:     newGeocoder(tfrGeocodeFile),
		details: map[string]tfrDetail{},
	}
}

func (t *TFR) Name() string { return "faa_tfr" }

// Interval is fifteen minutes.
//
// A TFR is published BEFORE it takes effect — that is what makes it a NOTAM
// rather than a report — so there is no race to win by polling faster. The
// tightest case is a pop-up 91.137 hazard TFR over a new fire, which the FAA
// issues with a lead time measured in hours, and the VIP ones are filed a day
// or more ahead. Fifteen minutes is also roughly what the FAA's own viewer
// refreshes at. Faster would buy nothing and cost a government file server
// four times as much.
func (t *TFR) Interval() time.Duration { return 15 * time.Minute }

// Timeout extends the poller's default 30 s because a COLD START is not one
// request, it is one list plus up to a hundred detail documents started 300 ms
// apart on a server measured at one to seventeen seconds a file — half a
// minute of wall clock that is almost entirely waiting on purpose. Steady-state
// polls, where the table already holds every NOTAM, finish in under two
// seconds and never come near this.
func (t *TFR) Timeout() time.Duration { return 120 * time.Second }

// -- the list ----------------------------------------------------------------

// tfrListRow is one entry of exportTfrList. Everything here is a string,
// including creation_date, which arrives as "09/17/2026" and is not used: the
// detail document carries proper ISO timestamps for the same NOTAM.
type tfrListRow struct {
	NotamID     string `json:"notam_id"`
	Type        string `json:"type"`
	Facility    string `json:"facility"`
	State       string `json:"state"`
	Description string `json:"description"`
}

// -- the detail document -----------------------------------------------------

// tfrDetailXML mirrors only the parts of the NOTAM document that are used.
//
// Note what is NOT in here: aseShapes. That subtree holds the shape-by-shape
// construction of the boundary — circles with radii, bearings from navaids —
// and the navaid positions inside it are trap #1 above. abdMergedArea is the
// finished merged outline and is the only geometry read.
type tfrDetailXML struct {
	Not struct {
		NotUid struct {
			LocalName  string `xml:"txtLocalName"`
			DateIssued string `xml:"dateIssued"`
		} `xml:"NotUid"`
		DateEffective string `xml:"dateEffective"`
		DateExpire    string `xml:"dateExpire"`
		Purpose       string `xml:"txtDescrPurpose"`
		AffLoc        struct {
			City  string `xml:"txtNameCity"`
			State string `xml:"txtNameUSState"`
		} `xml:"AffLocGroup"`
		TfrNot struct {
			// The regulation the restriction is issued under: 91.141 for VIP,
			// 91.137(a)(1)/(a)(2) for hazards, 99.7 for security, 91.143 for
			// space operations, 91.145 for air shows, 44812 for the drone
			// gatherings. More precise than the list's coarse `type`, and it
			// is the citation a pilot would actually look up.
			CodeType string `xml:"codeType"`
			Areas    []struct {
				Area struct {
					Name string `xml:"txtName"`
					// Vertical limits. codeDistVer* is ALT (above mean sea
					// level) or HEI (above ground); uomDistVer* is FT or FL,
					// and FL is a FLIGHT LEVEL — "FL 910" is 91,000 feet, not
					// 910 feet. Four space-operations TFRs in the current
					// corpus are FL, and reading them as feet would put a
					// rocket corridor below pattern altitude.
					UpperCode string `xml:"codeDistVerUpper"`
					UpperVal  string `xml:"valDistVerUpper"`
					UpperUOM  string `xml:"uomDistVerUpper"`
					Scheduled string `xml:"isScheduledTfrArea"`
				} `xml:"aseTFRArea"`
				Merged struct {
					Avx []struct {
						CodeType string `xml:"codeType"`
						Lat      string `xml:"geoLat"`
						Lon      string `xml:"geoLong"`
					} `xml:"Avx"`
				} `xml:"abdMergedArea"`
			} `xml:"TFRAreaGroup"`
		} `xml:"TfrNot"`
	} `xml:"Group>Add>Not"`
}

// tfrDetail is what survives to the cache file: the answer, not the document.
//
// Storing the parsed result rather than the raw XML is what keeps this cheap —
// 3 MB of XML reduces to roughly 150 KB of vertices — and it means a restart
// costs one JSON decode instead of a hundred XML ones.
type tfrDetail struct {
	// Rings holds every merged area's outline, largest first. Empty means the
	// FAA filed no geometry for this NOTAM, which is a real and meaningful
	// state, not an error.
	Rings      [][]Coord `json:"rings,omitempty"`
	Effective  time.Time `json:"effective,omitempty"`
	Expires    time.Time `json:"expires,omitempty"`
	Issued     time.Time `json:"issued,omitempty"`
	City       string    `json:"city,omitempty"`
	StateName  string    `json:"state_name,omitempty"`
	Purpose    string    `json:"purpose,omitempty"`
	CFR        string    `json:"cfr,omitempty"`
	AreaName   string    `json:"area_name,omitempty"`
	CeilingFt  int       `json:"ceiling_ft,omitempty"`
	CeilingRef string    `json:"ceiling_ref,omitempty"`
	Scheduled  bool      `json:"scheduled,omitempty"`
	// Failed records a download or parse that did not work, so it is retried
	// on a clock rather than on every poll.
	Failed    bool      `json:"failed,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
}

// -- fetching ----------------------------------------------------------------

func (t *TFR) Fetch(ctx context.Context) ([]Point, error) {
	var list []tfrListRow
	err := cachedJSON(t.Name(), tfrListCacheFile, tfrListTTL, func() ([]byte, error) {
		return getBody(ctx, t.client, tfrListURL, nil)
	}, &list)
	if err != nil {
		return nil, fmt.Errorf("tfr list: %w", err)
	}
	if len(list) == 0 {
		// An empty array decodes perfectly and is not obviously wrong — "no
		// TFRs anywhere in the United States" is a sentence, just not a true
		// one. Returning early rather than treating it as the current state
		// keeps the pruning below from wiping a good table on a bad answer.
		slog.Warn("tfr: list came back empty")
		return nil, nil
	}

	t.load()
	t.collectDetails(ctx, list)

	var (
		points     []Point
		routes     []Route
		geocodes   int
		placedGeom int
		placedGeo  int
		skipped    int
	)
	for _, row := range list {
		id := strings.TrimSpace(row.NotamID)
		if id == "" {
			continue
		}
		d, ok := t.detail(id)
		if !ok || d.Failed {
			continue // not collected yet, or known bad — it will be retried
		}

		ring := tfrLargestRing(d.Rings)
		var (
			lat, lon  float64
			precision string
		)
		switch {
		case len(ring) >= 3:
			lat, lon = ringCentre(ring)
			precision = "centre of the outline filed with the NOTAM"
			placedGeom++

		default:
			// No geometry. Fall back to the named place — and ONLY to a named
			// place. A state with no city is a nationwide NOTAM and has no
			// single honest point.
			city, st := strings.TrimSpace(d.City), strings.ToUpper(strings.TrimSpace(row.State))
			if city == "" || len(st) != 2 || geocodes >= tfrGeocodeBudget {
				skipped++
				continue
			}
			geocodes++
			// Queried as "CITY, ST" on purpose. The geocoder falls back to a
			// parent place when the exact name misses, and its parent rule
			// splits on "of" — so "WASHINGTON, DISTRICT OF COLUMBIA" would
			// have been retried as "COLUMBIA" and could have landed in South
			// Carolina, marked merely approximate. The postal abbreviation
			// contains no such phrase, so there is no coarse fallback to get
			// wrong, and Nominatim resolves it to the city boundary.
			loc, found := t.geo.resolve(ctx, "tfr:"+st+":"+strings.ToUpper(city), city+", "+st, "us")
			if !found {
				skipped++
				continue
			}
			lat, lon = loc.Lat, loc.Lon
			precision = "geocoded from the city named in the NOTAM (approximate)"
			if loc.Approx {
				precision = "geocoded coarser than the city named in the NOTAM (approximate)"
			}
			placedGeo++
		}

		slug, label := tfrType(row.Type)
		place := tfrPlace(d, row)
		title := label
		if place != "" {
			title += " — " + place
		}

		props := map[string]any{
			"notam":     id,
			"type":      slug,
			"faa_type":  strings.TrimSpace(row.Type),
			"precision": precision,
			"link":      fmt.Sprintf(tfrPageFmt, strings.ReplaceAll(id, "/", "_")),
		}
		if f := strings.TrimSpace(row.Facility); f != "" {
			// The ARTCC enforcing it. Also the reason one restriction can
			// appear three times — see trap #3.
			props["artcc"] = f
		}
		if s := strings.TrimSpace(row.State); s != "" {
			props["state"] = s
		}
		if place != "" {
			props["place"] = place
		}
		if d.CFR != "" {
			props["cfr"] = d.CFR
		}
		if d.Purpose != "" {
			props["purpose"] = d.Purpose
		}
		if d.CeilingFt > 0 {
			props["ceiling_ft"] = d.CeilingFt
			props["ceiling_ref"] = d.CeilingRef
		}
		if n := len(d.Rings); n > 1 {
			props["areas"] = n
		}
		if len(ring) >= 3 {
			// Measured from the published outline, not asserted by the NOTAM:
			// the distance from the centre to the farthest filed vertex. For
			// the circular restrictions that most of these are it is the
			// radius, and "30 NM" is how a VIP ring is recognised on sight.
			props["extent_nm"] = math.Round(tfrExtentNM(lat, lon, ring)*10) / 10
		}
		if !d.Effective.IsZero() {
			props["effective"] = d.Effective.Format(time.RFC3339)
		}
		if !d.Expires.IsZero() {
			props["expires"] = d.Expires.Format(time.RFC3339)
		} else {
			// 14 of 109 have no expiry filed. Those are the standing security
			// restrictions — a nuclear plant, a presidential residence — that
			// are only temporary in the sense that the regulation calls them
			// that. Saying so is more useful than leaving the field absent.
			props["expires"] = "none filed"
		}
		if d.Scheduled {
			// A scheduled area is only live inside daily or weekly windows
			// ("FRI, SUN 1900-0459"), so "active" below means the overall
			// window is open, not that an aircraft would be turned back right
			// now. 26 of 109 are like this and the distinction matters.
			props["scheduled"] = true
		}
		props["active"] = tfrActive(d, time.Now().UTC())

		// The NOTAM's own effective instant is the event time — when the
		// airspace closes. Falling back to the issue time keeps a point from
		// being stamped with the zero time when the field is absent.
		when := d.Effective
		if when.IsZero() {
			when = d.Issued
		}
		if when.IsZero() {
			when = time.Now().UTC()
		}

		points = append(points, Point{
			ID:    "faa-tfr-" + strings.ReplaceAll(id, "/", "_"),
			Lat:   lat,
			Lon:   lon,
			Label: title,
			Time:  when,
			Props: props,
			// Alt is deliberately left nil. The restriction has a ceiling, not
			// an altitude, and floating the mark at 91,000 ft would move it
			// away from the ground it is about. The ceiling is a property.
		})

		// Every filed area becomes a route, including the inner rings the
		// point does not sit on. For a TFR the shape IS the information: a
		// 1 NM ring over a stadium and a 30 NM ring over a President are the
		// same dot and completely different facts.
		for i, r := range d.Rings {
			segs := closedRing(r)
			if len(segs) == 0 {
				continue
			}
			// The ring carries what the mark carries, and the CEILING above
			// all: it is what turns a flat ring into the volume of airspace
			// the restriction actually closes. A 30 NM ring to 18,000 ft and a
			// 1 NM ring to 3,000 ft are the same outline and different facts.
			ringProps := make(map[string]any, len(props)+2)
			for k, v := range props {
				ringProps[k] = v
			}
			ringProps["notam"] = id
			ringProps["type"] = slug
			if len(d.Rings) > 1 {
				ringProps["ring"] = fmt.Sprintf("%d of %d", i+1, len(d.Rings))
			}
			routes = append(routes, Route{
				ID:       fmt.Sprintf("faa-tfr-%s-%d", strings.ReplaceAll(id, "/", "_"), i),
				Label:    title,
				Segments: segs,
				Props:    ringProps,
			})
		}
	}

	t.prune(list)
	t.save()
	if geocodes > 0 {
		// The geocoder only flushes its own table every 25 resolutions, which
		// is right for the sources that resolve hundreds of region names and
		// wrong for this one: exactly ONE TFR in the current corpus needs
		// geocoding, so without this it would sit in memory, never reach disk,
		// and be re-asked of Nominatim on every process start forever.
		t.geo.save()
	}

	t.routesMu.Lock()
	t.routes = routes
	t.routesMu.Unlock()

	slog.Info("tfr", "listed", len(list), "points", len(points),
		"from_geometry", placedGeom, "geocoded", placedGeo, "skipped", skipped)
	return points, nil
}

// FetchRoutes hands out the outlines built by the last Fetch. The poller calls
// it right after Fetch with the same deadline, so there is nothing to compute
// here — and nothing to fetch, which is the point: the geometry was already
// paid for.
func (t *TFR) FetchRoutes(ctx context.Context) ([]Route, error) {
	t.routesMu.RLock()
	defer t.routesMu.RUnlock()
	return t.routes, nil
}

// collectDetails downloads the NOTAMs this process has never seen.
//
// ONLY THE UNSEEN, EVER. That is the whole reason this source is affordable:
// a NOTAM's geometry is fixed at issue, and a change is published as a new
// notam_id, so there is no version of "refresh the details" that is not simply
// re-downloading facts we already hold.
func (t *TFR) collectDetails(ctx context.Context, list []tfrListRow) {
	var todo []string
	for _, row := range list {
		id := strings.TrimSpace(row.NotamID)
		if id == "" || !t.needsDetail(id) {
			continue
		}
		todo = append(todo, id)
		if len(todo) >= tfrDetailBudget {
			slog.Info("tfr: detail budget reached, continuing next poll", "queued", len(todo))
			break
		}
	}
	if len(todo) == 0 {
		return
	}

	ids := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < tfrDetailWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range ids {
				t.fetchDetail(ctx, id)
			}
		}()
	}

	// The feeder is the rate limiter: nothing starts except on a tick, so the
	// workers can only ever be waiting, never racing each other for the wire.
	tick := time.NewTicker(tfrDetailGap)
	defer tick.Stop()
feeding:
	for _, id := range todo {
		select {
		case <-ctx.Done():
			// Out of time. Stop queueing, but do NOT fail the poll —
			// everything already in the table is still publishable, and a cold
			// start that fills over two polls beats one that returns an error
			// and shows nothing.
			break feeding
		case <-tick.C:
		}
		select {
		case ids <- id:
		case <-ctx.Done():
			break feeding
		}
	}
	close(ids)
	wg.Wait()
}

// fetchDetail collects one NOTAM document into the table.
func (t *TFR) fetchDetail(ctx context.Context, id string) {
	url := fmt.Sprintf(tfrDetailFmt, strings.ReplaceAll(id, "/", "_"))
	b, err := getBody(ctx, t.client, url, nil)
	if err != nil {
		if ctx.Err() != nil {
			// THE POLL RAN OUT OF TIME. That says nothing whatever about this
			// NOTAM, and recording it as a failure would hide a real, live
			// restriction for six hours for a reason that is entirely ours.
			// The first live run tripped exactly this.
			return
		}
		slog.Warn("tfr: detail download failed", "notam", id, "err", err)
		t.remember(id, tfrDetail{Failed: true, FetchedAt: time.Now().UTC()})
		return
	}
	d, err := parseTFRDetail(b)
	if err != nil {
		slog.Warn("tfr: detail did not parse", "notam", id, "bytes", len(b), "err", err)
		t.remember(id, tfrDetail{Failed: true, FetchedAt: time.Now().UTC()})
		return
	}
	d.FetchedAt = time.Now().UTC()
	t.remember(id, d)
}

// parseTFRDetail turns one NOTAM document into the answer it contains.
func parseTFRDetail(b []byte) (tfrDetail, error) {
	var doc tfrDetailXML
	// The documents start with a UTF-8 BOM. Go's decoder skips it as leading
	// character data, so no stripping is needed — checked, not assumed.
	if err := xml.Unmarshal(b, &doc); err != nil {
		return tfrDetail{}, err
	}
	n := doc.Not
	if strings.TrimSpace(n.NotUid.LocalName) == "" && len(n.TfrNot.Areas) == 0 {
		// The 404 page is HTML, so it fails above — but an empty decode of
		// something XML-shaped would otherwise be cached as a real answer with
		// no geometry, which reads as "nationwide" and is wrong.
		return tfrDetail{}, fmt.Errorf("no NOTAM in document")
	}

	d := tfrDetail{
		City:      strings.TrimSpace(n.AffLoc.City),
		StateName: strings.TrimSpace(n.AffLoc.State),
		Purpose:   strings.TrimSpace(n.Purpose),
		CFR:       strings.TrimSpace(n.TfrNot.CodeType),
	}
	// Trap #2: these are UTC despite codeTimeZone claiming otherwise.
	d.Effective, _ = tfrTime(n.DateEffective)
	d.Expires, _ = tfrTime(n.DateExpire)
	d.Issued, _ = tfrTime(n.NotUid.DateIssued)

	for _, a := range n.TfrNot.Areas {
		if strings.EqualFold(strings.TrimSpace(a.Area.Scheduled), "TRUE") {
			d.Scheduled = true
		}
		if ft, ref, ok := tfrCeiling(a.Area.UpperCode, a.Area.UpperVal, a.Area.UpperUOM); ok && ft > d.CeilingFt {
			d.CeilingFt, d.CeilingRef = ft, ref
		}
		if d.AreaName == "" {
			d.AreaName = strings.TrimSpace(a.Area.Name)
		}

		ring := make([]Coord, 0, len(a.Merged.Avx))
		for _, v := range a.Merged.Avx {
			lat, latOK := tfrCoord(v.Lat, 90)
			lon, lonOK := tfrCoord(v.Lon, 180)
			if !latOK || !lonOK || (lat == 0 && lon == 0) {
				// A vertex that will not parse is dropped and said so, loudly.
				// One dropped vertex deforms a polygon; a dropped FORMAT
				// change empties the layer while it still looks healthy, which
				// is the failure worth shouting about.
				slog.Warn("tfr: unparseable vertex", "lat", v.Lat, "lon", v.Lon)
				continue
			}
			ring = append(ring, Coord{lon, lat})
		}
		if len(ring) >= 3 {
			d.Rings = append(d.Rings, ring)
		}
	}
	// Largest first, so the point placement and the "areas" count agree about
	// which one is the outer ring.
	tfrSortRings(d.Rings)
	return d, nil
}

// tfrCoord reads "39.55007115N" or "120.05833333W" into signed decimal degrees.
//
// STRICT ON PURPOSE. The FAA publishes coordinates in DDMMSS form elsewhere in
// its estate, and "393300N" parsed as a decimal is 393,300 degrees — exactly
// the kind of number that, unchecked, becomes a mark somewhere absurd. The
// magnitude bound rejects it, the caller logs it, and the layer loses one
// vertex instead of gaining one lie. Nothing is inferred: a string this does
// not understand produces no coordinate.
func tfrCoord(s string, max float64) (float64, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return 0, false
	}
	sign := 1.0
	switch s[len(s)-1] {
	case 'N', 'E':
	case 'S', 'W':
		sign = -1
	default:
		return 0, false
	}
	v, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil || v < 0 || v > max {
		return 0, false
	}
	return sign * v, true
}

// tfrTime reads the NOTAM's naive ISO timestamp AS UTC. See trap #2 — the
// codeTimeZone sitting next to it in the document is a display hint for the
// local times quoted in the NOTAM's prose, not the zone of this value.
func tfrTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02T15:04:05", s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// tfrCeiling normalises the vertical limit. FL is a flight level in hundreds
// of feet; FT is feet. ALT is above mean sea level, HEI above the ground.
func tfrCeiling(code, val, uom string) (int, string, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil || v <= 0 {
		// Zero is how the nationwide drone NOTAMs express "not a ceiling".
		return 0, "", false
	}
	if strings.EqualFold(strings.TrimSpace(uom), "FL") {
		v *= 100
	}
	ref := "MSL"
	if strings.EqualFold(strings.TrimSpace(code), "HEI") {
		ref = "AGL"
	}
	return int(v), ref, true
}

// tfrActive says whether the overall window is open right now. For a scheduled
// area this is necessarily coarser than the truth — see the note where the
// property is set.
func tfrActive(d tfrDetail, now time.Time) bool {
	if !d.Effective.IsZero() && now.Before(d.Effective) {
		return false
	}
	if !d.Expires.IsZero() && now.After(d.Expires) {
		return false
	}
	return true
}

// tfrLargestRing returns the outermost area — trap #4.
func tfrLargestRing(rings [][]Coord) []Coord {
	if len(rings) == 0 {
		return nil
	}
	return rings[0] // sorted largest-first at parse time
}

// tfrSortRings orders areas by extent, largest first, using a plain bounding
// box: this only has to rank concentric rings, and a bounding box does that
// without pretending to measure area on a sphere.
func tfrSortRings(rings [][]Coord) {
	span := func(r []Coord) float64 {
		if len(r) == 0 {
			return 0
		}
		minLon, maxLon := r[0][0], r[0][0]
		minLat, maxLat := r[0][1], r[0][1]
		for _, c := range r {
			minLon, maxLon = math.Min(minLon, c[0]), math.Max(maxLon, c[0])
			minLat, maxLat = math.Min(minLat, c[1]), math.Max(maxLat, c[1])
		}
		return (maxLon - minLon) * (maxLat - minLat)
	}
	// Insertion sort: these lists are one to five long.
	for i := 1; i < len(rings); i++ {
		for j := i; j > 0 && span(rings[j]) > span(rings[j-1]); j-- {
			rings[j], rings[j-1] = rings[j-1], rings[j]
		}
	}
}

// tfrExtentNM is the distance from the centre to the farthest filed vertex, in
// nautical miles — the unit airspace is actually described in.
func tfrExtentNM(lat, lon float64, ring []Coord) float64 {
	const earthNM = 3440.065
	const rad = math.Pi / 180
	worst := 0.0
	for _, c := range ring {
		dLat := (c[1] - lat) * rad
		dLon := (c[0] - lon) * rad
		// The same antimeridian care ringCentre takes: Guam sits at 145°E and
		// the Aleutians run past 180°, so a naive difference can be 359°.
		if dLon > math.Pi {
			dLon -= 2 * math.Pi
		} else if dLon < -math.Pi {
			dLon += 2 * math.Pi
		}
		a := math.Sin(dLat/2)*math.Sin(dLat/2) +
			math.Cos(lat*rad)*math.Cos(c[1]*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
		if d := 2 * earthNM * math.Asin(math.Sqrt(math.Min(1, a))); d > worst {
			worst = d
		}
	}
	return worst
}

// tfrType maps the list's `type` to a stable slug and a readable label.
//
// UNKNOWN TYPES PASS THROUGH rather than being dropped or bucketed as "other".
// Seven values appear today; the FAA has added categories before (the drone
// gathering type exists because 49 U.S.C. 44812 was written in 2018) and the
// first sight of a new one should be a point on the map with an honest name,
// not a silence.
func tfrType(raw string) (slug, label string) {
	key := strings.ToUpper(strings.TrimSpace(raw))
	switch key {
	case "VIP":
		return "vip", "VIP movement"
	case "SECURITY":
		return "security", "Security"
	case "HAZARDS":
		return "hazards", "Hazard"
	case "AIR SHOWS/SPORTS":
		return "air_show", "Air show or sport"
	case "UAS PUBLIC GATHERING":
		return "uas", "Drone restriction"
	case "SPACE OPERATIONS":
		return "space", "Space operations"
	case "SPECIAL":
		return "special", "Special"
	case "EMERGENCY":
		return "emergency", "Emergency"
	case "":
		return "unknown", "Flight restriction"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_"), upperFirst(strings.ToLower(key))
}

// tfrPlace builds the human place string, preferring the detail document's
// city — "11NM NE TRUCKEE" — over anything reconstructed from the list prose.
func tfrPlace(d tfrDetail, row tfrListRow) string {
	city := strings.ToUpper(strings.TrimSpace(d.City))
	st := strings.ToUpper(strings.TrimSpace(row.State))
	switch {
	case city != "" && st != "":
		return city + ", " + st
	case city != "":
		return city
	case strings.TrimSpace(d.StateName) != "":
		return strings.ToUpper(strings.TrimSpace(d.StateName))
	default:
		return st
	}
}

// -- the detail table --------------------------------------------------------
//
// This is the same shape as the geocoder's table next door and exists for the
// same reason: a lookup that is expensive once and free forever afterwards
// belongs on disk, not in memory that a restart throws away.

func (t *TFR) load() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.loaded {
		return
	}
	t.loaded = true
	b, _, ok := loadCache(tfrDetailCacheFile)
	if !ok {
		return
	}
	table := map[string]tfrDetail{}
	if err := json.Unmarshal(b, &table); err != nil {
		// Same rule as cachedJSON's third: a copy that no longer decodes is
		// worse than none, because it would fail identically forever. Start
		// empty and let the details be collected again.
		slog.Warn("tfr: detail table did not decode, starting empty")
		return
	}
	t.details = table
	slog.Info("tfr: detail table loaded", "notams", len(table))
}

func (t *TFR) detail(id string) (tfrDetail, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, ok := t.details[id]
	return d, ok
}

func (t *TFR) needsDetail(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, ok := t.details[id]
	if !ok {
		return true
	}
	return d.Failed && time.Since(d.FetchedAt) > tfrDetailRetry
}

func (t *TFR) remember(id string, d tfrDetail) {
	t.mu.Lock()
	t.details[id] = d
	t.dirty = true
	t.mu.Unlock()
}

// prune drops NOTAMs that have left the list.
//
// A TFR that disappears from exportTfrList has been cancelled or has expired
// and will not come back under the same id, so keeping it would grow the file
// without bound — three years of cancelled TFRs is tens of thousands of
// polygons. This is only ever called with a list that came back non-empty;
// pruning against an empty answer would erase everything on one bad poll.
func (t *TFR) prune(list []tfrListRow) {
	live := make(map[string]bool, len(list))
	for _, row := range list {
		live[strings.TrimSpace(row.NotamID)] = true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for id := range t.details {
		if !live[id] {
			delete(t.details, id)
			t.dirty = true
		}
	}
}

func (t *TFR) save() {
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return
	}
	b, err := json.Marshal(t.details)
	t.dirty = false
	t.mu.Unlock()
	if err == nil {
		saveCache(tfrDetailCacheFile, b)
	}
}
