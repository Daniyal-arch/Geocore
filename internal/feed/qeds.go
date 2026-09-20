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

// World Bank Quarterly External Debt Statistics (QEDS) — the same external
// debt aggregate debt.go publishes annually, but on the cadence that
// actually matters when a country is under refinancing pressure: every
// three months instead of once a year, with a current-versus-short-term
// split IDS's annual figure does not carry at all.
//
// One number is the headline: the gross external debt position, all
// sectors, all maturities, in current US dollars — the same concept
// debt.go's DT.DOD.DECT.CD (WDI/IDS) reports, but sourced from the IMF and
// World Bank's quarterly SDDS collection instead of the annual Debtor
// Reporting System, and consequently newer by up to three quarters at any
// given moment. Alongside it, where the reporter breaks it out: the
// SHORT-TERM share — remaining maturity of one year or less — the piece
// that has to be rolled over or repaid before the next data point even
// arrives. A country with 45% of its external debt due inside a year is
// exposed to whatever happens to rates and market access between now and
// then in a way a country at 10% is not, and the annual IDS figures this
// file's sibling publishes cannot say that at all: IDS carries no maturity
// breakdown by quarter, or at all.
//
// COVERAGE IS THE TRAP THIS LAYER MUST DOCUMENT AND CANNOT FIX. Quarterly
// reporting to the IMF/World Bank's SDDS is a standard a country opts into —
// a live pull placed a bit under 120 of them, after the staleness filter
// below drops reporters who have gone quiet — weighted hard toward the
// OECD, the EU accession states and the larger emerging markets that borrow
// in dollars and euros. A country absent from this layer is not debt-free —
// it may be Chad, or Yemen, or North Korea — it has simply not signed up to
// publish this figure on this schedule. debt.go's annual IDS figure, by
// contrast, covers the ~120 low- and middle-income Debtor Reporting System
// countries and is the layer to check for exactly the states quarterly
// reporting leaves out (neither COD nor COG — either Congo — nor Venezuela
// report to QEDS at all, confirmed empty in a live pull; the overlap between
// the two layers' country sets is small). The two sources are
// complementary, not redundant, and one's absence is not news about the
// other's countries.
//
// PARTICIPATION CAN LAPSE MID-SERIES, NOT JUST BE ABSENT FROM THE START. A
// live pull found Nigeria with exactly one published quarter — 2013Q1 — and
// nothing since; Afghanistan stops cleanly at 2021Q1. Both would otherwise
// surface as "the latest external debt position" over a decade stale.
// qedsStaleQuarters exists to drop a reporter whose newest quarter trails
// the dataset's own newest by more than two years, rather than trust every
// row that happens to have a non-null value.
//
// CONFIDENTIALITY SUPPRESSES CELLS, NOT COUNTRIES. A reporter can publish
// its total position for a quarter and withhold the short-term breakdown
// for that same quarter — commercially sensitive for a handful of large
// borrowers, or simply not yet reconciled — which is why short_term_share
// is computed only when the short-term series actually has a value and left
// silently absent otherwise rather than guessed at. debt_band falls back to
// the quarter-on-quarter change in the total when the split is missing, so
// a country is never left without a category just because it declines to
// report its maturity structure.
//
// source=22 IS THE SDDS COLLECTION, DELIBERATELY, NOT 23. The API carries
// two near-identical sources for this dataset: 22, "Quarterly External Debt
// Statistics SDDS", and 23, the GDDS variant for countries on the looser
// General Data Dissemination System standard. SDDS is the one the Bank's
// own QEDS table and the eighty-country participation figure above both
// mean; the GDDS twin sits underneath it as a smaller, less consistently
// updated set, and mixing the two would silently change which quarter
// counts as "latest" for a country that reports to both.
//
// THE ENVELOPE, THE AGGREGATE FILTER, THE COUNTRY NAMES AND THE GEOCODER
// KEY ARE ALL REUSED FROM SOURCES THAT SOLVED THEM FIRST, RATHER THAN
// REBUILT. The response shape is [metadata, rows] on success and a
// one-element array reading "The indicator was not found..." on a bad code
// at HTTP 200 — debt.go's debtEnvelopeError decodes both, and is used here
// unchanged. This asks the same country/all/indicator endpoint WDI does,
// just with an extra source= parameter, so it carries the same regions,
// income groups and lending categories mixed into the country list — the
// Euro area (EMU) reports a debt position exactly like a member state would
// — and debt.go's debtCountriesURL is reused to filter them rather than
// fetched a second time under a name of its own. Country names come off
// the same master reference table WGI uses, including the one rename this
// file's headline example needs — "Turkiye" arrives with no diacritic and
// governance.go's govRenames already turns it into "Türkiye" — so qedsName
// below calls govName rather than re-deriving the table. The geocoder key
// is debt.go's debtGeoID, unchanged, because QEDS hits the exact trap it
// was written for: Georgia the country is a QEDS reporter, and the shared
// gazetteer already has an unqualified "Georgia" pointing at the US state.
//
// COUNTRYISO3CODE IS ALWAYS EMPTY ON THIS SOURCE. WDI and IDS both populate
// it; every one of the roughly 14,700 rows a five-year QEDS window returns
// carries "". country.id is the alpha-3 code instead, and reading
// countryiso3code here — the field debt.go's own debtRow reads for exactly
// this purpose on WDI — would silently produce zero countries: nothing
// errors, the layer is simply empty, the same failure shape governance.go
// hit when the WGI indicator codes were renamed out from under it.
//
// Keyless. Two requests a day, ~14,700 rows each, cached as the reduced
// per-country records.
const qedsURL = "https://api.worldbank.org/v2/country/all/indicator/%s?format=json&per_page=20000&source=22&date=%d:%d"

const (
	// Gross external debt position, all sectors, all maturities, all
	// instruments, USD — the headline stock.
	qedsIndTotal = "DT.DOD.DECT.CD.AR.US"
	// Gross external debt position, all sectors, SHORT-TERM (remaining
	// maturity one year or less), all instruments, USD — the refinancing
	// slice. Optional: many reporters omit it for some or all quarters.
	qedsIndShortTerm = "DT.DOD.DSTC.CD.US"
)

const (
	qedsCacheFile = "quarterly-debt.json"
	// Twenty hours, under the 24 h interval, for the same reason debt.go and
	// governance.go both pick it: a poll landing exactly a day after the
	// last one refreshes rather than finding a cache a few milliseconds
	// inside its TTL.
	qedsCacheTTL = 20 * time.Hour
	// The date=from:to parameter is REQUESTED but, on live evidence, NOT
	// ENFORCED for this source: a run asking for 2021:2026 still got back
	// Afghanistan's series starting 2018Q2 and Nigeria's sole clean point at
	// 2013Q1. Source 22 appears to ignore the range and answer with a
	// reporter's entire published history regardless of what is asked for.
	// The value is kept and sent anyway — it costs nothing and may start
	// working — but nothing downstream depends on it: qedsTrim, not this
	// parameter, is what actually bounds the series to twelve quarters, and
	// the value below is chosen for a plausible lower edge, not a payload
	// budget.
	qedsFetchYears = 5
	// The series property is a trailing twelve quarters: three years, long
	// enough to show a build-up rather than a single print.
	qedsSeriesQuarters = 12
	// A reporter whose newest quarter trails the dataset's own newest by
	// more than this has stopped submitting to SDDS in any practical sense.
	// Nigeria is the case this constant exists for: one published quarter,
	// 2013Q1, and nothing since — found live, not hypothesised. Showing it
	// as "the latest external debt position" thirteen years on would be
	// wrong in a way silence is not; two years of quarters (eight of them)
	// is the same margin governance.go's govStaleYears gives an annual
	// series, scaled to this one's cadence.
	qedsStaleQuarters = 8
)

type QuarterlyDebt struct {
	client *http.Client
	geo    *geocoder
}

func NewQuarterlyDebt() *QuarterlyDebt {
	return &QuarterlyDebt{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (q *QuarterlyDebt) Name() string { return "quarterly_debt" }

// QEDS is published a quarter in arrears with periodic revisions to recent
// vintages. Daily is enough to notice a new quarter within a day of release
// and costs nothing on the roughly ninety days in between.
func (q *QuarterlyDebt) Interval() time.Duration { return 24 * time.Hour }

// Two downloads — the total position and the short-term component, each
// ~14,700 rows across every country and aggregate the Bank carries for a
// five-year quarterly window — plus the country table for the aggregate
// filter, and then a cold run geocodes whatever the shared table has not
// already met, at one Nominatim request a second. QEDS's own reporter list
// is short (~80), so that tail is cheap even on the first run.
func (q *QuarterlyDebt) Timeout() time.Duration { return 8 * time.Minute }

// qedsRecord is what survives the two downloads: one reporting country, the
// total position series and, where the reporter publishes it, the
// short-term series — both quarter -> USD.
type qedsRecord struct {
	ISO  string `json:"iso"`  // alpha-3, the id
	Name string `json:"name"` // World Bank statistical name

	Total     map[string]float64 `json:"total"`                // the series
	ShortTerm map[string]float64 `json:"short_term,omitempty"` // optional: confidentiality and partial SDDS reporting both leave this thin
}

func (q *QuarterlyDebt) Fetch(ctx context.Context) ([]Point, error) {
	var records []qedsRecord
	if err := cachedJSON("quarterly_debt", qedsCacheFile, qedsCacheTTL, func() ([]byte, error) {
		recs, err := q.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("quarterly_debt: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, quarter := latestOf(r.Total)
		if quarter == "" {
			continue
		}
		name := qedsName(r.Name)
		id := debtGeoID(r.ISO, name) // reused: the Georgia-vs-US-state trap applies here too
		loc, ok := q.geo.lookup(id)
		if !ok {
			loc, ok = q.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("quarterly_debt: country could not be placed", "country", r.Name)
			continue
		}

		props := map[string]any{
			"country":           name,
			"iso3":              r.ISO,
			"external_debt_usd": value,
			"quarter":           quarter,
			"series":            r.Total,
			"series_unit":       "gross external debt position, all sectors, current US$",
			"precision":         "country",
		}

		// The band is computed one of two ways, and every point gets one:
		// on the short-term share when the reporter publishes that split
		// for a quarter close enough to the headline to mean something, or
		// on the quarter-on-quarter change in the total when it does not.
		// Which one fired is visible from which of short_term_share or
		// change_qoq_pct is present.
		var band string
		if stValue, stQuarter := latestOf(r.ShortTerm); stQuarter != "" && value > 0 {
			share := stValue / value * 100
			props["short_term_share"] = qedsRound1(share)
			if stQuarter != quarter {
				// The two series are not always reconciled to the same
				// quarter; the share is still the best available reading,
				// but which vintage it came from is worth keeping.
				props["short_term_quarter"] = stQuarter
			}
			band = qedsShareBand(share)
		} else if change, ok := qedsQoQChange(r.Total, quarter); ok {
			props["change_qoq_pct"] = qedsRound1(change)
			band = qedsChangeBand(change)
		} else {
			// Neither a short-term split nor a prior quarter to compare
			// against — a reporter's first-ever published quarter, or one
			// preceded by a confidentiality gap. "flat" is the neutral
			// member of the change vocabulary and does not invent a signal
			// that is not there.
			band = "flat"
		}
		props["debt_band"] = band

		points = append(points, Point{
			ID:    "qeds-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %s external debt (%s)", name, qedsMoney(value), quarter),
			Time:  now,
			Props: props,
		})
	}
	q.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("quarterly_debt: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect makes the two indicator requests and reduces them to one record
// per reporting country. Unlike debt.go's creditor breakdown, a failed
// short-term request does not fail the whole poll: nothing downstream is
// COMPUTED from it against another figure that would then disagree, it is
// only ever read on its own, so a missing short-term series costs the
// refinancing signal for this run, not the layer.
func (q *QuarterlyDebt) collect(ctx context.Context) ([]qedsRecord, error) {
	aggregates, err := q.aggregates(ctx)
	if err != nil {
		return nil, fmt.Errorf("country list: %w", err)
	}
	to := time.Now().UTC().Year()
	from := to - qedsFetchYears

	totalRows, err := q.indicator(ctx, qedsIndTotal, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", qedsIndTotal, err)
	}
	byISO := map[string]*qedsRecord{}
	newestQuarter := ""
	for _, row := range totalRows {
		// Aggregates are matched on country.id (alpha-3) because
		// countryiso3code is empty on this source — see the file doc.
		if row.Value == nil || row.Country.ID == "" || aggregates[row.Country.ID] {
			continue
		}
		rec := byISO[row.Country.ID]
		if rec == nil {
			rec = &qedsRecord{ISO: row.Country.ID, Name: row.Country.Value, Total: map[string]float64{}}
			byISO[row.Country.ID] = rec
		}
		rec.Total[row.Date] = *row.Value
		if row.Date > newestQuarter {
			newestQuarter = row.Date
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("no countries in %s", qedsIndTotal)
	}

	stRows, err := q.indicator(ctx, qedsIndShortTerm, from, to)
	if err != nil {
		slog.Warn("quarterly_debt: short-term series unavailable", "err", err)
	} else {
		for _, row := range stRows {
			if row.Value == nil || row.Country.ID == "" || aggregates[row.Country.ID] {
				continue
			}
			rec := byISO[row.Country.ID]
			if rec == nil {
				continue // a short-term figure with no total to relate it to
			}
			if rec.ShortTerm == nil {
				rec.ShortTerm = map[string]float64{}
			}
			rec.ShortTerm[row.Date] = *row.Value
		}
	}

	// A country's own newest quarter can trail the dataset's newest by a
	// quarter or two of ordinary lag; qedsStaleQuarters draws the line
	// between that and a reporter that has effectively stopped.
	staleFloor, haveFloor := qedsQuarterBefore(newestQuarter, qedsStaleQuarters)

	out := make([]qedsRecord, 0, len(byISO))
	for _, r := range byISO {
		_, latest := latestOf(r.Total)
		if haveFloor && latest < staleFloor {
			continue
		}
		qedsTrim(r.Total, latest)
		qedsTrim(r.ShortTerm, latest)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// aggregates returns the alpha-3 codes of every "country" in the World
// Bank's list that is a grouping rather than a country. This is the same
// filter debt.go's own aggregates method applies, reusing its URL constant
// and its envelope decoder rather than a copy of either; the row-decoding
// and region.id == "NA" check are repeated because that is the convention
// this package already follows — debt.go, governance.go and
// statecapacity.go each fetch and filter the country list in their own
// file rather than share a method across an interface that does not exist
// for it.
func (q *QuarterlyDebt) aggregates(ctx context.Context) (map[string]bool, error) {
	b, err := getBody(ctx, q.client, debtCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var env []json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(env) < 2 {
		return nil, debtEnvelopeError(env)
	}
	var meta struct {
		Pages int `json:"pages"`
	}
	if err := json.Unmarshal(env[0], &meta); err == nil && meta.Pages > 1 {
		return nil, fmt.Errorf("country list paginated into %d pages; raise per_page", meta.Pages)
	}
	var rows []struct {
		ID     string `json:"id"`
		Region struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	if err := json.Unmarshal(env[1], &rows); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}
	agg := map[string]bool{}
	for _, r := range rows {
		if r.Region.ID == "NA" {
			agg[r.ID] = true
		}
	}
	if len(agg) == 0 {
		return nil, fmt.Errorf("no aggregates among %d countries: the region marker has changed", len(rows))
	}
	return agg, nil
}

// qedsRow is one country-quarter of one QEDS indicator.
//
// TRAP: countryiso3code is always "" on this source — see the file doc.
// country.id carries the alpha-3 code instead and is what collect uses.
type qedsRow struct {
	Country struct {
		ID    string `json:"id"`    // alpha-3 — NOT countryiso3code, which is blank here
		Value string `json:"value"` // World Bank statistical name
	} `json:"country"`
	ISO   string   `json:"countryiso3code"` // kept so a future fix upstream is not silently ignored; always "" today
	Date  string   `json:"date"`            // "2025Q2"
	Value *float64 `json:"value"`
}

// indicator fetches one QEDS indicator for every country and every quarter
// in [from, to]. Same envelope as WDI and IDS — [metadata, rows], a
// one-element array carrying a message on failure — so debtEnvelopeError
// does the decoding here too, unchanged.
func (q *QuarterlyDebt) indicator(ctx context.Context, code string, from, to int) ([]qedsRow, error) {
	b, err := getBody(ctx, q.client, fmt.Sprintf(qedsURL, code, from, to), nil)
	if err != nil {
		return nil, err
	}
	var env []json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(env) < 2 {
		return nil, debtEnvelopeError(env)
	}
	var meta struct {
		Pages int `json:"pages"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(env[0], &meta); err == nil && meta.Pages > 1 {
		return nil, fmt.Errorf("%d rows paginated into %d pages; raise per_page", meta.Total, meta.Pages)
	}
	var rows []qedsRow
	if err := json.Unmarshal(env[1], &rows); err != nil {
		return nil, fmt.Errorf("decode rows: %w", err)
	}
	return rows, nil
}

// qedsName turns the Bank's statistical name into one the gazetteer knows.
// governance.go's govRenames table is reused rather than re-derived: it was
// built against the WGI country list, which covers every QEDS reporter, and
// it already carries the one rename this file's own headline example
// needs — "Turkiye" arrives from the API with no diacritic, and govRenames
// turns it into "Türkiye". A generic comma-strip, the same fallback
// debt.go's debtName applies, catches anything govRenames has not
// enumerated by hand ("Egypt, Arab Rep." confirmed present in a live pull).
func qedsName(s string) string {
	s = govName(s)
	if i := strings.Index(s, ","); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// qedsMoney renders a debt position the way the label needs to read it —
// "$520 bn", not "$519,847,000,000" — at whatever scale the number actually
// falls at, from small reporters in the millions to the largest SDDS
// economies in the trillions.
func qedsMoney(usd float64) string {
	abs := math.Abs(usd)
	switch {
	case abs >= 1e12:
		return fmt.Sprintf("$%.1f tn", usd/1e12)
	case abs >= 1e9:
		return fmt.Sprintf("$%.0f bn", usd/1e9)
	case abs >= 1e6:
		return fmt.Sprintf("$%.0f mn", usd/1e6)
	}
	return fmt.Sprintf("$%.0f", usd)
}

// qedsRound1 is one decimal place, rounding half away from zero and
// flattening −0 to 0. Same bug governance.go's govRound exists to avoid
// (Aruba's five-year change serialised as "-0" the first time it ran) on a
// value just as likely to be negative here — a falling quarter — as WGI's
// five-year change is.
func qedsRound1(v float64) float64 {
	r := math.Round(v*10) / 10
	if r == 0 {
		return 0
	}
	return r
}

// qedsParseQuarter splits "2025Q2" into (2025, 2). Anything else — a stray
// annual key, a malformed date — reports ok=false rather than a wrong
// answer.
func qedsParseQuarter(q string) (year, quarter int, ok bool) {
	parts := strings.SplitN(q, "Q", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	y, err1 := strconv.Atoi(parts[0])
	n, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || n < 1 || n > 4 {
		return 0, 0, false
	}
	return y, n, true
}

// qedsQuarterBefore returns the quarter n steps before q, in the same
// "YYYYQ#" shape the API uses. Every key is the same width — four digits,
// "Q", one digit — which is why plain string comparison sorts these
// quarters chronologically everywhere else in this file; this is the one
// place that needs arithmetic instead, to step across a year boundary.
func qedsQuarterBefore(q string, n int) (string, bool) {
	year, quarter, ok := qedsParseQuarter(q)
	if !ok {
		return "", false
	}
	idx := year*4 + (quarter - 1) - n
	if idx < 0 {
		return "", false
	}
	return fmt.Sprintf("%04dQ%d", idx/4, idx%4+1), true
}

// qedsTrim keeps only the twelve quarters ending at newest, deleting
// anything older so the cached series does not grow without bound as more
// quarters are published. A nil map (a reporter with no short-term series)
// ranges to nothing and is a safe no-op.
func qedsTrim(series map[string]float64, newest string) {
	floor, ok := qedsQuarterBefore(newest, qedsSeriesQuarters-1)
	if !ok {
		return
	}
	for q := range series {
		if q < floor {
			delete(series, q)
		}
	}
}

// qedsQoQChange is the newest quarter's value against the one immediately
// before it, as a percentage change. Absent if there is no adjacent prior
// quarter to compare against — a first-ever print, or one preceded by a
// confidentiality gap — because a change computed across a gap would read
// as a single quarter's move when it is really several.
func qedsQoQChange(series map[string]float64, latest string) (float64, bool) {
	prev, ok := qedsQuarterBefore(latest, 1)
	if !ok {
		return 0, false
	}
	prevValue, ok := series[prev]
	if !ok || prevValue == 0 {
		return 0, false
	}
	return (series[latest] - prevValue) / prevValue * 100, true
}

// qedsShareBand is the category when the short-term split is available.
// Forty percent due inside a year is the acute end — most of a year's
// export or reserve capacity has to cover a rollover on top of everything
// else due — twenty-five is where a shock starts to matter; below that is
// ordinary trade financing and rollover risk most reserve positions absorb
// without drama.
func qedsShareBand(share float64) string {
	switch {
	case share >= 40:
		return "acute"
	case share >= 25:
		return "elevated"
	}
	return "moderate"
}

// qedsChangeBand is the fallback category when no short-term split exists:
// the quarter-on-quarter move in the total position itself. Five percent in
// a single quarter is a fast build (or drawdown) for a stock number that
// normally creeps.
func qedsChangeBand(pctChange float64) string {
	switch {
	case pctChange > 5:
		return "rising"
	case pctChange < -5:
		return "falling"
	}
	return "flat"
}
