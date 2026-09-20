// UN DESA International Migrant Stock 2024 — who lives where they were not
// born, broken down by BOTH ends of the move: every destination's top
// countries of origin, and every origin's top destinations.
//
// Every other relationship layer in this project (alliances, arms transfers,
// China's overseas projects) draws a dyad from an event log — a treaty signed,
// a delivery made, a project financed. This one draws a dyad from a STOCK: the
// number of people born in country A who, as of mid-2024, were counted as
// resident in country B. There is no "event" here, which is exactly the trap
// — see below.
//
// THE SOURCE. https://www.un.org/development/desa/pd/content/international-migrant-stock
// lists three workbooks for the 2024 revision, linked as "Total, destination",
// "Total, origin" and "Destination and origin". Only the third carries both
// ends of a move in the same row; the other two are one-axis rollups, the
// same shape SIPRI's "totals" exports are and armstransfers.go's header
// explains why that shape cannot answer "who moved from where to where."
// ONE request fetches the index page; the .xlsx link is found by its ANCHOR
// TEXT ("Destination and origin"), not by matching the filename — UN DESA's
// own naming has already changed shape once between revisions (2019 wrote
// "..._origin_destination_dataset.xlsx", 2024 writes "...destination_and_
// origin.xlsx"), and the link text is the one thing a rename does not touch.
// A known-good 2024 link is the fallback if the page or the link cannot be
// found. The workbook itself is served under /sites/www.un.org.development.
// desa.pd/files/ — not /sites/un2.un.org/files/ as guessed going in; the
// discovery logic finds it either way because it never hardcodes the host
// path, only the anchor text.
//
// THE FORMAT. Same as minerals.go: an .xlsx is a zip of XML, read with
// archive/zip and encoding/xml and no third-party dependency. This file reuses
// minerals.go's xlsxBook/openXLSX/sheet reader outright rather than a second
// copy of it — same package, same minimal reader, one .xlsx-decoding trap
// surface for the whole project.
//
// THE SHEET. "Table 1" is a single flat matrix — no per-year, per-sex tabs —
// with metadata columns (index, destination name, coverage note, data-type
// flag, destination location code, origin name, origin location code)
// followed by three repeated blocks of year columns: both sexes, males,
// females, each running 1990 through the latest revision year in the same
// column order. The BOTH-SEXES, LATEST-YEAR column is found dynamically —
// take every column whose header parses as a four-digit year, split that
// list into three equal blocks (the file must divide evenly by the three sex
// panels or the parse fails loudly), and read the highest year in the FIRST
// block. That survives a future edition simply adding a new year column,
// which only widens each block by one; it would not survive column-letter
// arithmetic, which is why none is used.
//
// AGGREGATES SHARE THE SAME ROWS AS COUNTRIES, TOLD APART BY LOCATION CODE.
// "World", "Sub-Saharan Africa", "More developed regions", income groups,
// SIDS/LLDC groupings and a residual "Others" bucket are all ROWS in the same
// two columns real countries occupy — 53 of them, verified against a full
// pull of the live file. Every one of the 53 carries a location code of 900
// or above (900 is "World" itself); every one of the 235 real destinations
// and 233 real origins carries a code under 900 (Zambia, at 894, is the
// highest). A destination row also carries a "Data type" flag (B/C/R,
// footnoted below) that an aggregate row never does — a second, weaker tell,
// kept only as a comment because the code threshold alone has zero
// exceptions in the current release.
//
// THE THREE FACTS THIS FILE WANTS ARE THREE DIFFERENT ORIGIN VALUES ON THE
// SAME DESTINATION ROWS. For destination X: the row where the origin is the
// aggregate named "World" IS X's immigrant_stock total — not the sum of X's
// named bilateral rows. UN DESA only publishes a CURATED set of significant
// bilateral pairs per destination (Uganda's 42 origin rows include only 14
// real countries; the rest of its inflow sits in region, income-group and
// "Others" rows this file does not read). Summing the bilateral rows would
// silently undercount every destination — sometimes by a lot. Symmetrically,
// origin Y's diaspora_abroad is the row where the DESTINATION is "World" and
// the origin is Y. The bilateral rows themselves (both ends under 900) are
// the only source for top_origins / top_destinations and for the routes.
//
// TRAP: STOCK IS NOT FLOW. Every number here is a snapshot of who was
// resident where in a single year, not a count of people who moved that
// year. Mexico→USA's ~11.3 million is decades of accumulated migration, not
// 2024 arrivals; a corridor can show a flat or falling stock in a year with
// heavy NEW arrivals, if departures, deaths and naturalisations (which drop
// someone out of "foreign-born" nowhere, so they still count — but see the
// next trap) roughly offset them. Read this layer as "where the diaspora
// lives", never as "this year's migration."
//
// TRAP: NOT EVERY COUNTRY COUNTS THE SAME THING. The workbook's own "Type of
// data" column (dropped here, but worth knowing) marks each destination's
// methodology: B = estimated from foreign-BORN population data, C =
// foreign-CITIZEN data (naturalised immigrants disappear from a citizenship
// count; children born abroad to citizens can appear in one who were never
// "migrants" in the birthplace sense), R = the refugee/asylum-seeker
// component is sourced from UNHCR rather than a census. A birth-based and a
// citizenship-based country are not measuring the same population, and nothing
// in the numbers themselves flags which is which.
//
// SUPPRESSED CELLS ARE TEXT, NOT ZERO. The notes sheet: ".." is "not
// available", "~" is a real but privacy-protected count under five, "—" is a
// true positive that rounds to zero. All three fail parseFloat and are
// skipped rather than read as 0 — a suppressed cell must not silently win a
// top-5 ranking by looking like a legitimate small number, and must not be
// confused with an actual reported 0.
//
// UN DESA's NAMES ARE NOT THE GAZETTEER'S NAMES. Most resolve straight
// through the shared table: govName's parenthetical trim turns "Bolivia
// (Plurinational State of)" into "Bolivia" and "Iran (Islamic Republic of)"
// into "Iran", both already aliased in countries.go. A handful use a
// different STRUCTURE, not just different words, that govName's trim cannot
// fix (a leading qualifier, or "China, X SAR" word order the Bank's own
// "X SAR, China" alias does not match) — migStockRenames handles exactly
// those, the same local-rename-before-shared-lookup pattern minerals.go uses
// for WMD's "Congo, D.R." Everything else that fails to resolve (French and
// Dutch Caribbean fragments, a few UK and US territories the World Bank does
// not carry as separate economies) is logged and DROPPED — it is a gap in
// the country table, not a country to invent a row for.
//
// RESOLUTION HAPPENS ON EVERY Fetch, NOT INSIDE download() — alliances.go's
// reasoning applies verbatim here, same 30-day cache TTL: the shared country
// table loads in the background and may still be empty the first time this
// source polls, and baking "most countries unresolved" into a 30-day disk
// cache would serve that undercount for a month. download() caches the raw,
// name-keyed rows; turning names into ISO3 and capitals is cheap map lookups,
// redone on every poll.
//
// THE BUDGET IS DATA-SHAPED, NOT ENFORCED. Capping top_origins/top_destinations
// and routes at 5 per country over ~230 resolvable destinations lands near
// 1,150 routes on its own, because most destinations simply do not have 5
// named bilateral rows to spare — no separate truncation step was needed to
// hit the number the brief asked for.
package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	migStockIndexURL = "https://www.un.org/development/desa/pd/content/international-migrant-stock"
	migStockSiteRoot = "https://www.un.org/"

	// The known-good 2024 link, used when the index page is down or its
	// markup no longer carries an anchor reading "Destination and origin".
	migStockFallbackURL = migStockSiteRoot +
		"development/desa/pd/sites/www.un.org.development.desa.pd/files/undesa_pd_2024_ims_stock_by_sex_destination_and_origin.xlsx"

	migStockSheetName = "Table 1"

	// A static annual release; the poll only has to survive a process
	// restart without re-downloading a 6 MB workbook. Interval and cache TTL
	// match, the same shape basins.go and alliances.go use for their own
	// once-a-year sources.
	migStockCacheFile = "un-migrant-stock-2024.json"
	migStockCacheTTL  = 30 * 24 * time.Hour

	// Per destination and per origin alike — see the package header for why
	// this alone, with no further truncation, lands near the route budget.
	migStockTopN = 5

	// migStockMajorThreshold is the stock, in either direction, that makes a
	// country's migration_role something other than "minor". A million
	// foreign-born residents (or a million-strong diaspora) is a headline
	// number in any country's own politics; this is not a scientific
	// threshold, just a round one that separates a handful of large movers
	// from everyone else in a 2024 pull.
	migStockMajorThreshold = 1_000_000

	migStockProvenance = "UN DESA International Migrant Stock 2024, destination and origin — " +
		"https://www.un.org/development/desa/pd/content/international-migrant-stock (CC BY 3.0 IGO)"
)

// migStockLinkRE matches the anchor around the "Destination and origin"
// workbook specifically — see the package header for why link TEXT, not the
// filename, is what this greps.
var migStockLinkRE = regexp.MustCompile(`(?i)<a href="([^"]+\.xlsx)">\s*Destination and origin\s*</a>`)

// migStockRenames is the small set of UN DESA spellings that govName's
// suffix/parenthetical trim cannot turn into something the shared country
// table already knows — see the package header. Extend as a live run logs a
// new unresolved name that turns out to be a real, mis-spelled country.
var migStockRenames = map[string]string{
	"China, Hong Kong SAR":             "Hong Kong",
	"China, Macao SAR":                 "Macao",
	"China, Taiwan Province of China":  "Taiwan",
	"Dem. People's Republic of Korea":  "North Korea",
	"Lao People's Democratic Republic": "Laos",
	"Brunei Darussalam":                "Brunei",
	"Syrian Arab Republic":             "Syria",
}

// MigrantStock publishes one mark per country (immigrant stock, diaspora
// abroad, and each end's top-5 counterparts) and one arc per destination's
// top-5 countries of origin.
type MigrantStock struct {
	client *http.Client

	// FetchRoutes hands back what the most recent Fetch built — same
	// one-poll-one-download shape as basins.go, eez.go and alliances.go.
	mu     sync.RWMutex
	routes []Route
}

func NewMigrantStock() *MigrantStock {
	// The workbook is ~6 MB of zipped XML on a government host; three
	// minutes covers a slow evening the way basins.go's budget covers a
	// comparable multi-megabyte GitHub Pages pull.
	return &MigrantStock{client: NewClient(3 * time.Minute)}
}

func (m *MigrantStock) Name() string { return "migrant_stock" }

// Interval matches the cache TTL: the disk copy is what makes a monthly poll
// survive a restart without re-downloading and re-parsing the workbook.
func (m *MigrantStock) Interval() time.Duration { return migStockCacheTTL }

// Timeout covers a cold run: the index page, the ~6 MB workbook, and — if no
// other source has primed it yet — a synchronous refresh of the shared
// country table. Once the disk cache is warm a poll is milliseconds.
func (m *MigrantStock) Timeout() time.Duration { return 5 * time.Minute }

// migBilateral is one NAMED destination-origin pair — both location codes
// under 900 — for the latest revision year, both sexes combined. Names are
// UN DESA's own spelling (trailing "*" footnote markers stripped); ISO3
// resolution happens in Fetch, not here — see the package header.
type migBilateral struct {
	Dest   string `json:"dest"`
	Origin string `json:"origin"`
	Stock  int64  `json:"stock"`
}

// migStockCache is what the disk cache holds: raw, name-keyed rows, not a
// resolved result — see the package header for why.
type migStockCache struct {
	Year      int              `json:"year"`
	SourceURL string           `json:"source_url"`
	Totals    map[string]int64 `json:"totals"`   // destination name -> immigrant stock (origin row = "World")
	Diaspora  map[string]int64 `json:"diaspora"` // origin name -> stock abroad (destination row = "World")
	Bilateral []migBilateral   `json:"bilateral"`
}

// migOriginShare is one line of a destination's top-origins list.
type migOriginShare struct {
	Origin string  `json:"origin"`
	ISO3   string  `json:"iso3"`
	Stock  int64   `json:"stock"`
	Share  float64 `json:"share"` // pct of this destination's immigrant_stock, 0-100
}

// migDestShare is one line of an origin's top-destinations list.
type migDestShare struct {
	Destination string  `json:"destination"`
	ISO3        string  `json:"iso3"`
	Stock       int64   `json:"stock"`
	Share       float64 `json:"share"` // pct of this origin's diaspora_abroad, 0-100
}

// Fetch resolves the cached, name-keyed workbook against the shared country
// table and builds one point per resolvable country plus, for FetchRoutes,
// one arc per destination's top-5 origins.
func (m *MigrantStock) Fetch(ctx context.Context) ([]Point, error) {
	var cache migStockCache
	if err := cachedJSON("migrant_stock", migStockCacheFile, migStockCacheTTL, func() ([]byte, error) {
		return m.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("migrant_stock: %w", err)
	}

	// SHARED TABLE, per this project's convention: a caller that arrives
	// before the background load finishes calls Refresh itself, once.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("migrant_stock: country table unavailable, corridors will not resolve this poll", "err", err)
		}
	}

	resolved := map[string]Country{}
	unresolved := map[string]bool{}
	resolve := func(name string) (Country, bool) {
		if c, ok := resolved[name]; ok {
			return c, true
		}
		if unresolved[name] {
			return Country{}, false
		}
		c, ok := countries.Resolve(migCountryQuery(name))
		if !ok {
			unresolved[name] = true
			return Country{}, false
		}
		// A handful of real entries in the shared table — Gibraltar, Sint
		// Maarten, the Channel Islands among them — carry no capital
		// coordinates at all (countries.go's own header names this gap). A
		// point or an arc anchored at 0,0 is null island, not a place; treat
		// the same as unresolved rather than plot it off the coast of Africa.
		if c.Lat == 0 && c.Lon == 0 {
			unresolved[name] = true
			return Country{}, false
		}
		resolved[name] = c
		return c, true
	}

	// Keep only bilateral rows where BOTH ends resolve: an unresolved end
	// cannot anchor an arc, a capital, or a meaningful share. Grouping by
	// both destination and origin in the same pass is what lets top_origins
	// and top_destinations — opposite views of the same row set — come from
	// one loop over cache.Bilateral.
	byDest := map[string][]migBilateral{}
	byOrigin := map[string][]migBilateral{}
	for _, b := range cache.Bilateral {
		if _, ok := resolve(b.Dest); !ok {
			continue
		}
		if _, ok := resolve(b.Origin); !ok {
			continue
		}
		byDest[b.Dest] = append(byDest[b.Dest], b)
		byOrigin[b.Origin] = append(byOrigin[b.Origin], b)
	}
	top5 := func(rows []migBilateral) []migBilateral {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Stock > rows[j].Stock })
		if len(rows) > migStockTopN {
			rows = rows[:migStockTopN]
		}
		return rows
	}

	// Every name that carries a total in either direction is a candidate
	// point, even one UN DESA published no named bilateral breakdown for.
	names := map[string]bool{}
	for n := range cache.Totals {
		names[n] = true
	}
	for n := range cache.Diaspora {
		names[n] = true
	}
	sortedNames := make([]string, 0, len(names))
	for n := range names {
		sortedNames = append(sortedNames, n)
	}
	sort.Strings(sortedNames)

	now := time.Now().UTC()
	points := make([]Point, 0, len(sortedNames))
	var routes []Route

	for _, name := range sortedNames {
		c, ok := resolve(name)
		if !ok {
			continue
		}
		stock := cache.Totals[name]
		diaspora := cache.Diaspora[name]

		origins := top5(byDest[name])
		topOrigins := make([]migOriginShare, 0, len(origins))
		for _, o := range origins {
			oc, _ := resolve(o.Origin) // already proven resolvable above
			share := 0.0
			if stock > 0 {
				share = round1(100 * float64(o.Stock) / float64(stock))
			}
			topOrigins = append(topOrigins, migOriginShare{Origin: oc.Name, ISO3: oc.ISO3, Stock: o.Stock, Share: share})

			routes = append(routes, Route{
				ID:    "mig-" + oc.ISO3 + "-" + c.ISO3,
				Label: oc.Name + " → " + c.Name,
				Segments: []Segment{{
					{oc.Lon, oc.Lat},
					{c.Lon, c.Lat},
				}},
				Props: map[string]any{
					"from":                                oc.ISO3,
					"to":                                  c.ISO3,
					"origin":                              oc.Name,
					"destination":                         c.Name,
					"stock":                               o.Stock,
					"share_of_destination_immigrants_pct": share,
					"year":                                cache.Year,
					"source":                              migStockProvenance,
				},
			})
		}

		destinations := top5(byOrigin[name])
		topDestinations := make([]migDestShare, 0, len(destinations))
		for _, d := range destinations {
			dc, _ := resolve(d.Dest)
			share := 0.0
			if diaspora > 0 {
				share = round1(100 * float64(d.Stock) / float64(diaspora))
			}
			topDestinations = append(topDestinations, migDestShare{Destination: dc.Name, ISO3: dc.ISO3, Stock: d.Stock, Share: share})
		}

		points = append(points, Point{
			ID:    "mig-" + c.ISO3,
			Lat:   c.Lat,
			Lon:   c.Lon,
			Label: fmt.Sprintf("%s — %s foreign-born residents (%d)", c.Name, commaInt(stock), cache.Year),
			Time:  now,
			Props: map[string]any{
				"iso3":             c.ISO3,
				"country":          c.Name,
				"immigrant_stock":  stock,
				"top_origins":      topOrigins,
				"diaspora_abroad":  diaspora,
				"top_destinations": topDestinations,
				"migration_role":   migRole(stock, diaspora),
				"year":             cache.Year,
				"precision":        "country capital, not a population-weighted centroid",
				"source":           migStockProvenance,
			},
		})
	}

	for name := range unresolved {
		slog.Warn("migrant_stock: country could not be resolved", "name", name)
	}

	m.mu.Lock()
	m.routes = routes
	m.mu.Unlock()

	slog.Info("migrant_stock: built", "year", cache.Year, "countries", len(points),
		"routes", len(routes), "unresolved", len(unresolved))

	if len(points) == 0 {
		return nil, fmt.Errorf("migrant_stock: no countries resolved out of %d totals", len(cache.Totals))
	}
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (m *MigrantStock) FetchRoutes(ctx context.Context) ([]Route, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.routes, nil
}

// migRole classifies a country by the two stocks together, not either alone:
// a million-strong immigrant population AND a million-strong diaspora is a
// different fact — a corridor state, both a source and a destination at
// scale — from a country that is only one or the other.
func migRole(immigrantStock, diasporaAbroad int64) string {
	switch {
	case immigrantStock >= migStockMajorThreshold && diasporaAbroad >= migStockMajorThreshold:
		return "corridor"
	case immigrantStock >= migStockMajorThreshold:
		return "destination"
	case diasporaAbroad >= migStockMajorThreshold:
		return "origin"
	default:
		return "minor"
	}
}

// migCountryQuery turns a trimmed UN DESA name into a query the shared
// country table can answer: the local rename table first (see the package
// header), then govName's generic ", The" / "(...)" trim, which is enough
// for most of the rest on its own.
func migCountryQuery(name string) string {
	if alt, ok := migStockRenames[name]; ok {
		return alt
	}
	return govName(name)
}

// download fetches the index page (one request), discovers and downloads the
// "Destination and origin" workbook, and returns the parsed, unresolved rows
// — what the disk cache stores. See the package header for why resolution is
// not done here.
func (m *MigrantStock) download(ctx context.Context) ([]byte, error) {
	xlsxURL := m.discover(ctx)
	b, err := getBody(ctx, m.client, xlsxURL, nil)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", xlsxURL, err)
	}
	wb, err := openXLSX(b)
	if err != nil {
		return nil, fmt.Errorf("open workbook (%d bytes): %w", len(b), err)
	}
	rows, err := wb.sheet(migStockSheetName)
	if err != nil {
		return nil, err
	}
	cache, err := parseMigrantStockSheet(rows)
	if err != nil {
		return nil, err
	}
	cache.SourceURL = xlsxURL
	slog.Info("migrant_stock: downloaded", "url", xlsxURL, "year", cache.Year,
		"destinations", len(cache.Totals), "bilateral_rows", len(cache.Bilateral))
	return json.Marshal(cache)
}

// discover finds the current "Destination and origin" link on the index
// page — ONE fetch — matched by anchor text rather than filename; see the
// package header. Any failure falls back to the last known link rather than
// failing the poll outright.
func (m *MigrantStock) discover(ctx context.Context) string {
	page, err := getBody(ctx, m.client, migStockIndexURL, nil)
	if err != nil {
		slog.Warn("migrant_stock: index page unavailable, using fallback link", "err", err)
		return migStockFallbackURL
	}
	mt := migStockLinkRE.FindSubmatch(page)
	if mt == nil {
		slog.Warn("migrant_stock: no \"Destination and origin\" link on index page, using fallback link")
		return migStockFallbackURL
	}
	href := html.UnescapeString(string(mt[1]))
	if !strings.HasPrefix(href, "http") {
		href = migStockSiteRoot + strings.TrimPrefix(href, "/")
	}
	return href
}

// migYearCol is one year column of the header row, in sheet column order.
type migYearCol struct {
	col  string
	year int
}

// parseMigrantStockSheet reads Table 1's cells into the cache shape: the
// per-destination and per-origin "World" totals, and the named bilateral
// rows. See the package header for the column layout, the aggregate filter,
// and why totals are read rather than summed.
func parseMigrantStockSheet(rows map[int]map[string]string) (*migStockCache, error) {
	headerRow, err := migFindHeaderRow(rows)
	if err != nil {
		return nil, err
	}
	header := rows[headerRow]

	var cols []string
	for c := range header {
		cols = append(cols, c)
	}
	sort.Slice(cols, func(i, j int) bool { return migColToNum(cols[i]) < migColToNum(cols[j]) })

	var destNameCol, destCodeCol, originNameCol, originCodeCol string
	var yearCols []migYearCol
	for _, c := range cols {
		v := strings.TrimSpace(header[c])
		switch {
		case v == "Location code of destination":
			destCodeCol = c
		case v == "Location code of origin":
			originCodeCol = c
		case strings.Contains(v, "area of destination"):
			destNameCol = c
		case strings.Contains(v, "area of origin"):
			originNameCol = c
		default:
			if y, err := strconv.Atoi(v); err == nil && y >= 1900 && y <= 2100 {
				yearCols = append(yearCols, migYearCol{col: c, year: y})
			}
		}
	}
	if destNameCol == "" || destCodeCol == "" || originNameCol == "" || originCodeCol == "" {
		return nil, fmt.Errorf("header row %d is missing a destination/origin name or code column — the table shape changed", headerRow)
	}
	if len(yearCols) == 0 || len(yearCols)%3 != 0 {
		return nil, fmt.Errorf("%d year columns in header row %d do not split evenly into three sex panels — the table shape changed",
			len(yearCols), headerRow)
	}
	// yearCols is already in column order (cols was sorted first). The FIRST
	// third is "both sexes combined" — row 8's own merged-cell label sits
	// over its first column — with males and females repeating the same
	// year sequence after it. See the package header for why the latest year
	// is found this way rather than by column letter.
	both := yearCols[:len(yearCols)/3]
	var valueCol string
	var latestYear int
	for _, yc := range both {
		if yc.year > latestYear {
			latestYear, valueCol = yc.year, yc.col
		}
	}
	if valueCol == "" {
		return nil, fmt.Errorf("no year found in the both-sexes block of header row %d", headerRow)
	}

	var dataRows []int
	for r := range rows {
		if r > headerRow {
			dataRows = append(dataRows, r)
		}
	}
	sort.Ints(dataRows)

	totals := map[string]int64{}
	diaspora := map[string]int64{}
	var bilateral []migBilateral

	for _, r := range dataRows {
		cell := rows[r]
		destName := migTrimName(cell[destNameCol])
		originName := migTrimName(cell[originNameCol])
		if destName == "" || originName == "" {
			continue // a title, header or blank spacer line
		}
		destCode, err1 := strconv.Atoi(strings.TrimSpace(cell[destCodeCol]))
		originCode, err2 := strconv.Atoi(strings.TrimSpace(cell[originCodeCol]))
		if err1 != nil || err2 != nil {
			continue
		}
		// ".." (not available), "~" (privacy-suppressed, <5) and "—" (rounds
		// to zero but is not zero) are all text and all fail here — see the
		// package header. A genuine negative is not expected of a population
		// count and is treated the same as unparseable.
		value, ok := parseFloat(cell[valueCol])
		if !ok || value < 0 {
			continue
		}
		stock := int64(math.Round(value))

		switch {
		case destCode < 900 && originCode < 900:
			// A NAMED bilateral pair — see the package header for why this
			// is a curated subset, not the full cross-product.
			if destName == originName || stock <= 0 {
				continue
			}
			bilateral = append(bilateral, migBilateral{Dest: destName, Origin: originName, Stock: stock})
		case destCode < 900 && strings.EqualFold(originName, "World"):
			totals[destName] = stock
		case originCode < 900 && strings.EqualFold(destName, "World"):
			diaspora[originName] = stock
		default:
			// A region, income-group or residual aggregate on one or both
			// sides (location code >= 900) — none of the three facts this
			// layer wants.
		}
	}

	if len(totals) < 100 {
		return nil, fmt.Errorf("only %d destination totals found — the table shape changed", len(totals))
	}
	if len(bilateral) < 1000 {
		return nil, fmt.Errorf("only %d named bilateral rows found — the table shape changed", len(bilateral))
	}

	return &migStockCache{Year: latestYear, Totals: totals, Diaspora: diaspora, Bilateral: bilateral}, nil
}

// migFindHeaderRow returns the row number of the header row — the one
// carrying a cell that reads exactly "Index" — searched in the first 30 rows
// so a future edition adding or removing a title line does not break this.
func migFindHeaderRow(rows map[int]map[string]string) (int, error) {
	var nums []int
	for r := range rows {
		nums = append(nums, r)
	}
	sort.Ints(nums)
	for _, r := range nums {
		if r > 30 {
			break
		}
		for _, v := range rows[r] {
			if v == "Index" {
				return r, nil
			}
		}
	}
	return 0, fmt.Errorf(`no header row (a cell reading exactly "Index") found in the first 30 rows`)
}

// migTrimName strips the trailing "*" footnote marker UN DESA appends to
// about a third of destination and origin names (e.g. "United Kingdom*"),
// plus surrounding whitespace. The footnote itself just points at a coverage
// note on the Migrant notes sheet — nothing that changes what the row means.
func migTrimName(s string) string {
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "*"))
}

// migColToNum turns a spreadsheet column letter ("A", "Z", "AA", ...) into
// its 1-based position, so header cells can be read back out in the sheet's
// own left-to-right order.
func migColToNum(col string) int {
	n := 0
	for _, c := range col {
		n = n*26 + int(c-'A'+1)
	}
	return n
}
