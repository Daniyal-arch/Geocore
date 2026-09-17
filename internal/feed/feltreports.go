package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// EMSC felt reports — earthquakes as PEOPLE experienced them.
//
// WHY THIS IS NOT A THIRD EARTHQUAKE LAYER
// usgs.go and emsc.go both answer "where did the ground move, and how much" —
// instrument data, from seismometers, about the Earth. So does almost every
// other layer on this globe. This one answers a different question entirely:
// WHO FELT IT. Every number here comes from a human being filling in EMSC's
// "I felt an earthquake" questionnaire, and the layer is ranked by how many of
// them there were, not by magnitude.
//
// That distinction is the entire point, because the two rankings disagree
// constantly. Measured live on 2026-09-17, the most-felt earthquake in Europe
// over the preceding week was a MAGNITUDE 2.8 in Bosnia and Herzegovina with
// 310 testimonies — more than the M4.8 in Greece (172) and vastly more than the
// M6.5 in Java (48), which was deep and under a thinly-populated coast. A
// seismic layer ranks those 6.5, 4.8, 2.8. This layer ranks them 2.8, 4.8, 6.5,
// and for the question "which earthquake is affecting people right now" this
// layer is the one that is right. Magnitude is carried as context; it is never
// the claim.
//
// It is also the FASTEST earthquake signal that exists. Across the events
// measured here the first testimony arrived 0.4 to 1.1 minutes after origin
// time and the median report landed at 3.5-14.5 minutes — people reach for
// their phones while the seismic network is still gathering picks. That is why
// first_report_min and the arrival curve are carried: they are the human half
// of a detection, and no instrument feed can express them.
//
// WHAT THE UPSTREAM IS
// https://www.seismicportal.eu/testimonies-ws/api/search — keyless, no quota
// observed, CC-BY-4.0. Two endpoints in one, selected by includeTestimonies:
//
//   - WITHOUT it: one JSON record per EVENT, including ev_nbtestimonies, the
//     live count. About 33 KB and one second for a week of events. This is
//     polled every interval and is the layer's backbone.
//   - WITH it: a ZIP containing one CSV per event, one row per individual
//     testimony, carrying the reporter's own coordinates, the moment they
//     submitted, and their EMS-98 intensity. This is where felt intensity and
//     felt reach come from, and it is expensive — see feltTestimonies.
//
// The search endpoint rejects unknown parameters with a 400 that names them,
// which is how the parameter set below was established rather than guessed.
// orderby additionally publishes its whole vocabulary in the 400 body.
const feltSearchURL = "https://www.seismicportal.eu/testimonies-ws/api/search"

const (
	// SEVEN DAYS, ordered by testimony count.
	//
	// A felt earthquake does not stop being felt when the shaking stops: the
	// count keeps climbing for hours and stragglers trickle in for days (4 of
	// the Greek event's 172 reports arrived more than six hours later). A
	// 24-hour window would therefore show half-finished counts and, on a quiet
	// day, an empty layer. A week keeps about ninety events on the globe —
	// small enough to draw, long enough to always have something.
	feltWindow = 7 * 24 * time.Hour

	// The limit is far above the ~90 events a week actually produces. It
	// matters anyway because it interacts with orderby: if a week ever DOES
	// overflow it, nbtestimonies-desc means the events that get dropped are
	// the ones nobody felt. That is the only truncation this layer can afford,
	// so it is arranged deliberately rather than left to arrival order.
	feltLimit = 500

	// TESTIMONY BUNDLE — read the warning in feltTestimonies before changing.
	feltBundleEvents = 60
	feltBundleTTL    = 2 * time.Hour
	feltBundleCache  = "emsc-felt-testimonies.zip"

	// Below this many timestamped reports an arrival curve is three bars and a
	// rounding error, so no series is attached at all.
	feltSeriesMin = 5
)

type FeltReports struct {
	client *http.Client
}

// NewFeltReports returns the source. 90 s because the testimony bundle is
// generated on demand and has been measured at 13-17 s; the cheap per-event
// call it usually makes instead answers in about one second.
func NewFeltReports() *FeltReports {
	return &FeltReports{client: NewClient(90 * time.Second)}
}

func (f *FeltReports) Name() string { return "felt_reports" }

// Interval — five minutes.
//
// Justified by the arrival curve rather than by copying the neighbours: the
// first testimony lands inside the first minute and the bulk of them inside
// the first fifteen, so five minutes catches a surge while it is still growing
// and gives a viewer a count that visibly climbs. Faster buys almost nothing —
// the only field that changes between polls is the count — and this is a
// volunteer-funded European research service, not a CDN.
func (f *FeltReports) Interval() time.Duration { return 5 * time.Minute }

// Timeout implements Timeouter. The poller's default is 30 s and the testimony
// bundle alone has been measured at 13-17 s; on a slow minute the default
// cancels the poll and takes the cheap half of the work down with it.
func (f *FeltReports) Timeout() time.Duration { return 90 * time.Second }

// feltEvent is one record from the search endpoint.
//
// THE FULL SET OF FIELDS THE API RETURNS, all present on every record:
// ev_id, ev_unid, ev_evid, ev_event_time, ev_mag_type, ev_mag_value,
// ev_longitude, ev_latitude, ev_depth, ev_region, ev_nbtestimonies,
// full_count, ev_last_update, ev_deltatime. The ones left out below are
// genuinely redundant: ev_id and ev_evid are internal keys for the same event
// ev_unid already identifies, and ev_deltatime is an ISO-8601 duration since
// origin time that is derivable from ev_event_time.
type feltEvent struct {
	UnID   string  `json:"ev_unid"`
	Time   string  `json:"ev_event_time"`
	MagTyp string  `json:"ev_mag_type"`
	Mag    float64 `json:"ev_mag_value"`
	Lon    float64 `json:"ev_longitude"`
	Lat    float64 `json:"ev_latitude"`

	// DEPTH IS POSITIVE KILOMETRES HERE — the opposite of emsc.go's trap.
	// emsc.go warns that the fdsnws GeoJSON has ALREADY negated depth inside
	// its coordinate array, so negating again throws quakes into the sky. This
	// is a different service with a different shape: ev_depth arrives as 8, 10,
	// 50 and must be negated to become an altitude. Reading emsc.go's warning
	// as "EMSC depths are already negative" and skipping the negation here
	// would bury every mark instead.
	Depth float64 `json:"ev_depth"`

	Region string `json:"ev_region"`
	N      int    `json:"ev_nbtestimonies"`

	// FullCount is how many events matched the window BEFORE the limit was
	// applied, not the size of the whole archive, so it is an honest
	// truncation check.
	FullCount  int    `json:"full_count"`
	LastUpdate string `json:"ev_last_update"`
}

// feltDerived is what the per-testimony CSVs add to an event.
type feltDerived struct {
	mapped    int
	intensity float64 // median corrected EMS-98
	radiusKm  float64 // 90th-percentile reporter distance from the epicentre
	firstMin  float64
	hasFirst  bool
	series    map[string]float64
}

func (f *FeltReports) Fetch(ctx context.Context) ([]Point, error) {
	q := url.Values{}
	q.Set("format", "json")
	q.Set("start", time.Now().UTC().Add(-feltWindow).Format("2006-01-02T15:04:05"))
	q.Set("orderby", "nbtestimonies-desc")
	q.Set("limit", strconv.Itoa(feltLimit))

	b, err := getBody(ctx, f.client, feltSearchURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("felt_reports: search: %w", err)
	}

	// A window that matches nothing returns an empty JSON array, not an error.
	// A decode failure is reported with the byte count so that a schema change
	// stays distinguishable from a truncated body.
	var evs []feltEvent
	if err := json.Unmarshal(b, &evs); err != nil {
		return nil, fmt.Errorf("felt_reports: decode %d bytes: %w", len(b), err)
	}
	if len(evs) > 0 && evs[0].FullCount > len(evs) {
		slog.Warn("felt_reports: window truncated, least-felt events dropped",
			"kept", len(evs), "matched", evs[0].FullCount)
	}

	// Never fatal. The counts above are the layer; intensity and reach are an
	// enrichment, and a hiccup on a 900 KB download must not blank a feed
	// whose cheap half already succeeded.
	derived := f.feltTestimonies(ctx, evs)

	points := make([]Point, 0, len(evs))
	for _, ev := range evs {
		if ev.UnID == "" || ev.Lat < -90 || ev.Lat > 90 || ev.Lon < -180 || ev.Lon > 180 {
			continue
		}

		t, ok := feltTime(ev.Time)
		if !ok {
			// Without an origin time the arrival curve is meaningless, but the
			// count is not, so the event is kept with the poll time.
			t = time.Now().UTC()
		}

		altM := -ev.Depth * 1000
		alt := &altM

		props := map[string]any{
			// THE HEADLINE, first and deliberately not "magnitude". A layer
			// keyed on this ranks a well-felt M2.8 above an unfelt M6.5.
			"testimonies": ev.N,
			"region":      ev.Region,

			// Context, not the claim. Same key as usgs.go and emsc.go so that
			// a reader comparing the three layers sees one vocabulary.
			"magnitude": ev.Mag,
			"mag_type":  ev.MagTyp,
			"depth_km":  ev.Depth,

			// THE MARK IS THE EPICENTRE, NOT A REPORTER. Every testimony has
			// its own coordinate — that is how the radius and intensity below
			// are computed — but scattering hundreds of household locations
			// across the globe would publish where people live, and a felt
			// earthquake is one event, not three hundred. The point is the
			// quake, as EMSC located it.
			"precision": "EMSC epicentre — the testimonies came from the surrounding region, not from this spot",
			"source":    "EMSC citizen testimonies (CC-BY-4.0)",
		}

		if d, ok := derived[ev.UnID]; ok && d.mapped > 0 {
			props["reports_mapped"] = d.mapped
			if d.intensity > 0 {
				props["felt_intensity"] = d.intensity
			}
			if d.radiusKm > 0 {
				props["felt_radius_km"] = math.Round(d.radiusKm)
			}
			if d.hasFirst {
				props["first_report_min"] = math.Round(d.firstMin*10) / 10
			}
			if len(d.series) > 0 {
				props["series"] = d.series
				props["series_unit"] = "felt reports, by minutes after the quake"
			}
		}

		label := fmt.Sprintf("%s — %d felt report", ev.Region, ev.N)
		if ev.N != 1 {
			label += "s"
		}
		if ev.Mag > 0 {
			label += fmt.Sprintf(" (M%.1f)", ev.Mag)
		}

		points = append(points, Point{
			ID:    "felt-" + ev.UnID,
			Lat:   ev.Lat,
			Lon:   ev.Lon,
			Label: label,
			Alt:   alt,
			Time:  t,
			Props: props,
		})
	}

	return points, nil
}

// feltTestimonies returns the per-event numbers derived from individual
// testimonies, keyed by ev_unid. It returns whatever it managed to get; an
// empty map is a normal outcome and never an error.
//
// THE 920 KB LICENCE PDF — the trap that shapes this whole function.
//
// includeTestimonies=true does not return CSV. It returns a ZIP that the
// service builds on demand, and that ZIP contains, alongside the data, a
// 920 KB PDF of instructions and an 18 KB licence text. Measured: 894 KB on
// the wire, of which roughly 885 KB is that fixed pair, for about 8 KB of
// actual compressed testimony data. The PDF is re-sent in full on every single
// request, is byte-identical every time, and is 99% of the transfer.
//
// The obvious mitigations do not exist. There is no per-event CSV URL (404 on
// every path tried), and the endpoint ignores Range requests — asking for the
// first 100 bytes returns 200 and all 894 KB — so the ZIP's central directory
// cannot be used to skip entries. The server also takes 13-17 s to assemble
// the archive.
//
// At the five-minute poll interval that is 257 MB a day, almost all of it one
// unchanging PDF: indistinguishable from abuse, which is the exact situation
// diskcache.go was written about. So the bundle is fetched at most every
// feltBundleTTL — about 10 MB a day — and the live testimony COUNT, which is
// what actually changes minute to minute, comes from the cheap endpoint on
// every poll instead.
//
// The consequence is deliberate and worth stating plainly: an event younger
// than the TTL has a live count but no intensity or radius yet. That is the
// right way round. The count is the headline and it is always current; the
// enrichment catches up within two hours.
func (f *FeltReports) feltTestimonies(ctx context.Context, evs []feltEvent) map[string]feltDerived {
	byUnID := make(map[string]feltEvent, len(evs))
	for _, ev := range evs {
		byUnID[ev.UnID] = ev
	}

	// A fresh cache SKIPS THE NETWORK ENTIRELY — not "try and fall back",
	// because the request itself is the thing being rationed here.
	if b, age, ok := loadCache(feltBundleCache); ok && age < feltBundleTTL {
		if d, err := feltParseBundle(b, byUnID); err == nil {
			return d
		}
		slog.Warn("felt_reports: cached bundle did not parse, refetching")
	}

	q := url.Values{}
	q.Set("format", "json")
	q.Set("includeTestimonies", "true")
	q.Set("start", time.Now().UTC().Add(-feltWindow).Format("2006-01-02T15:04:05"))
	q.Set("orderby", "nbtestimonies-desc")

	// Fewer events than the search call asks for. The PDF makes the BYTE cost
	// flat, but the SERVER cost is not flat — it reads and zips one file per
	// event — and the tail of the list is events with one or two testimonies,
	// for which a radius and an arrival curve mean nothing anyway.
	q.Set("limit", strconv.Itoa(feltBundleEvents))

	b, err := getBody(ctx, f.client, feltSearchURL+"?"+q.Encode(), nil)
	if err == nil {
		d, perr := feltParseBundle(b, byUnID)
		if perr == nil {
			// NOTHING IS CACHED UNTIL IT PARSES. A truncated ZIP written to
			// disk would be served for the whole TTL and fail every time,
			// leaving the enrichment dead while the cache looked healthy.
			saveCache(feltBundleCache, b)
			return d
		}
		err = perr
	}

	// Stale beats empty: a two-hour-old felt radius is still true.
	if b, age, ok := loadCache(feltBundleCache); ok {
		if d, perr := feltParseBundle(b, byUnID); perr == nil {
			slog.Warn("felt_reports: bundle unavailable, using cached testimonies",
				"age", age.Round(time.Minute), "err", err)
			return d
		}
	}
	slog.Warn("felt_reports: no testimony detail this poll, counts only", "err", err)
	return nil
}

// feltParseBundle reads the ZIP and derives per-event numbers.
//
// Only entries matching an event we are actually drawing are parsed: the
// archive also holds events.json, the licence and the PDF, and a cached
// archive is by definition slightly out of date with the live event list.
func feltParseBundle(b []byte, byUnID map[string]feltEvent) (map[string]feltDerived, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("zip of %d bytes: %w", len(b), err)
	}

	out := make(map[string]feltDerived)
	for _, zf := range zr.File {
		name := path.Base(zf.Name)
		if !strings.HasSuffix(name, ".csv") {
			continue
		}
		ev, ok := byUnID[strings.TrimSuffix(name, ".csv")]
		if !ok {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			continue
		}
		d, ok := feltDeriveCSV(rc, ev)
		rc.Close()
		if ok {
			out[ev.UnID] = d
		}
	}
	if len(out) == 0 {
		// An archive with no usable CSV at all is a shape change, not a quiet
		// day — the caller must not cache it.
		return nil, fmt.Errorf("no testimony CSVs matched %d events", len(byUnID))
	}
	return out, nil
}

// feltDeriveCSV turns one event's testimony rows into the numbers worth showing.
//
// THE FILE FORMAT. Four comment lines, then one row per testimony:
//
//	#20260910_0000171
//	#thumbnails 1.0
//	#Correction from Bossu et al. 2016
//	#longitude,latitude,time,source,iraw,icorr
//	18.3068,43.8421,2026-09-10T12:28:22.000 UTC,mob,1,1.0
//
// Note that THE COLUMN HEADER IS ITSELF A COMMENT. Handing this to a CSV
// reader without Comment set makes the header line the first data row and the
// header's own text the first "coordinate". Note also longitude FIRST, the
// GeoJSON order, which is the reverse of the order the search endpoint's JSON
// lists them in and the reverse of how they are read out loud.
//
// source is how the report arrived — app, mob, web, tel, eqn — and is empty on
// older records, so the row has an empty field rather than five fields. iraw
// is the raw questionnaire answer that icorr is derived from.
func feltDeriveCSV(r io.Reader, ev feltEvent) (feltDerived, bool) {
	cr := csv.NewReader(r)
	cr.Comment = '#'
	cr.FieldsPerRecord = 6
	cr.ReuseRecord = true

	origin, haveOrigin := feltTime(ev.Time)

	var (
		d        feltDerived
		ints     []float64
		dists    []float64
		firstMin = math.Inf(1)
		bins     = map[string]float64{}
		timed    int
	)

	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// One malformed row must not discard an event's other 300. A
			// ParseError is per-record and the reader has already advanced
			// past the bad line, so continuing cannot spin; anything else is
			// an I/O failure on the stream and there is no next line to read.
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				continue
			}
			break
		}

		lon, lonOK := parseFloat(rec[0])
		lat, latOK := parseFloat(rec[1])
		if !lonOK || !latOK || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
			continue
		}
		d.mapped++
		dists = append(dists, feltHaversineKm(ev.Lat, ev.Lon, lat, lon))

		if v, ok := parseFloat(rec[5]); ok && v > 0 {
			ints = append(ints, v)
		}

		// TIME IS "NaT UTC" ON OLDER EVENTS — literally pandas' not-a-time,
		// written into the field. Every 2026 record measured carried a real
		// timestamp and every 2020 one carried NaT, so the arrival curve is a
		// property of recent data and must degrade to ABSENT, not to zero: a
		// bin counted at minute 0 for an unparseable time invents a surge.
		if !haveOrigin {
			continue
		}
		ts, ok := feltTime(rec[2])
		if !ok {
			continue
		}
		mins := ts.Sub(origin).Minutes()
		if mins < 0 {
			// A report stamped before the earthquake is a wrong clock, not
			// precognition. Drop it rather than let it define "first report".
			continue
		}
		timed++
		if mins < firstMin {
			firstMin = mins
		}
		bins[feltBin(mins)]++
	}

	if d.mapped == 0 {
		return d, false
	}

	// INTENSITY: THE MEDIAN, AND ONLY THE MEDIAN.
	//
	// icorr is not a continuous measurement. It is a strict lookup from the
	// integer questionnaire answer through the Bossu et al. 2016 correction:
	// 1->1.0, 2->2.0, 3->3.2, 4->4.5, 5->5.8, 6->7.1, 7->8.3, 9->11.0. There
	// are eight possible values in the entire dataset.
	//
	// That makes the MAXIMUM worthless and actively misleading, which is worth
	// saying because the maximum is the obvious choice and is what USGS's CDI
	// publishes. Across 1,558 live testimonies, two reports came back at 11.0 —
	// EMS-98 XI, "very destructive" — and the M2.8 in Bosnia, six kilometres
	// deep, had a maximum of 7.1, an intensity that would have damaged
	// buildings. These are people mis-clicking the bottom of a list, and one of
	// them is enough to redefine an event.
	//
	// The median is immune to that and is what is published here. Its own
	// limitation is stated for the next reader rather than hidden: it is STABLE
	// BUT NOT VERY DISCRIMINATING — across 44 events it took four distinct
	// values and sat at 3.2 for most of them, because the people who bother to
	// fill in a form mostly felt something mild whatever the quake did. Felt
	// intensity is context here. Testimony count and felt radius are the
	// numbers that actually separate one event from another.
	if len(ints) > 0 {
		d.intensity = feltPercentile(ints, 0.5)
	}

	// RADIUS: THE 90TH PERCENTILE, NOT THE MAXIMUM, for the same class of
	// reason and with the same evidence. The Bosnia M2.8's furthest report was
	// 171 km away, which an M2.8 cannot possibly be felt at; its 90th
	// percentile was 19 km, which is right for that magnitude. The outliers are
	// mislocated phones, VPNs and people reporting about somewhere they are
	// not. Unlike intensity this number discriminates beautifully — 38 distinct
	// values from 4 km to 855 km across 44 events — and it is the one figure on
	// this globe that states how far an earthquake reached in PEOPLE rather
	// than in instruments.
	if len(dists) > 0 {
		d.radiusKm = feltPercentile(dists, 0.90)
	}

	if !math.IsInf(firstMin, 1) {
		d.firstMin, d.hasFirst = firstMin, true
	}
	if timed >= feltSeriesMin {
		d.series = bins
	}
	return d, true
}

// feltBin names the arrival bucket a report falls in.
//
// THE KEYS MUST SORT LEXICOGRAPHICALLY INTO CHRONOLOGICAL ORDER. symbols.ts
// builds the period selector with a plain Object.keys().sort(), so a natural
// set of labels — "5-15 min", "15-60 min", "1-6 h" — comes out ordered 1, 15,
// 5 and the curve reads backwards with no error raised anywhere. Every key
// below therefore starts with a two-digit minute and stays in minutes, which
// is also why the tail is one open-ended bucket rather than the hours the data
// would otherwise justify.
//
// The bins are relative to origin time, not absolute, so every event in the
// layer shares the same four periods and the selector means the same thing
// for all of them.
func feltBin(mins float64) string {
	switch {
	case mins < 5:
		return "00-05 min"
	case mins < 15:
		return "05-15 min"
	case mins < 60:
		return "15-60 min"
	default:
		return "60+ min"
	}
}

// feltTime parses the service's timestamps, which are NOT RFC 3339: they end
// in a space and the literal "UTC" ("2026-09-17T07:09:27.190 UTC"). Handing
// one to time.RFC3339, the way emsc.go legitimately does for the fdsnws feed
// next door, fails on every row of both endpoints here.
//
// The fractional second is not always present, and Go accepts an unlisted
// fractional second when parsing, so one layout without it covers both forms.
func feltTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "UTC"))
	if s == "" || strings.HasPrefix(s, "NaT") {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02T15:04:05", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// feltPercentile returns the q-th percentile by nearest rank. It SORTS THE
// SLICE IT IS GIVEN, which is safe only because both callers own theirs.
func feltPercentile(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sort.Float64s(v)
	i := int(float64(len(v)-1)*q + 0.5)
	if i < 0 {
		i = 0
	}
	if i >= len(v) {
		i = len(v) - 1
	}
	return v[i]
}

// feltHaversineKm is great-circle distance in kilometres. Written here rather
// than reached for elsewhere because nothing in this package had one, and it
// must be great-circle: a flat sqrt(dlat^2+dlon^2) understates the east-west
// leg by cos(latitude), which at 60°N in Scandinavia is an error of half.
func feltHaversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const earthKm = 6371.0
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp := p2 - p1
	dl := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dp/2)*math.Sin(dp/2) +
		math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * earthKm * math.Asin(math.Min(1, math.Sqrt(a)))
}
