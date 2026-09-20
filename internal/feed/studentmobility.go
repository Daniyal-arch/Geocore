package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// UNESCO Institute for Statistics — international student mobility: how
// many foreign students a country hosts, and how many of its own it sends
// abroad. Hosting a lot of the world's students is soft power with a
// number attached — Germany, the UK, Australia and a handful of others
// educate a share of the planet's elite this decade the way scholarship
// programmes and cultural institutes tried to a generation ago — so
// INBOUND count is the headline. Outbound is the companion: a country that
// sends many more than it hosts is a talent exporter, not an importer, and
// the two numbers together are the story WGI's political-stability layer
// cannot tell.
//
// Keyless. Three requests a day — one per indicator, a few hundred KB
// each — plus the World Bank's country table for the name lookup, cached
// for twenty hours. CC BY-SA 4.0, UIS's own licence.
//
// THE NUMERIC INDICATOR ID IS A TRAP THAT LOOKS LIKE THE ANSWER. UIS
// assigns IDs like "26454" sequentially within a block, and the obvious
// guess for "inbound students" sits in the middle of a run of TWO HUNDRED
// bilateral breakdowns: 26420 is "Inbound … from Africa", 26421 is
// "… from Africa: Students from Algeria", and so on through every single
// country of origin, continent by continent, until the block runs out
// around 26637. Querying 26454 by hand answers cleanly, HTTP 200, a real
// number for every country — and it is "students from Morocco" specifically,
// not the total: Germany came back at 5,554 for 2024, two orders of
// magnitude under its real figure of 438,260. THE TOTAL IS INDICATOR
// "26637", "Total inbound internationally mobile students, both sexes
// (number)" — found only by pulling the full indicator list and grepping
// its NAME, which is exactly what this file's own header told the next
// reader to do and exactly why. Outbound has the same shape but lives
// under an alphanumeric code instead, "OE.5T8.40510" ("Total outbound
// internationally mobile tertiary students studying abroad, all
// countries") — one of UIS's newer, UIS-estimate-filled series, distinct
// from the bilateral "26xxx" block entirely.
//
// THE INDICATOR-LIST ENDPOINT ISN'T WHERE A README WOULD PUT IT.
// "/api/public/indicators" answers 404 — Cannot GET. The real path is
// "/api/public/definitions/indicators", found by fetching the interactive
// docs page's OpenAPI schema at "/api/public/openapi/schema.json" and
// reading its `paths`. No version parameter is needed for the default
// (current) release.
//
// GEOUNITTYPE=NATIONAL GENUINELY EXCLUDES AGGREGATES, UNLIKE WORLD BANK.
// Every governance.go and statecapacity.go source in this package has to
// filter the World Bank's own aggregates (World, income groups, regions)
// out of its response by hand. UIS's `geoUnitType=NATIONAL` filter was
// checked against all three indicators used here — inbound, outbound,
// rate — and every one of the 151-210 geo units returned is a real
// ISO3166-1 alpha-3 country or territory code; nothing named "World" or
// "Arab States" came back. The live test still asserts this, in case a
// future UIS release changes what NATIONAL means.
//
// UIS HANDS BACK A BARE ISO3 CODE AND NOTHING ELSE — NO NAME. Every other
// country-level source in this package gets a name string from its own
// API and only needs a rename table (govName) to clean it up. UIS's
// `geoUnit` field is "DEU" and nothing more, so a name has to come from
// somewhere else entirely: the World Bank's country table, shared with
// governance.go and statecapacity.go via the same wbCountriesURL constant,
// keyed by the same alpha-3 `id` field. Its statistical names ("Congo,
// Dem. Rep.", "Korea, Rep.") run through the same govName/govRenames the
// other two sources already carry, so the shared geocoder's
// "country-name:" keys line up across all three and most countries here
// cost zero Nominatim calls — governance or state_capacity has usually
// resolved them already.
//
// FIVE TERRITORIES UIS REPORTS THAT THE BANK'S TABLE DOES NOT CARRY AT
// ALL. Anguilla, the Cook Islands, Montserrat, Niue and Tokelau are none
// of them a World Bank member, so there is no row for them under any
// code — not even a blank one, the way WGI's nine extra territories at
// least have a placeholder row (see governance.go). smTerritoryNames
// supplies their names by hand; there is nothing to rename them from.
//
// YEAR IS A JSON NUMBER HERE, NOT A STRING. governance.go and
// statecapacity.go both read the World Bank's `date` as a quoted string
// ("2019"). UIS's `year` is bare JSON 2019 — decoding it into a string
// field fails silently different ways depending on the decoder; smRow
// declares it as int and every series key is built with strconv.Itoa so
// the shared govTrim/latestOf helpers, which expect string-keyed year
// maps, still work unchanged.
//
// MAGNITUDE "NIL" IS A REPORTED ZERO, NOT A MISSING VALUE. A handful of
// records carry `"magnitude":"NIL"` alongside `"value":0` — UIS's way of
// flagging a genuine negligible/zero count rather than omitting the
// country-year outright. `value` is still typed as a pointer here anyway,
// matching the rest of the package, because a future release that starts
// sending true JSON nulls should not be trusted to keep not doing that.
//
// VINTAGES ARE RAGGED, THE WAY STATE_CAPACITY'S ARE AND WGI'S ARE NOT.
// UIS compiles this from national reporting, not one synchronised annual
// release: as of this release the newest year anywhere is 2025 (a
// handful of early reporters), the bulk sits at 2023-2024, and a tail
// reports nothing more recent than 2022 or earlier. The stale window is
// three years rather than governance/state_capacity's two, because
// education ministries report on a slower and less consistent cycle than
// central banks, and a two-year window would have quietly dropped a
// large share of otherwise-current countries.
const smDataURL = "https://api.uis.unesco.org/api/public/data/indicators?indicator=%s&geoUnitType=NATIONAL&start=%d&end=%d"

const (
	smInbound     = "26637"        // Total inbound internationally mobile students, both sexes (number)
	smOutbound    = "OE.5T8.40510" // Total outbound internationally mobile tertiary students studying abroad, all countries, both sexes (UIS estimate) (number)
	smInboundRate = "MSEP.5T8"     // Inbound mobility rate, both sexes (UIS estimate) (%)

	smCacheFile = "uis-student-mobility.json"
	// Twenty hours, under the 24 h interval, so a poll landing exactly a
	// day after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL. Same reasoning as governance.go.
	smCacheTTL = 20 * time.Hour
	// A decade of series is what the sparkline is for; the request asks
	// for two years more so the window is full even months after a new
	// vintage is published, then the record is trimmed to ten years
	// counted back from the newest year in the file.
	smSeriesYears = 10
	// See the header note on ragged vintages for why this is three, not
	// the two governance.go and statecapacity.go use.
	smStaleYears = 3
)

// The two companions, in the order they appear as properties. The prop
// name is also the key of the record's companion series, matching
// governance.go and statecapacity.go's convention.
var smCompanions = []struct{ code, prop string }{
	{smOutbound, "outbound_students"},
	{smInboundRate, "inbound_mobility_rate_pct"},
}

// The five territories UIS reports on that the World Bank's country table
// does not carry under any code — see the header note.
var smTerritoryNames = map[string]string{
	"AIA": "Anguilla",
	"COK": "Cook Islands",
	"MSR": "Montserrat",
	"NIU": "Niue",
	"TKL": "Tokelau",
}

type StudentMobility struct {
	client *http.Client
	geo    *geocoder
}

func NewStudentMobility() *StudentMobility {
	return &StudentMobility{
		client: NewClient(30 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (s *StudentMobility) Name() string { return "student_mobility" }

// Published roughly annually per country; the poll is daily so a new
// vintage is picked up within a day, and so whatever a network blip left
// unplaced gets a second pass at the geocoder.
func (s *StudentMobility) Interval() time.Duration { return 24 * time.Hour }

// Ten minutes, matching governance.go and statecapacity.go: the shared
// country table those two sources prime usually means this one costs
// nothing at the geocoder, but a cold start with nothing cached yet is
// still ~150 Nominatim requests at one a second, and the budget has to
// cover that worst case, not the common one.
func (s *StudentMobility) Timeout() time.Duration { return 10 * time.Minute }

// smRow is one country-year of one indicator as the API returns it.
//
// Year is a bare JSON number here, unlike the World Bank's quoted `date`
// string that governance.go and statecapacity.go decode — see the header
// note. Value is a pointer for the same "missing must not read as zero"
// reason as those two sources, though in practice UIS appears to omit the
// row entirely rather than send a null.
type smRow struct {
	GeoUnit string   `json:"geoUnit"`
	Year    int      `json:"year"`
	Value   *float64 `json:"value"`
}

type smRecord struct {
	ISO    string             `json:"iso"`
	Name   string             `json:"name"`
	Series map[string]float64 `json:"series"` // inbound students, year -> number
	// Companions as year -> value under their prop name, so "latest" can
	// be found per indicator the same way governance.go and
	// statecapacity.go do it.
	Companions map[string]map[string]float64 `json:"companions,omitempty"`
}

func (s *StudentMobility) Fetch(ctx context.Context) ([]Point, error) {
	var records []smRecord
	if err := cachedJSON("student_mobility", smCacheFile, smCacheTTL, func() ([]byte, error) {
		recs, err := s.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("student_mobility: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, year := latestOf(r.Series)
		if year == "" {
			continue
		}
		id := "country-name:" + strings.ToLower(r.Name)
		loc, ok := s.geo.lookup(id)
		if !ok {
			loc, ok = s.geo.resolve(ctx, id, r.Name, "")
		}
		if !ok {
			slog.Warn("student_mobility: country could not be placed", "country", r.Name)
			continue
		}

		inbound := int64(math.Round(value))
		props := map[string]any{
			"country":          r.Name,
			"inbound_students": inbound,
			"mobility_band":    smBand(inbound),
			"year":             year,
			"series":           r.Series,
			"series_unit":      "internationally mobile students, inbound (number)",
			"precision":        "country",
		}
		for _, c := range smCompanions {
			v, y := latestOf(r.Companions[c.prop])
			if y == "" {
				continue
			}
			if c.prop == "inbound_mobility_rate_pct" { // a percentage, not a headcount
				props[c.prop] = govRound(v)
			} else {
				props[c.prop] = int64(math.Round(v))
			}
			props[c.prop+"_year"] = y
		}

		points = append(points, Point{
			ID:    "sm-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %s inbound students (%s)", r.Name, commaInt(inbound), year),
			Time:  now,
			Props: props,
		})
	}
	s.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("student_mobility: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect fetches the country name table, the headline inbound indicator
// and the two companions, and reduces them to one record per country.
func (s *StudentMobility) collect(ctx context.Context) ([]smRecord, error) {
	names, err := s.countryNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("country names: %w", err)
	}

	to := time.Now().UTC().Year()
	from := to - smSeriesYears - 1

	rows, err := s.indicator(ctx, smInbound, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", smInbound, err)
	}
	byISO := map[string]*smRecord{}
	newest := 0
	for _, row := range rows {
		if row.Value == nil || row.GeoUnit == "" {
			continue
		}
		name, ok := names[row.GeoUnit]
		if !ok {
			// Neither the Bank's table nor the territory map knows this
			// code. geoUnitType=NATIONAL is trusted to have kept
			// aggregates out already (see header note and the live
			// test), so in practice this is a territory smTerritoryNames
			// has not met yet rather than a leak — but either way, a
			// country with no name cannot be labelled or geocoded.
			slog.Warn("student_mobility: unnamed geo unit dropped", "geoUnit", row.GeoUnit)
			continue
		}
		rec := byISO[row.GeoUnit]
		if rec == nil {
			rec = &smRecord{ISO: row.GeoUnit, Name: name, Series: map[string]float64{}}
			byISO[row.GeoUnit] = rec
		}
		rec.Series[strconv.Itoa(row.Year)] = *row.Value
		if row.Year > newest {
			newest = row.Year
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("%s: no country-years with a value in %d rows — has the code been renamed?", smInbound, len(rows))
	}

	// The companions are optional: a country with no outbound figure is
	// still on the map, and a failed companion request costs one
	// property, not the layer. Only the headline can fail the poll.
	for _, c := range smCompanions {
		rows, err := s.indicator(ctx, c.code, from, to)
		if err != nil {
			slog.Warn("student_mobility: companion unavailable", "indicator", c.code, "err", err)
			continue
		}
		for _, row := range rows {
			if row.Value == nil || row.GeoUnit == "" {
				continue
			}
			rec := byISO[row.GeoUnit]
			if rec == nil {
				continue // a companion for a country with no inbound figure has nothing to attach to
			}
			if rec.Companions == nil {
				rec.Companions = map[string]map[string]float64{}
			}
			if rec.Companions[c.prop] == nil {
				rec.Companions[c.prop] = map[string]float64{}
			}
			rec.Companions[c.prop][strconv.Itoa(row.Year)] = *row.Value
		}
	}

	// Trim every series to the decade ending at the newest year in the
	// file, and drop countries whose newest figure is older than the
	// stale window.
	floor := strconv.Itoa(newest - smSeriesYears + 1)
	stale := strconv.Itoa(newest - smStaleYears)
	out := make([]smRecord, 0, len(byISO))
	for _, r := range byISO {
		govTrim(r.Series, floor)
		for _, comp := range r.Companions {
			govTrim(comp, floor)
		}
		if _, latest := latestOf(r.Series); latest == "" || latest < stale {
			continue
		}
		out = append(out, *r)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("every one of %d countries is stale against %d", len(byISO), newest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// countryNames returns ISO3 -> country name for every real country in the
// World Bank's table (the same wbCountriesURL governance.go and
// statecapacity.go use), plus the five territories the Bank does not
// carry at all. See the header note for why UIS needs this at all: its
// own response carries no name, only the bare code.
func (s *StudentMobility) countryNames(ctx context.Context) (map[string]string, error) {
	b, err := getBody(ctx, s.client, wbCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil || len(out) < 2 {
		return nil, fmt.Errorf("decode %d bytes: not a [meta, data] pair", len(b))
	}
	var countries []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Region struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	if err := json.Unmarshal(out[1], &countries); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}

	names := map[string]string{}
	n := 0
	for _, c := range countries {
		// Aggregates (region.id == "NA": regions, income groups, lending
		// categories, the World) are excluded here rather than merely
		// skipped downstream, so a UIS code that ever matched one of
		// them — WLD, ARB, and so on — would find no name and get
		// dropped with a warning instead of silently being drawn as a
		// country. Same test governance.go's aggregates() uses.
		if c.Region.ID == "NA" || c.ID == "" {
			continue
		}
		n++
		names[c.ID] = govName(c.Name)
	}
	// The table has never had fewer than 150 real countries; a handful
	// would mean the shape or the region field has moved.
	if n < 150 {
		return nil, fmt.Errorf("only %d countries in %d rows — the region field has moved", n, len(countries))
	}
	for iso, name := range smTerritoryNames {
		if _, ok := names[iso]; !ok {
			names[iso] = name
		}
	}
	return names, nil
}

// indicator fetches one UIS series for every NATIONAL geo unit over a
// year range.
//
// Unlike the World Bank's [metadata, rows] pair, this is a plain object
// with a `records` array — and unlike WDI's one-element array holding an
// error message on an unknown code, an unrecognised UIS indicator answers
// HTTP 200 with an EMPTY records array and no error field at all. There
// is nothing louder to check here than the row count itself; the caller's
// "no country-years with a value" error on the headline is what catches a
// renamed or retired code.
func (s *StudentMobility) indicator(ctx context.Context, code string, from, to int) ([]smRow, error) {
	b, err := getBody(ctx, s.client, fmt.Sprintf(smDataURL, code, from, to), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Records []smRow `json:"records"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	return out.Records, nil
}

// smBand is the category the layer colours by, on the inbound headcount:
// a hub hosts more foreign students than most countries have university
// students at all; a regional draw is a meaningful destination without
// being a world capital of it.
func smBand(inbound int64) string {
	switch {
	case inbound >= 100_000:
		return "hub"
	case inbound >= 20_000:
		return "regional"
	}
	return "minor"
}

// commaInt renders a count the way the label wants it: 438260 as
// "438,260". The one precedent in this package, unhcr.go's humanCount,
// rounds to "1.2 M" instead — right for a marker that is one of
// thousands on screen at once, wrong here where the country mark IS the
// number and rounding it away would understate exactly the point of a
// hub/regional/minor band.
func commaInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}
