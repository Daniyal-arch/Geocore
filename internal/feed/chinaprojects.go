package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html"
	"io"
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

// China's overseas development finance — the AidData Global Chinese
// Development Finance Dataset (GCDF) 3.0: every loan and grant China's state
// apparatus is known to have committed abroad since 2000, coded from customs
// records, contracts, project sites and news, because Beijing does not
// publish this itself. Each project draws as an arc from Beijing to the
// recipient, so the map answers the question a single country dot cannot:
// how much, doing what, and how far along.
//
// THE SOURCE. AidData (William & Mary) tracks Chinese official finance the
// OECD DAC cannot, because China is not a DAC member and does not report to
// it. Version 3.0 (released 2023) runs 2000-2021 and is the successor to the
// dataset an earlier attempt at this source found stuck resolving
// sharedStrings on — that attempt had the right idea and the wrong plan: the
// workbook is large (44 MB of worksheet XML) but archive/zip and
// encoding/xml read it exactly the way minerals.go already does, just
// against a bigger sheet.
//
// THE PAGE, THE ZIP, THE WORKBOOK. The dataset page at aiddata.org links one
// file: a ZIP (not a bare .xlsx) containing the workbook, two PDFs, and two
// "ADM Location Data" CSVs the main table does not carry lat/lon in. One GET
// for the page to find the current link (discover, below), one GET for the
// ZIP — both files are read out of its bytes with archive/zip, nothing is
// written to disk, and nothing beyond the standard library touches either.
//
// TRAP: THE ZIP HAS A __MACOSX RESOURCE-FORK TWIN OF EVERY FILE, AND THE
// TWIN'S NAME PASSES A NAIVE SUFFIX MATCH. Whoever built this ZIP did it on a
// Mac: alongside
// "AidDatasGlobalChineseDevelopmentFinanceDataset_v3.0.xlsx" (26 MB) sits
// "__MACOSX/.../._AidDatasGlobalChineseDevelopmentFinanceDataset_v3.0.xlsx"
// (344 bytes) — same suffix, same basename with a "._" prefix, a Finder
// attribute file that is not a workbook at all. archive/zip.Reader would
// happily hand either to a HasSuffix(".xlsx") check; the wrong one decodes
// to zero sheets with no error a caller would notice until the count of
// points came back at zero. zipRealFile below is the guard: skip
// "__MACOSX/" and any basename starting "._" BEFORE matching a suffix.
//
// TRAP: NO ROW CARRIES ITS OWN COORDINATES. The GCDF_3.0 sheet's 126 columns
// (checked directly against the header row) have no Latitude or Longitude —
// only a "Geographic Level of Precision Available" flag and an "ADM1/ADM2
// Level Available" flag pointing at the separate location CSVs. Those CSVs
// are a SPLIT, not a lookup: a project touching several provinces gets one
// row per province with an even_split_ratio, because AidData divides its
// commitment value across the places it happened rather than picking one.
// This layer is not in the business of splitting one project into several
// map marks, so it takes the ADM1 row with the largest even_split_ratio per
// project as that project's site — the plurality location, not the whole
// truth — and falls back to the recipient's capital (from the shared
// country table) for the roughly half of projects ADM1 never placed at all.
//
// TRAP: RECIPIENT ISO-3 IS SOMETIMES BLANK. Regional umbrella commitments
// ("Africa, regional", "Multi-Region", and similar) carry no ISO-3 because
// they have no single recipient — about a hundred rows out of several
// thousand. They cannot be drawn as an arc to one country and are skipped,
// logged as unresolved like any other name the shared table cannot place.
//
// AMOUNT IS CONSTANT 2021 USD, not the original-currency or nominal figure,
// so a 2005 commitment and a 2021 one are comparable on the same map without
// a reader doing inflation arithmetic in their head.
//
// LICENCE. AidData publishes GCDF 3.0 under CC BY 4.0: reuse is permitted
// with attribution, which is the source string carried on every point.
const (
	chinaProjectsPageURL = "https://www.aiddata.org/data/aiddatas-global-chinese-development-finance-dataset-version-3-0"

	// The known-good bulk-download link as of the 3.0 release, used when the
	// page's own link cannot be found — the same belt-and-braces discover()
	// pattern as World Mining Data in minerals.go.
	chinaProjectsFallbackZipURL = "https://docs.aiddata.org/ad4/datasets/AidDatas_Global_Chinese_Development_Finance_Dataset_Version_3_0.zip"

	// The workbook's data sheet, by name, inside the archive.
	chinaProjectsSheet = "GCDF_3.0"

	// GCDF 3.0 is a closed, dated release (2000-2021); nothing about it
	// changes week to week. The poll interval and cache TTL exist so a
	// process restart does not re-pull a 27 MB ZIP, matching the courtesy
	// diskcache.go documents for every other slow-changing source.
	chinaProjectsCacheFile = "aiddata-gcdf3.json"
	chinaProjectsCacheTTL  = 7 * 24 * time.Hour

	// A project below eight figures is routine trade financing, not the kind
	// of commitment this map exists to show; ten million dollars is the
	// floor debt.go and mineral_concentration.go both use for "big enough to
	// matter" on this same globe.
	chinaProjectsMinAmountUSD = 10_000_000.0

	// A defensive ceiling, not a number the current release comes near
	// (roughly 5,800 rows clear the status and amount filters as of 3.0).
	// If a future edition widens the years covered and pushes past it, the
	// largest commitments are kept and the rest logged, rather than handing
	// the globe an unbounded feed.
	chinaProjectsBudget = 6000
)

// chinaProjectsStatuses is the set of GCDF status values this layer draws.
// AidData also codes "Pipeline: Pledge" — an announcement with no financing
// agreement behind it yet — which is excluded here as too soft a commitment
// to plot beside signed loans; the four (five, counting Pipeline: Commitment
// once agreements exist) below are the ones with a real transaction or a
// real cancellation behind them.
var chinaProjectsStatuses = map[string]bool{
	"Completion":           true,
	"Implementation":       true,
	"Pipeline: Commitment": true,
	"Cancelled":            true,
	"Suspended":            true,
}

// chinaProject is one GCDF row in the shape written to the cache: already
// filtered to the wanted statuses and amount floor, already joined to its
// best ADM1 site if it has one. Country resolution is deliberately NOT baked
// in here — it happens in Fetch, against the shared table live, so a country
// the table could not place on the day of a cold download is not stuck
// unplaced for the rest of the cache's week.
type chinaProject struct {
	ID        string  `json:"id"`
	Recipient string  `json:"recipient"`
	ISO3      string  `json:"iso3"`
	Title     string  `json:"title"`
	Sector    string  `json:"sector"`
	Status    string  `json:"status"`
	FlowType  string  `json:"flow_type"`
	Funder    string  `json:"funder"`
	AmountUSD float64 `json:"amount_usd"`
	Year      int     `json:"year"`
	HasSite   bool    `json:"has_site,omitempty"`
	SiteLat   float64 `json:"site_lat,omitempty"`
	SiteLon   float64 `json:"site_lon,omitempty"`
}

// ChinaProjects publishes one point and one Beijing-to-recipient arc per
// qualifying GCDF 3.0 project.
type ChinaProjects struct {
	client *http.Client

	// FetchRoutes is called by the poller immediately after Fetch and wants
	// the arcs built during that same Fetch — the same one-poll-one-download
	// pattern basins.go and eez.go use, rather than a second trip through
	// the cache.
	mu     sync.RWMutex
	routes []Route
}

func NewChinaProjects() *ChinaProjects {
	// The ZIP is ~27 MB; five minutes covers a slow link with room left in
	// the ten-minute Timeout for the workbook and CSV parse that follow.
	return &ChinaProjects{client: NewClient(5 * time.Minute)}
}

func (c *ChinaProjects) Name() string { return "china_projects" }

// Interval matches the cache TTL: GCDF 3.0 is a static release, so a weekly
// poll only needs to exist so a restarted process re-reads the disk cache
// rather than starting cold.
func (c *ChinaProjects) Interval() time.Duration { return chinaProjectsCacheTTL }

// Timeout covers a cold run: page discovery, the 27 MB ZIP, and parsing a
// 44 MB worksheet. A warm run is a disk read and takes none of this.
func (c *ChinaProjects) Timeout() time.Duration { return 10 * time.Minute }

// Fetch resolves every project's recipient against the shared country table,
// places it at its project site or its recipient's capital, and parks the
// matching arcs for FetchRoutes.
func (c *ChinaProjects) Fetch(ctx context.Context) ([]Point, error) {
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("china_projects: country table: %w", err)
		}
	}
	beijing, ok := countries.ByISO3("CHN")
	if !ok {
		return nil, fmt.Errorf("china_projects: shared country table has no entry for CHN")
	}

	var rows []chinaProject
	if err := cachedJSON("china_projects", chinaProjectsCacheFile, chinaProjectsCacheTTL, func() ([]byte, error) {
		return c.download(ctx)
	}, &rows); err != nil {
		return nil, fmt.Errorf("china_projects: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(rows))
	routes := make([]Route, 0, len(rows))
	statusCounts := map[string]int{}
	byRecipientAmt := map[string]float64{}
	var siteCount, capitalCount int
	unresolved := map[string]int{}

	for _, r := range rows {
		dest, ok := countries.Resolve(r.ISO3)
		if !ok {
			dest, ok = countries.Resolve(r.Recipient)
		}
		if !ok {
			unresolved[r.Recipient]++
			continue
		}

		var lat, lon float64
		var precision string
		if r.HasSite {
			lat, lon, precision = r.SiteLat, r.SiteLon, "project site"
			siteCount++
		} else {
			// TRAP: a handful of the shared table's own rows carry a blank
			// capital, not a missing one — West Bank and Gaza (PSE) is the
			// case that showed up live, the World Bank's table has no
			// capitalCity for it at all. countries.go documents this exact
			// gap; ByISO3/Resolve still return ok=true because the NAME
			// resolves fine, so the zero-value 0,0 has to be caught here
			// rather than trusted as a real coordinate.
			if dest.Lat == 0 && dest.Lon == 0 {
				unresolved[r.Recipient+" (no capital coordinates in shared table)"]++
				continue
			}
			lat, lon, precision = dest.Lat, dest.Lon, "country"
			capitalCount++
		}

		id := "aiddata-" + r.ID
		label := r.Title
		if label == "" {
			label = r.Recipient
		}

		points = append(points, Point{
			ID:    id,
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Time:  now,
			Props: chinaProjectProps(r, dest.ISO3, precision, false),
		})

		routes = append(routes, Route{
			ID:    id,
			Label: label,
			Segments: []Segment{{
				Coord{beijing.Lon, beijing.Lat},
				Coord{lon, lat},
			}},
			Props: chinaProjectProps(r, dest.ISO3, precision, true),
		})

		statusCounts[r.Status]++
		byRecipientAmt[r.Recipient] += r.AmountUSD
	}

	c.mu.Lock()
	c.routes = routes
	c.mu.Unlock()

	if len(unresolved) > 0 {
		names := make([]string, 0, len(unresolved))
		for n := range unresolved {
			names = append(names, n)
		}
		sort.Strings(names)
		slog.Warn("china_projects: recipients the shared country table could not place",
			"count", len(unresolved), "names", strings.Join(names, "; "))
	}

	slog.Info("china_projects: built", "points", len(points), "routes", len(routes),
		"by_status", fmt.Sprintf("%v", statusCounts),
		"project_site", siteCount, "recipient_capital", capitalCount)

	if len(points) == 0 {
		return nil, fmt.Errorf("china_projects: no project resolved to a country")
	}
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (c *ChinaProjects) FetchRoutes(ctx context.Context) ([]Route, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.routes, nil
}

// chinaProjectProps builds the property map shared by a project's point and
// its arc. Called once per side so the two never alias the same map — Props
// is `map[string]any` and a shared instance mutated for one would silently
// mutate the other.
// sectorGroup buckets AidData's 22 raw CRS-style sector names (measured
// live: TRANSPORT AND STORAGE, ENERGY, INDUSTRY/MINING/CONSTRUCTION,
// COMMUNICATIONS, BANKING AND FINANCIAL SERVICES, HEALTH, EDUCATION,
// WATER SUPPLY AND SANITATION, and a dozen smaller ones) into eight groups
// a legend can hold and a colour can distinguish. This, not `status`, is
// what the map now categorises and colours by — see the comment on
// chinaProjectProps for why.
func sectorGroup(sector string) string {
	s := strings.ToUpper(sector)
	switch {
	case strings.Contains(s, "TRANSPORT"):
		return "Transport"
	case strings.Contains(s, "ENERGY"):
		return "Energy"
	case strings.Contains(s, "WATER"):
		return "Water & Sanitation"
	case strings.Contains(s, "MINING") || strings.Contains(s, "CONSTRUCTION") || strings.Contains(s, "INDUSTRY"):
		return "Mining & Industry"
	case strings.Contains(s, "COMMUNICATIONS"):
		return "Communications"
	case strings.Contains(s, "HEALTH") || strings.Contains(s, "EDUCATION") || strings.Contains(s, "SOCIAL") ||
		strings.Contains(s, "GOVERNMENT") || strings.Contains(s, "EMERGENCY") || strings.Contains(s, "FOOD") ||
		strings.Contains(s, "RECONSTRUCTION") || strings.Contains(s, "DISASTER") || strings.Contains(s, "ENVIRONMENTAL"):
		return "Social & Public Services"
	case strings.Contains(s, "BANKING") || strings.Contains(s, "FINANCIAL") || strings.Contains(s, "DEBT") ||
		strings.Contains(s, "BUDGET") || strings.Contains(s, "TRADE POLICIES"):
		return "Finance & Budget"
	default:
		// AGRICULTURE, BUSINESS AND OTHER SERVICES, UNALLOCATED/UNSPECIFIED,
		// OTHER MULTISECTOR, and anything the codebook adds later.
		return "Other"
	}
}

func chinaProjectProps(r chinaProject, toISO3, precision string, route bool) map[string]any {
	p := map[string]any{
		"recipient": r.Recipient,
		"to":        toISO3,
		"from":      "CHN",
		"title":     r.Title,
		"sector":    r.Sector,
		// sector_group is what the map actually colours and groups by — see
		// sectorGroup's doc comment. "status" alone (Completion/Implementation/
		// Pipeline) made every mark on the globe look identical regardless of
		// whether it financed a railway, a dam or a budget top-up, which read
		// as "these are all just loans" even though the underlying record
		// names the actual project (KANUPP, the Sukkur-Multan Highway,
		// CPEC...). sector_group is the fix; sector keeps the raw AidData text.
		"sector_group": sectorGroup(r.Sector),
		"amount_usd":   int64(math.Round(r.AmountUSD)),
		"year":         r.Year,
		"status":       r.Status,
		"flow_type":    r.FlowType,
		"funder":       r.Funder,
		"precision":    precision,
		"source":       "AidData GCDF 3.0, CC BY 4.0",
	}
	if route {
		p["direction"] = "out"
	}
	return p
}

// download fetches the ZIP, reads the workbook and the ADM1 location CSV
// straight out of its bytes, joins them, filters to the wanted statuses and
// amount floor, and returns the REDUCED result — this is what cachedJSON
// writes to disk, not the raw 27 MB archive, so a warm poll never re-parses
// the workbook at all.
func (c *ChinaProjects) download(ctx context.Context) ([]byte, error) {
	u := c.discover(ctx)
	b, err := getBody(ctx, c.client, u, nil)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", u, err)
	}

	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("open zip (%d bytes): %w", len(b), err)
	}

	var xlsxFile, adm1File *zip.File
	for _, f := range zr.File {
		if !zipRealFile(f.Name) {
			continue // a __MACOSX resource-fork twin, not real data
		}
		switch {
		case strings.HasSuffix(f.Name, ".xlsx"):
			xlsxFile = f
		case strings.HasSuffix(f.Name, "ADM1_Locations.csv"):
			adm1File = f
		}
	}
	if xlsxFile == nil {
		return nil, fmt.Errorf("no .xlsx in zip (%d entries)", len(zr.File))
	}

	xlsxBytes, err := readZipFile(xlsxFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", xlsxFile.Name, err)
	}
	wb, err := openXLSX(xlsxBytes)
	if err != nil {
		return nil, fmt.Errorf("open workbook (%d bytes): %w", len(xlsxBytes), err)
	}
	sheet, err := wb.sheet(chinaProjectsSheet)
	if err != nil {
		return nil, fmt.Errorf("sheet %q: %w", chinaProjectsSheet, err)
	}
	if len(sheet) < 1000 {
		return nil, fmt.Errorf("sheet %q has only %d rows, want thousands", chinaProjectsSheet, len(sheet))
	}

	// The site join is a bonus: a bad or absent ADM1 file costs every
	// project its site precision, not the whole poll — everything still
	// places at its recipient's capital.
	var sites map[string]admSite
	if adm1File != nil {
		adm1Bytes, err := readZipFile(adm1File)
		if err == nil {
			sites, err = parseADM1(adm1Bytes)
		}
		if err != nil {
			slog.Warn("china_projects: ADM1 site data unavailable, every project will place at its capital", "err", err)
			sites = nil
		}
	} else {
		slog.Warn("china_projects: no ADM1 CSV in zip, every project will place at its capital")
	}

	rows := parseGCDFRows(sheet, sites)
	if len(rows) == 0 {
		return nil, fmt.Errorf("no rows survived the status/amount filter out of %d sheet rows", len(sheet))
	}

	// Defensive ceiling: keep the largest commitments if a future edition
	// ever pushes past budget, rather than serving an unbounded feed.
	if len(rows) > chinaProjectsBudget {
		sort.Slice(rows, func(i, j int) bool { return rows[i].AmountUSD > rows[j].AmountUSD })
		slog.Warn("china_projects: over budget, keeping the largest commitments",
			"rows", len(rows), "budget", chinaProjectsBudget)
		rows = rows[:chinaProjectsBudget]
	}

	slog.Info("china_projects: downloaded", "url", u, "sheet_rows", len(sheet),
		"kept", len(rows), "with_site", countSites(rows))
	return json.Marshal(rows)
}

// discover finds the current bulk-download link on the dataset page. The
// page is static HTML with plain hrefs; preferring a link whose URL mentions
// "chinese" is what tells the real dataset ZIP apart from an unrelated
// .xlsx/.zip elsewhere on the page. Any failure falls back to the last
// known-good link rather than failing the poll — the same shape as
// World Mining Data's discover() in minerals.go.
func (c *ChinaProjects) discover(ctx context.Context) string {
	page, err := getBody(ctx, c.client, chinaProjectsPageURL, nil)
	if err != nil {
		slog.Warn("china_projects: data page unavailable, using fallback link", "err", err)
		return chinaProjectsFallbackZipURL
	}
	matches := regexp.MustCompile(`href="([^"]+\.(?:zip|xlsx))"`).FindAllSubmatch(page, -1)
	var href string
	for _, m := range matches {
		h := string(m[1])
		if strings.Contains(strings.ToLower(h), "chinese") {
			href = h
			break
		}
	}
	if href == "" && len(matches) > 0 {
		href = string(matches[0][1])
	}
	if href == "" {
		slog.Warn("china_projects: no bulk-download link on data page, using fallback link")
		return chinaProjectsFallbackZipURL
	}
	href = html.UnescapeString(href)
	if !strings.HasPrefix(href, "http") {
		href = "https://www.aiddata.org" + strings.TrimPrefix(href, "/")
	}
	return href
}

// zipRealFile reports whether a zip entry is real data rather than a macOS
// "__MACOSX" resource-fork twin — see the TRAP comment at the top of this
// file. A naive HasSuffix(".xlsx") or HasSuffix("_Locations.csv") check
// matches both the real file and its twin; this must run first.
func zipRealFile(name string) bool {
	if strings.HasPrefix(name, "__MACOSX/") {
		return false
	}
	base := name
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		base = name[i+1:]
	}
	return !strings.HasPrefix(base, "._")
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// admSite is one project's best ADM1 placement: the shape with the largest
// even_split_ratio, i.e. the province the project is most associated with —
// see the TRAP comment above on why this is a plurality, not a full split.
type admSite struct {
	lat, lon, ratio float64
}

// parseADM1 reads GCDF_3.0_ADM1_Locations.csv and keeps, per AidData record
// id, only the row with the largest even_split_ratio.
func parseADM1(b []byte) (map[string]admSite, error) {
	r := csv.NewReader(bytes.NewReader(b))
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}
	for _, want := range []string{"id", "even_split_ratio", "centroid_latitude", "centroid_longitude"} {
		if _, ok := col[want]; !ok {
			return nil, fmt.Errorf("no %q column in header %q", want, header)
		}
	}

	out := map[string]admSite{}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue // a malformed row costs one placement, not the file
		}
		id := strings.TrimSpace(get(rec, col["id"]))
		lat, latOK := parseFloat(get(rec, col["centroid_latitude"]))
		lon, lonOK := parseFloat(get(rec, col["centroid_longitude"]))
		if id == "" || !latOK || !lonOK {
			continue
		}
		ratio, _ := parseFloat(get(rec, col["even_split_ratio"]))
		if cur, ok := out[id]; !ok || ratio > cur.ratio {
			out[id] = admSite{lat: lat, lon: lon, ratio: ratio}
		}
	}
	return out, nil
}

func get(rec []string, i int) string {
	if i < 0 || i >= len(rec) {
		return ""
	}
	return rec[i]
}

// GCDF_3.0 column letters, fixed by the header row of the 3.0 release —
// checked directly against it, not guessed from the field-definitions PDF.
// A column moving in a future edition breaks these silently; parseGCDFRows'
// row-1000 sanity check in download() is the tripwire.
const (
	colRecordID  = "A"
	colRecipient = "F"
	colISO3      = "G"
	colYear      = "I"
	colTitle     = "L"
	colStatus    = "O"
	colFlowType  = "Q"
	colSector    = "V"
	colFunder    = "Y"
	colAmountUSD = "AZ" // Amount (Constant USD 2021)
)

// parseGCDFRows turns the raw sheet (row number -> column letter -> text,
// exactly as minerals.go's xlsxBook.sheet returns it) into filtered project
// records, joined to their ADM1 site where one exists.
//
// Row 1 is the header; its cells are column names rather than data and are
// skipped explicitly, though in practice every one of them would fail the
// status/amount filter on its own and cost nothing left unskipped.
func parseGCDFRows(sheet map[int]map[string]string, sites map[string]admSite) []chinaProject {
	var out []chinaProject
	for rowNum, row := range sheet {
		if rowNum == 1 {
			continue
		}
		id := strings.TrimSpace(row[colRecordID])
		if id == "" {
			continue
		}
		status := row[colStatus]
		if !chinaProjectsStatuses[status] {
			continue
		}
		amount, ok := parseFloat(row[colAmountUSD])
		if !ok || amount < chinaProjectsMinAmountUSD {
			continue
		}
		year, _ := strconv.Atoi(strings.TrimSpace(row[colYear]))

		p := chinaProject{
			ID:        id,
			Recipient: strings.TrimSpace(row[colRecipient]),
			ISO3:      strings.ToUpper(strings.TrimSpace(row[colISO3])),
			Title:     strings.TrimSpace(row[colTitle]),
			Sector:    strings.TrimSpace(row[colSector]),
			Status:    status,
			FlowType:  strings.TrimSpace(row[colFlowType]),
			Funder:    strings.TrimSpace(row[colFunder]),
			AmountUSD: amount,
			Year:      year,
		}
		if s, ok := sites[id]; ok {
			p.HasSite, p.SiteLat, p.SiteLon = true, s.lat, s.lon
		}
		out = append(out, p)
	}
	return out
}

func countSites(rows []chinaProject) int {
	n := 0
	for _, r := range rows {
		if r.HasSite {
			n++
		}
	}
	return n
}
