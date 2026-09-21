package feed

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Every other major donor's overseas development finance — the OECD's
// Creditor Reporting System (CRS), project-level bilateral and multilateral
// aid, for the ~30 DAC donors and the multilateral institutions the CRS
// carries, drawn as donor-capital-to-recipient-capital arcs. chinaprojects.go
// covers China because China is not a DAC member and reports to nobody; this
// file is everybody DAC actually gets a return from — USA/USAID, UK/FCDO,
// Germany/BMZ, Japan/JICA, France/AFD, and roughly twenty-five more OECD/DAC
// states, plus the World Bank Group and EU Institutions where the CRS
// carries them as a "donor" in their own right. Same sectorGroup() legend as
// China's layer, on purpose: a viewer should be able to look at both maps
// and compare who is building what, where, for the same money.
//
// THE ENDPOINT THE BRIEF NAMED DID NOT WORK, AND NEITHER DID THE OBVIOUS FIX.
// stats.oecd.org's DownloadFiles.aspx is retired; its replacement,
// sdmx.oecd.org/public/rest/data/..., answers HTTP 500 "Internal server
// error" for this dataflow UNCONDITIONALLY — every key shape tried (open
// "all", the exact key the Data Explorer's own UI uses, single nonsense
// codes, with and without a time filter, across every documented response
// format) failed in under two seconds, while the identical construction
// against a smaller sibling dataflow (DAC1) succeeded first try. The
// difference: the CRS dataflow's own structure record carries
// isExternalReference="true" and a structureURL rooted at
// sdmx.oecd.org/DCD-PUBLIC/rest/... — a DCD-specific (Development
// Co-operation Directorate) gateway, not the generic "public" one. Swapping
// "public" for "dcd-public" in the DATA path — nothing else changed — turned
// every one of those same 500s into a 200. This is the load-bearing fix and
// it is not documented anywhere on the endpoint itself; it was found by
// reading the structure response's own structureURL field back to itself.
//
// THE SECOND TRAP: THE DEFAULT DRILLDOWN IS A PRE-AGGREGATED CUBE WITH NO
// PROJECTS IN IT AT ALL. The CRS "flows" dataflow's schema carries
// PROJECT_TITLE, SHORT_DESCRIPTION, DONOR_PROJECT_ID and a dozen other
// activity-level fields — but every one of them comes back blank unless the
// key's ninth slot, MD_DIM ("Drilldown dimension"), is set to "DD". Its
// default, "_T" ("Aggregate"), collapses every activity into one
// donor×recipient×sector×year total; MD_DIM=DD is undocumented on the
// endpoint itself and was found by reading the query-key construction in
// ONEcampaign/oda_reader (an open-source OECD-data client on GitHub) rather
// than any OECD page. Getting this wrong doesn't error — it silently hands
// back a fully populated-looking CSV with every title column empty, which
// would have shipped a layer with points but no story behind any of them.
//
// THE KEY. Eleven dot-separated dimensions, confirmed by triggering the
// server's own "Not enough key values in query, expecting 11 got 10" error
// deliberately and cross-checked against oda_reader's own comment naming the
// same order:
//
//	donor.recipient.sector.measure.channel.modality.flow_type.price_base.md_dim.md_id.unit_measure
//
// This file wildcards donor, recipient, sector, measure and channel/modality
// (empty slots — every donor, every recipient, every purpose code, every
// financial instrument, in ONE request) and fixes exactly three slots:
//
//   - flow_type=C (Commitments, not Disbursements). A commitment is booked
//     once, the year a project is agreed; disbursements trickle out over the
//     project's whole life, so querying disbursements for one year would
//     fragment a single multi-year project into a handful of small annual
//     payments, several of which fall under the $10m floor even when the
//     project itself is enormous.
//   - price_base=V (current/nominal prices, not constant). Wildcarding this
//     slot returns the SAME project twice — once in current prices, once
//     inflation-adjusted to a base year — a silent duplicate that would have
//     doubled every donor's project count for no reason a reader could see.
//   - md_dim=DD (Project/programme microdata — see the second trap above).
//
// One request, one year, every donor: ~200,000 raw activity rows, measured
// live at both 2023 and 2024 (150-250 MB of CSV, 70-95 s to download). The
// $10m floor (chinaProjectsMinAmountUSD's exact value, debt.go and
// mineral_concentration.go's floor too) brings that down to well under the
// 8,000-mark budget on its own — ~5,950 rows survived it against the 2023
// vintage — so this file does NOT need to raise the floor; donorProjectsBudget
// stays purely as the same defensive ceiling china_projects.go keeps.
//
// AMOUNT SCALING. OBS_VALUE is reported at whatever power of ten UNIT_MULT
// names (measured as a constant "6"/Millions across the whole extract, but
// read per row and applied as 10^UNIT_MULT rather than hardcoded ×1e6 — a
// future vintage reporting in raw units instead of millions would otherwise
// silently under-report every amount by a factor of a million).
//
// LATEST YEAR, DISCOVERED NOT ASSUMED. The CRS publishes on roughly an
// 18-month lag: querying startPeriod=endPeriod=<this year minus 1> answered
// "NoRecordsFound" (a fast 404, not a slow empty download) when checked live
// in September 2026, while minus-2 (2024) answered with a full year of data.
// download() walks backward from last year for a few vintages and uses the
// first one that actually has rows, so this keeps working as OECD's
// publication lag shifts rather than pinning a year number that goes stale.
//
// RUSSIA AND CHINA ARE BOTH ABSENT, ON PURPOSE, NOT BY OVERSIGHT. Russia
// reports no equivalent open project-level aid dataset to anybody — it is
// not a CRS reporter and has no public register this project could substitute
// in its place, so Russian state finance simply has no layer on this globe.
// China is also not a CRS reporter (it is not a DAC member), which is
// exactly why chinaprojects.go exists as its own separate AidData-sourced
// file rather than a row filter on this one — the two sources use different
// methodologies (AidData's project-level tracking vs. donor-self-reported
// CRS) and are not on the same amount basis, so a reader comparing them is
// comparing two honestly-different measurements, not a gap in this file.
//
// MULTILATERAL DONORS: PLACED AT A SEAT FOR EXACTLY TWO FAMILIES, DROPPED
// FOR EVERYONE ELSE. The CRS reports roughly 150 distinct "donor" codes once
// individual countries and multilaterals are both counted; alongside real
// countries (clean ISO3 codes the shared country table resolves directly)
// sit institutional donors with no capital of their own — the World Bank
// Group (IBRD, IDA, IFC — donor codes 5WB001/5WB002/5WBG002 and similar) and
// "EU Institutions" (4EU001) chief among them by row count. Per the brief,
// these two families are placed at a sensible institutional seat —
// Washington DC for the World Bank Group and the IMF, Brussels for EU
// Institutions — matched by donor NAME (not code, since the codes are
// opaque and unstable-looking) via donorSeat() below, and every point built
// this way is marked in its precision field so a reader never mistakes an
// institutional seat for a national capital. Every OTHER multilateral this
// extract carries — the regional development banks (AsDB, EBRD, IsDB, CAF,
// IDB, AfDB, AIIB, CABEI, the OPEC Fund), the vertical funds (Global Fund,
// GAVI), and private foundations reporting through the CRS (Gates,
// Mastercard) — is dropped and logged rather than guessed at a
// headquarters city, exactly as the brief scopes the seat exception to
// "World Bank, EU institutions" and nothing wider.
//
// THE CRS "GEO" EXTENSION DOES NOT EXIST IN THIS EXTRACT. The CRS format
// documentation describes an optional sub-national geocoding extension for
// some activities; this dataflow's 104-column schema (checked directly
// against its header row) carries no latitude/longitude/ADM field of any
// kind, coded or free-text. Every point in this file therefore places at the
// recipient's capital — precision is always "recipient capital" on the
// recipient side, never finer, unlike china_projects.go's ADM1 site join.
//
// LICENCE. OECD statistical data is published for reuse with attribution
// under the OECD's own terms; the source string on every point/route says so.
const (
	// The DCD-specific gateway, not the generic "public" one — see the first
	// TRAP above. Swapping this one path segment is the entire fix for the
	// unconditional 500 the generic endpoint returns for this dataflow.
	donorProjectsBaseURL = "https://sdmx.oecd.org/dcd-public/rest/data/OECD.DCD.FSD,DSD_CRS@DF_CRS,1.6"

	// donor.recipient.sector.measure.channel.modality.flow_type.price_base.md_dim.md_id.unit_measure
	// — five wildcarded (every donor/recipient/sector/measure/channel in one
	// request), three pinned: Commitments, current prices, activity-level
	// drilldown. See the header comment for why each pinned value is the
	// right one and what wildcarding it would have broken.
	donorProjectsKey = "......C.V.DD.."

	donorProjectsCacheFile = "oecd-crs-donorprojects.json"
	// The CRS gets a new annual vintage roughly once a year, not weekly, but
	// 7 days matches the brief and every other slow-changing relationship
	// layer in this package (china_projects.go, trade_partners.go) — the
	// interval mostly exists so a restart reads the disk cache instead of
	// re-pulling a 150-250 MB CSV.
	donorProjectsCacheTTL = 7 * 24 * time.Hour

	// Same eight-figure floor china_projects.go, debt.go and
	// mineral_concentration.go all use for "big enough to matter" on this
	// globe. Measured live against the 2023 vintage: ~5,950 rows clear it,
	// comfortably under budget, so this file does not need to raise it.
	donorProjectsMinAmountUSD = 10_000_000.0

	// A defensive ceiling, not a number any vintage measured so far comes
	// near — see the const comment above. Kept so a future year with far
	// more >=$10m activity still serves a bounded feed, largest first.
	donorProjectsBudget = 8000

	// How many vintages to walk backward from last year looking for the
	// latest one OECD has actually published — see the header note on the
	// ~18 month lag. Five years is generous slack.
	donorProjectsYearsBack = 5
)

// donorProject is one CRS activity row in the shape written to the cache:
// already filtered to Commitments/current-prices/activity-level and to the
// amount floor. Donor and recipient resolution deliberately happen in Fetch
// against the shared country table live, not here — the same reasoning
// chinaprojects.go's own comment gives: a name the table cannot place on the
// day of a cold download should not stay unplaced for the cache's whole week.
type donorProject struct {
	ID            string  `json:"id"` // CRS MD_ID — unique per donor, not guaranteed unique globally
	DonorCode     string  `json:"donor_code"`
	DonorName     string  `json:"donor_name"`
	RecipientCode string  `json:"recipient_code"`
	RecipientName string  `json:"recipient_name"`
	Title         string  `json:"title"`             // PROJECT_TITLE, raw, may be blank
	ShortDesc     string  `json:"short_description"` // SHORT_DESCRIPTION, raw, may be blank
	Sector        string  `json:"sector"`            // raw CRS purpose name
	Measure       string  `json:"measure"`           // "ODA Grants" / "ODA Loans" / "Other Official Flows (non Export Credit)" / "Equity Investment" / ...
	AmountUSD     float64 `json:"amount_usd"`
	Year          int     `json:"year"`
}

// DonorProjects publishes one point and one donor-capital-to-recipient arc
// per qualifying CRS activity.
type DonorProjects struct {
	client *http.Client

	// routes is built during Fetch and handed to FetchRoutes straight after
	// — the same one-poll-one-build shape chinaprojects.go and
	// tradepartners.go both use.
	mu     sync.RWMutex
	routes []Route
}

func NewDonorProjects() *DonorProjects {
	// The CSV itself measured at 150-250 MB and 70-95 s to download live;
	// six minutes on the client leaves headroom for a slow evening, with the
	// source's own Timeout() (below) covering a possible second attempt at
	// an earlier vintage plus the CSV parse.
	return &DonorProjects{client: NewClient(6 * time.Minute)}
}

func (d *DonorProjects) Name() string { return "donor_projects" }

func (d *DonorProjects) Interval() time.Duration { return donorProjectsCacheTTL }

// Timeout covers a cold run: possibly two or three vintage attempts (walking
// backward past years OECD has not published yet, each a fast 404) followed
// by one real ~150-250 MB download and a CSV parse of ~200,000 rows.
func (d *DonorProjects) Timeout() time.Duration { return 12 * time.Minute }

// Fetch resolves every activity's donor and recipient against the shared
// country table, places its point at the recipient's capital (this extract
// carries no finer geocoding — see the header note), and parks the matching
// donor-to-recipient arcs for FetchRoutes.
func (d *DonorProjects) Fetch(ctx context.Context) ([]Point, error) {
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("donor_projects: country table: %w", err)
		}
	}

	var rows []donorProject
	if err := cachedJSON("donor_projects", donorProjectsCacheFile, donorProjectsCacheTTL, func() ([]byte, error) {
		return d.download(ctx)
	}, &rows); err != nil {
		return nil, fmt.Errorf("donor_projects: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(rows))
	routes := make([]Route, 0, len(rows))
	donorsSeen := map[string]bool{}
	seatsUsed := map[string]int{}
	byRecipientAmt := map[string]float64{}
	unresolvedDonor := map[string]int{}
	unresolvedRecipient := map[string]int{}

	for i, r := range rows {
		dest, ok := countries.Resolve(r.RecipientCode)
		if !ok {
			dest, ok = countries.Resolve(r.RecipientName)
		}
		if !ok {
			unresolvedRecipient[r.RecipientName]++
			continue
		}
		// TRAP (documented on countries.go itself): a handful of the shared
		// table's own rows carry a blank capital, not a missing one. Resolve
		// still answers ok=true because the NAME matched fine, so the
		// zero-value 0,0 has to be caught here rather than trusted.
		if dest.Lat == 0 && dest.Lon == 0 {
			unresolvedRecipient[r.RecipientName+" (no capital coordinates in shared table)"]++
			continue
		}

		var origin Country
		precision := "recipient capital"
		origin, originOK := countries.Resolve(r.DonorCode)
		if !originOK {
			origin, originOK = countries.Resolve(r.DonorName)
		}
		if originOK && origin.Lat == 0 && origin.Lon == 0 {
			originOK = false
		}
		if !originOK {
			if seat, seatOK := donorSeat(r.DonorName); seatOK {
				origin, originOK = seat, true
				precision = "recipient capital (donor placed at multilateral seat, not a national capital)"
				seatsUsed[seat.Name]++
			}
		}
		if !originOK {
			unresolvedDonor[r.DonorName]++
			continue
		}

		label := r.Title
		if label == "" {
			label = r.ShortDesc
		}
		if label == "" {
			label = r.Sector
		}
		if label == "" {
			label = origin.Name + " to " + dest.Name
		}

		// MD_ID (r.ID) is unique per donor but not guaranteed unique across
		// donors, and can be blank for a handful of rows — the loop index
		// makes every id unique regardless.
		id := fmt.Sprintf("crs-%s-%s-%d", r.DonorCode, r.ID, i)

		points = append(points, Point{
			ID:    id,
			Lat:   dest.Lat,
			Lon:   dest.Lon,
			Label: label,
			Time:  now,
			Props: donorProjectProps(r, origin.ISO3, origin.Name, dest.ISO3, precision, false),
		})

		routes = append(routes, Route{
			ID:    id,
			Label: label,
			Segments: []Segment{{
				Coord{origin.Lon, origin.Lat},
				Coord{dest.Lon, dest.Lat},
			}},
			Props: donorProjectProps(r, origin.ISO3, origin.Name, dest.ISO3, precision, true),
		})

		donorsSeen[origin.ISO3] = true
		byRecipientAmt[dest.Name] += r.AmountUSD
	}

	d.mu.Lock()
	d.routes = routes
	d.mu.Unlock()

	if len(unresolvedRecipient) > 0 {
		names := make([]string, 0, len(unresolvedRecipient))
		for n := range unresolvedRecipient {
			names = append(names, n)
		}
		sort.Strings(names)
		slog.Warn("donor_projects: recipients the shared country table could not place",
			"count", len(unresolvedRecipient), "names", strings.Join(names, "; "))
	}
	if len(unresolvedDonor) > 0 {
		names := make([]string, 0, len(unresolvedDonor))
		for n := range unresolvedDonor {
			names = append(names, n)
		}
		sort.Strings(names)
		slog.Warn("donor_projects: multilateral/other donors dropped (no capital, no seat mapping)",
			"count", len(unresolvedDonor), "names", strings.Join(names, "; "))
	}

	slog.Info("donor_projects: built", "points", len(points), "routes", len(routes),
		"donors", len(donorsSeen), "multilateral_seats_used", seatsUsed)

	if len(points) == 0 {
		return nil, fmt.Errorf("donor_projects: no project resolved to both a donor and a recipient")
	}
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (d *DonorProjects) FetchRoutes(ctx context.Context) ([]Route, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.routes, nil
}

// donorSeat maps the two multilateral donor families the brief names
// explicitly to an institutional seat, matched by donor NAME (the CRS's own
// donor codes for these — 5WB001/5WB002/5WBG002 for the World Bank family,
// 4EU001 for EU Institutions — are opaque and not documented to be stable).
// Every other multilateral (regional development banks, vertical funds,
// private foundations reporting through the CRS) is deliberately left
// unmapped and falls through to Fetch's "dropped and logged" path — see the
// header comment on why the seat exception stops at exactly these two
// families rather than guessing a headquarters city for a dozen more.
func donorSeat(donorName string) (Country, bool) {
	l := strings.ToUpper(donorName)
	switch {
	case strings.Contains(l, "WORLD BANK") ||
		strings.Contains(l, "INTERNATIONAL BANK FOR RECONSTRUCTION") || // IBRD
		strings.Contains(l, "INTERNATIONAL DEVELOPMENT ASSOCIATION") || // IDA
		strings.Contains(l, "INTERNATIONAL FINANCE CORPORATION") || // IFC
		strings.Contains(l, "MULTILATERAL INVESTMENT GUARANTEE"): // MIGA
		return Country{ISO3: "XWB", Name: donorName, Lat: 38.8977, Lon: -77.0365}, true // Washington, DC
	case strings.Contains(l, "IMF") || strings.Contains(l, "INTERNATIONAL MONETARY FUND"):
		return Country{ISO3: "XIMF", Name: donorName, Lat: 38.8994, Lon: -77.0435}, true // Washington, DC
	case strings.Contains(l, "EU INSTITUTIONS") || l == "EUROPEAN UNION":
		return Country{ISO3: "XEU", Name: donorName, Lat: 50.8503, Lon: 4.3517}, true // Brussels
	}
	return Country{}, false
}

// donorProjectProps builds the property map shared by an activity's point
// and its arc, mirroring chinaProjectProps's shape and reusing its
// sectorGroup() bucketing directly so the two layers share one legend.
func donorProjectProps(r donorProject, fromISO3, fromName, toISO3, precision string, route bool) map[string]any {
	p := map[string]any{
		"donor":             fromName,
		"to":                toISO3,
		"from":              fromISO3,
		"title":             r.Title,
		"short_description": r.ShortDesc,
		"sector":            r.Sector,
		"sector_group":      sectorGroup(r.Sector),
		"amount_usd":        int64(math.Round(r.AmountUSD)),
		"year":              r.Year,
		// CRS has no AidData-style implementation status (Completion,
		// Implementation, Cancelled...); "status" carries the financial
		// instrument instead — ODA Grants / ODA Loans / Other Official Flows
		// (OOF) / Equity Investment / Private Development Finance, whatever
		// the MEASURE dimension's label says for this row.
		"status":    r.Measure,
		"precision": precision,
		"source":    fmt.Sprintf("OECD CRS, %d (latest year)", r.Year),
	}
	if route {
		p["direction"] = "out"
	}
	return p
}

// download walks backward from last year looking for the newest CRS vintage
// OECD has actually published (see the header note on the ~18 month lag),
// downloads it in ONE request across every donor, recipient, sector and
// measure, and returns the REDUCED result — already filtered to the amount
// floor and capped at budget — which is what cachedJSON writes to disk, not
// the raw 150-250 MB CSV, so a warm poll never re-downloads or re-parses it.
func (d *DonorProjects) download(ctx context.Context) ([]byte, error) {
	thisYear := time.Now().UTC().Year()
	var body []byte
	var year int
	var lastErr error
	for y := thisYear - 1; y > thisYear-1-donorProjectsYearsBack; y-- {
		url := fmt.Sprintf("%s/%s?format=csvfilewithlabels&startPeriod=%d&endPeriod=%d",
			donorProjectsBaseURL, donorProjectsKey, y, y)
		b, err := getBody(ctx, d.client, url, nil)
		if err != nil {
			// A vintage OECD has not published yet answers a fast
			// "NoRecordsFound" 404 — getBody turns that into a plain
			// "status 404" error, which is indistinguishable here from a
			// genuine transient failure. Either way, trying the year before
			// it is the right move: worst case this walks all the way back
			// to donorProjectsYearsBack and reports every attempt.
			lastErr = fmt.Errorf("%d: %w", y, err)
			slog.Debug("donor_projects: vintage unavailable, trying the year before it", "year", y, "err", err)
			continue
		}
		body, year = b, y
		break
	}
	if body == nil {
		return nil, fmt.Errorf("no CRS vintage found in the last %d years: %w", donorProjectsYearsBack, lastErr)
	}

	rows, rawRows, err := parseDonorProjectsCSV(body, year)
	if err != nil {
		return nil, fmt.Errorf("parse %d bytes of CSV: %w", len(body), err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no rows survived the amount floor out of %d parsed rows (year %d)", rawRows, year)
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].AmountUSD > rows[j].AmountUSD })
	if len(rows) > donorProjectsBudget {
		slog.Warn("donor_projects: over budget, keeping the largest commitments",
			"rows", len(rows), "budget", donorProjectsBudget)
		rows = rows[:donorProjectsBudget]
	}

	slog.Info("donor_projects: downloaded", "year", year, "csv_bytes", len(body),
		"raw_rows", rawRows, "kept", len(rows))
	return json.Marshal(rows)
}

// donorProjectsCSVColumns are the header names this file reads by exact
// string, not position — csvfilewithlabels prints a CODE column immediately
// followed by a human-label column for every genuinely coded dimension
// (e.g. "SECTOR" then "Sector"), so looking each one up by its own literal
// name is safe even though the file has 104 columns in total.
var donorProjectsCSVColumns = []string{
	"DONOR", "Donor", "RECIPIENT", "Recipient", "SECTOR", "Sector",
	"MEASURE", "Measure", "MD_ID", "UNIT_MEASURE", "TIME_PERIOD", "OBS_VALUE",
	"UNIT_MULT", "PROJECT_TITLE", "SHORT_DESCRIPTION",
}

// parseDonorProjectsCSV reads the CSV with a real RFC 4180 parser (NOT naive
// line/comma splitting — LONG_DESCRIPTION and similar free-text fields carry
// embedded commas and, occasionally, embedded newlines inside quotes, which
// broke a naive split during development), filters to real USD amounts at or
// above the floor, and returns both the kept rows and the total row count
// (the latter purely for the download log line).
func parseDonorProjectsCSV(b []byte, year int) ([]donorProject, int, error) {
	r := csv.NewReader(bytes.NewReader(b))
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return nil, 0, fmt.Errorf("header: %w", err)
	}
	col := map[string]int{}
	for i, h := range header {
		if _, ok := col[h]; !ok {
			col[h] = i // first occurrence: the CODE column, never its label twin
		}
	}
	for _, want := range donorProjectsCSVColumns {
		if _, ok := col[want]; !ok {
			return nil, 0, fmt.Errorf("no %q column in header (%d columns)", want, len(header))
		}
	}

	var out []donorProject
	total := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue // one malformed row costs one row, not the file
		}
		total++

		if get(rec, col["UNIT_MEASURE"]) != "USD" {
			continue // defensive: every row measured live was USD, but don't trust it blindly
		}
		obs, ok := parseFloat(get(rec, col["OBS_VALUE"]))
		if !ok {
			continue
		}
		mult, _ := strconv.Atoi(strings.TrimSpace(get(rec, col["UNIT_MULT"])))
		amount := obs * math.Pow(10, float64(mult))
		if amount < donorProjectsMinAmountUSD {
			continue
		}

		yr, _ := strconv.Atoi(strings.TrimSpace(get(rec, col["TIME_PERIOD"])))
		if yr == 0 {
			yr = year
		}

		out = append(out, donorProject{
			ID:            strings.TrimSpace(get(rec, col["MD_ID"])),
			DonorCode:     strings.ToUpper(strings.TrimSpace(get(rec, col["DONOR"]))),
			DonorName:     strings.TrimSpace(get(rec, col["Donor"])),
			RecipientCode: strings.ToUpper(strings.TrimSpace(get(rec, col["RECIPIENT"]))),
			RecipientName: strings.TrimSpace(get(rec, col["Recipient"])),
			Title:         strings.TrimSpace(get(rec, col["PROJECT_TITLE"])),
			ShortDesc:     strings.TrimSpace(get(rec, col["SHORT_DESCRIPTION"])),
			Sector:        strings.TrimSpace(get(rec, col["Sector"])),
			Measure:       strings.TrimSpace(get(rec, col["Measure"])),
			AmountUSD:     amount,
			Year:          yr,
		})
	}
	return out, total, nil
}
