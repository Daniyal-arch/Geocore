package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// World Development Indicators — state capacity: can the state pay its
// bills, and how much room does it have?
//
// Five figures per country per year from the World Bank's WDI database, of
// which one is the headline: TOTAL RESERVES IN MONTHS OF IMPORTS. How long
// the central bank could keep paying for what the country buys abroad if
// every other inflow stopped. The IMF's rule of thumb is three months; a
// country below it is a country whose next fuel or wheat shipment depends on
// somebody else's goodwill, and the sovereign-default, food-price and
// unrest stories of this decade — Sri Lanka at 1.1 months in 2022, Pakistan
// at 1.4 the same year, Egypt at 3.3 — are all countries that crossed or
// grazed that line first. The other four ride along as properties, each
// with the year it was last published: consumer-price inflation (annual %),
// remittances received (% of GDP: how much of the economy is diaspora
// money), military expenditure (% of GDP) and population growth (annual %).
// Annual, so the layer is context rather than alarm. Country-level by
// nature; the mark goes on the country and says so.
//
// THE VINTAGES ARE RAGGED, UNLIKE THE WGI. Governance is published in one
// annual release so every country shares the newest year. Reserves are
// compiled from central-bank reporting and arrive country by country: as of
// autumn 2026 the file's newest year is 2025 with eighty-seven countries in
// it, sixty-three end at 2024, ten at 2023, and a tail of thirteen last
// reported anywhere between 2014 and 2022. That tail is dropped, not
// because the numbers are wrong but because they are about a different
// country: Afghanistan's last figure is 16.6 months in 2020, the year before
// the central bank's assets were frozen abroad, and drawing it today would
// say the opposite of the truth. The same rule is applied per companion,
// against that companion's own newest year: Venezuela's last inflation
// figure is 255% in 2016, and it does not get to sit on a 2026 map.
//
// THE CRITICAL BAND IS HALF EUROZONE. Luxembourg, Ireland, Malta, Belgium
// and their neighbours hold almost no reserves of their own because the ECB
// holds them, and the Bank reports what each national central bank holds:
// 0.06 months for Luxembourg. They are not about to default. The band is a
// property of the number and the number is what the Bank publishes; the
// layer carries the country and leaves the reading to the viewer. A
// currency-union flag would be the fix if it ever matters.
//
// THE AGGREGATES COME IN TWO SHAPES. A WDI indicator asked for `country/all`
// answers with 265 entities, of which 48 are the Bank's regions, income
// groups and lending categories. Most carry a real-looking alpha-3 (AFE,
// HIC, WLD) and are caught by the country table, exactly as governance.go
// does it. The income-group ones (XD "High income" and friends) carry an
// alpha-2 `country.id` and an EMPTY `countryiso3code`; the table's iso2Code
// column catches those. No real country in WDI has a blank code — the
// territories that do (Taiwan, Jersey) exist only in the WGI source — so a
// blank alpha-3 that somehow survives the table is dropped as well.
//
// Keyless. Five requests a day — one per indicator, each ~700 KB — plus the
// country table for the aggregate filter, cached for twenty hours.
const scapURL = "https://api.worldbank.org/v2/country/all/indicator/%s?format=json&per_page=20000&date=%d:%d"

// The country table is the only reliable way to tell an aggregate from a
// country: data endpoints return regions, income groups and lending
// categories in the same shape as countries, with an ISO3-looking code and
// a `region` of "NA".
const scapCountriesURL = "https://api.worldbank.org/v2/country?format=json&per_page=400"

const (
	scapReserves = "FI.RES.TOTL.MO"

	scapCacheFile = "wdi-state-capacity.json"
	// Twenty hours, under the 24 h interval, so a poll that lands exactly a
	// day after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL.
	scapCacheTTL = 20 * time.Hour
	// A decade of series is what the sparkline is for. The request asks for
	// two years more so the window is full even in the months after a new
	// year is published, and the record is then trimmed to ten years counted
	// back from the newest year in the file.
	scapSeriesYears = 10
	// A country whose last figure is older than this, counted from the
	// newest year in the file, is dropped — see the vintage note above.
	scapStaleYears = 2
)

// The four companions, in the order they appear as properties. The prop name
// is the key of the record's companion series too, so the cache file reads as
// the layer does; the year the shown value comes from is carried as
// `<prop>_year`, because the companions' vintages differ from the headline's
// and from each other's.
var scapCompanions = []struct{ code, prop string }{
	{"FP.CPI.TOTL.ZG", "inflation"},
	{"BX.TRF.PWKR.DT.GD.ZS", "remittances_pct_gdp"},
	{"MS.MIL.XPND.GD.ZS", "military_pct_gdp"},
	{"SP.POP.GROW", "population_growth"},
}

type StateCapacity struct {
	client *http.Client
	geo    *geocoder
}

func NewStateCapacity() *StateCapacity {
	return &StateCapacity{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (s *StateCapacity) Name() string { return "state_capacity" }

// The data is published once a year per country; the poll is daily so a new
// vintage is picked up within a day of appearing, and so that whatever a
// network blip left unplaced gets a second pass at the geocoder.
func (s *StateCapacity) Interval() time.Duration { return 24 * time.Hour }

// The API is slow — ten to fifteen seconds per indicator on a good day — and
// the first run geocodes whatever countries the shared table has not already
// met, at one Nominatim request a second. Governance, displacement and food
// have usually placed nearly all of them.
func (s *StateCapacity) Timeout() time.Duration { return 10 * time.Minute }

// scapRow is one country-year of one indicator as the API returns it.
//
// `value` is null for a year the country has not reported, and there are
// more of those than values in every indicator but population; a pointer
// keeps "missing" distinct from "zero", which for inflation is a real value.
type scapRow struct {
	Country struct {
		ID   string `json:"id"`
		Name string `json:"value"`
	} `json:"country"`
	ISO3  string   `json:"countryiso3code"`
	Date  string   `json:"date"`
	Value *float64 `json:"value"`
}

type scapRecord struct {
	ISO    string             `json:"iso"`
	Name   string             `json:"name"`
	Series map[string]float64 `json:"series"` // reserves, year -> months of imports
	// Companions as year -> value under their prop name, so "latest" can be
	// found per indicator: coverage and vintage differ between the five.
	Companions map[string]map[string]float64 `json:"companions,omitempty"`
}

func (s *StateCapacity) Fetch(ctx context.Context) ([]Point, error) {
	var records []scapRecord
	if err := cachedJSON("state_capacity", scapCacheFile, scapCacheTTL, func() ([]byte, error) {
		recs, err := s.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("state_capacity: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, year := latestOf(r.Series)
		if year == "" {
			continue
		}
		// govName turns "Egypt, Arab Rep." into "Egypt": same Bank, same
		// statistical names, same gazetteer on the other side.
		name := govName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := s.geo.lookup(id)
		if !ok {
			loc, ok = s.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("state_capacity: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"country":        name,
			"reserve_months": govRound(value),
			"reserve_band":   scapBand(value),
			"year":           year,
			"series":         r.Series,
			"series_unit":    "total reserves in months of imports",
			"precision":      "country",
		}
		for _, c := range scapCompanions {
			if v, y := latestOf(r.Companions[c.prop]); y != "" {
				props[c.prop] = govRound(v)
				props[c.prop+"_year"] = y
			}
		}
		points = append(points, Point{
			ID:    "scap-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %.1f months of import cover (%s)", name, value, year),
			Time:  now,
			Props: props,
		})
	}
	s.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("state_capacity: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect fetches the country table, the headline indicator and the four
// companions, and reduces them to one record per country.
func (s *StateCapacity) collect(ctx context.Context) ([]scapRecord, error) {
	aggregates, err := s.aggregates(ctx)
	if err != nil {
		return nil, fmt.Errorf("country table: %w", err)
	}

	to := time.Now().UTC().Year()
	from := to - scapSeriesYears - 1

	rows, err := s.indicator(ctx, scapReserves, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", scapReserves, err)
	}
	byISO := map[string]*scapRecord{}
	newest := 0
	for _, row := range rows {
		year, ok := scapKey(row, aggregates)
		if !ok {
			continue
		}
		rec := byISO[row.ISO3]
		if rec == nil {
			rec = &scapRecord{ISO: row.ISO3, Name: row.Country.Name, Series: map[string]float64{}}
			byISO[row.ISO3] = rec
		}
		rec.Series[row.Date] = *row.Value
		if year > newest {
			newest = year
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("%s: no country-years with a value in %d rows — has the code been renamed?", scapReserves, len(rows))
	}

	// The companions are optional: a country with no military figure is
	// still on the map, and an indicator whose request failed costs one
	// property, not the layer. The headline is the only thing that can fail
	// the poll. Each companion is trimmed to the headline's decade and then
	// staled against its OWN newest year, because SIPRI's military figures
	// run a year behind the price indices and would otherwise be judged by
	// the wrong calendar.
	floor := strconv.Itoa(newest - scapSeriesYears + 1)
	for _, c := range scapCompanions {
		rows, err := s.indicator(ctx, c.code, from, to)
		if err != nil {
			slog.Warn("state_capacity: companion unavailable", "indicator", c.code, "err", err)
			continue
		}
		series := map[string]map[string]float64{}
		cNewest := 0
		for _, row := range rows {
			year, ok := scapKey(row, aggregates)
			if !ok {
				continue
			}
			if byISO[row.ISO3] == nil {
				continue // a companion for a country with no reserves figure has nothing to attach to
			}
			if series[row.ISO3] == nil {
				series[row.ISO3] = map[string]float64{}
			}
			series[row.ISO3][row.Date] = *row.Value
			if year > cNewest {
				cNewest = year
			}
		}
		cStale := strconv.Itoa(cNewest - scapStaleYears)
		for iso, ser := range series {
			govTrim(ser, floor)
			if _, latest := latestOf(ser); latest == "" || latest < cStale {
				continue
			}
			rec := byISO[iso]
			if rec.Companions == nil {
				rec.Companions = map[string]map[string]float64{}
			}
			rec.Companions[c.prop] = ser
		}
	}

	// Trim the headline to the decade ending at the newest year in the file,
	// and drop countries that have stopped reporting.
	stale := strconv.Itoa(newest - scapStaleYears)
	out := make([]scapRecord, 0, len(byISO))
	for _, r := range byISO {
		govTrim(r.Series, floor)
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

// scapKey decides whether a row is a country-year worth keeping. It drops
// null values, aggregates by either of their ids, blank-code rows (which in
// WDI are only ever income-group aggregates — see the header) and rows whose
// year does not parse.
func scapKey(row scapRow, aggregates map[string]bool) (year int, ok bool) {
	if row.Value == nil || row.ISO3 == "" || row.Country.Name == "" {
		return 0, false
	}
	if aggregates[row.ISO3] || aggregates[row.Country.ID] {
		return 0, false
	}
	y, err := strconv.Atoi(row.Date)
	if err != nil {
		return 0, false
	}
	return y, true
}

// aggregates returns every id — three-letter and two-letter — the Bank's
// country table marks as a grouping rather than a country. Aggregates have
// `region.id` of "NA"; countries have a real region. Seventy-eight of them
// in a table of 295 as of 2026. Copied from governance.go, which explains
// the two-id form: the income-group aggregates only carry the alpha-2.
func (s *StateCapacity) aggregates(ctx context.Context) (map[string]bool, error) {
	b, err := getBody(ctx, s.client, scapCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil || len(out) < 2 {
		return nil, fmt.Errorf("decode %d bytes: not a [meta, data] pair", len(b))
	}
	var countries []struct {
		ID     string `json:"id"`
		ISO2   string `json:"iso2Code"`
		Region struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	if err := json.Unmarshal(out[1], &countries); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}
	agg := map[string]bool{}
	n := 0
	for _, c := range countries {
		if c.Region.ID != "NA" {
			continue
		}
		n++
		agg[c.ID] = true
		agg[c.ISO2] = true
	}
	// A blank id must never be in the set: scapKey drops blank codes on its
	// own, and a blank key here would make the set's meaning depend on that.
	delete(agg, "")
	// The table has never had fewer than seventy; a handful means the shape
	// changed and nothing would be filtered.
	if n < 40 {
		return nil, fmt.Errorf("only %d aggregates in %d countries — the region field has moved", n, len(countries))
	}
	return agg, nil
}

// indicator fetches one WDI series for every country over a year range.
//
// The response is a two-element array — [metadata, rows] — rather than an
// object, and on an unknown indicator code it is a ONE-element array holding
// an error message, still with HTTP 200. Both shapes are handled: the second
// is reported as the error it is.
func (s *StateCapacity) indicator(ctx context.Context, code string, from, to int) ([]scapRow, error) {
	b, err := getBody(ctx, s.client, fmt.Sprintf(scapURL, code, from, to), nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(out) < 2 {
		return nil, fmt.Errorf("no data array: %s", strings.TrimSpace(string(b[:min(len(b), 200)])))
	}
	var meta struct {
		Pages int `json:"pages"`
	}
	_ = json.Unmarshal(out[0], &meta)
	if meta.Pages > 1 {
		// 265 entities × 12 years is 3,180 rows against a page of 20,000. If
		// this ever trips the API has changed its ceiling, and silently
		// serving page one would lose every country after the letter M.
		return nil, fmt.Errorf("result paginated (%d pages) — per_page ceiling has dropped", meta.Pages)
	}
	var rows []scapRow
	if err := json.Unmarshal(out[1], &rows); err != nil {
		return nil, fmt.Errorf("decode rows: %w", err)
	}
	return rows, nil
}

// scapBand is the category the layer colours by. Three months of imports is
// the IMF's traditional adequacy line and the one every crisis story quotes;
// six is where a country has room to absorb a shock without a programme.
func scapBand(months float64) string {
	switch {
	case months < 3:
		return "critical"
	case months < 6:
		return "thin"
	}
	return "adequate"
}
