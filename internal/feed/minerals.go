package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// World Mining Data — who mines the critical minerals, and how much of the
// world's supply that is.
//
// The number that matters here is not the tonnage but the SHARE: one country
// digging three quarters of the world's cobalt, or two thirds of its rare
// earths, is a chokepoint, and a chokepoint is what a sanctions row, a coup or
// an export licence turns into a price shock. Every mark is one country's
// slice of one commodity, drawn only where the slice is big enough to matter.
//
// THE SOURCE. World Mining Data is the Austrian ministry's (BMK) annual
// compilation of mine production for every commodity and country, the
// reference the USGS itself cites. The USGS Mineral Commodity Summaries are
// PDFs; WMD publishes spreadsheets, and one of them — table 6.5, "Share of
// World Mineral Production by Countries" — is exactly the concentration table
// this layer wants: one sheet per commodity, each country's production, its
// share of the world total, and the Herfindahl-Hirschman index of the whole
// market on the Total row. One 320 KB download covers everything.
//
// THE FORMAT. An .xlsx is a zip of XML, so it is read here with archive/zip
// and encoding/xml and no dependency: xl/workbook.xml names the sheets,
// xl/_rels/workbook.xml.rels maps each to a worksheet file, and cell text
// lives in xl/sharedStrings.xml, which a cell references by index when its
// type attribute is "s". Numbers are written inline.
//
// THE URL CARRIES THE YEAR. The 2025 edition's file is
// "6.5. Share_of_World_Mineral_Production_2024_by_Countries.xlsx"; next year
// the filename changes. So the data-section index page is fetched first and
// the current 6.5 link is taken from it, with last year's link as the
// fallback for when the index is down or has been redesigned.
const (
	wmdIndexURL = "https://www.world-mining-data.info/?World_Mining_Data___Data_Section"
	wmdSiteRoot = "https://www.world-mining-data.info/"
	// The known-good link as of the 2025 edition, used when discovery fails.
	wmdShareFallbackURL = wmdSiteRoot + "wmd/downloads/XLS/6.5.%20Share_of_World_Mineral_Production_2024_by_Countries.xlsx"
)

const (
	// Below five percent a producer is a participant, not a dependency: the
	// tail of a commodity's table is twenty countries at a percent or less,
	// and drawing them says nothing about concentration.
	mineralMinShare = 5.0

	mineralCacheFile = "wmd-shares.json"
	// The edition is annual; the cache is a week, comfortably under the
	// poll interval so a weekly poll actually refreshes the file.
	mineralCacheTTL = 6 * 24 * time.Hour
)

// The commodities the layer shows, by the sheet name WMD gives them. WMD
// splits the platinum group into Platinum and Palladium sheets (rhodium too,
// same producers), so "platinum-group" is two entries. The sheet name is
// matched exactly, after trimming; the second string is the label the layer
// uses, lower case because it sits mid-sentence.
var mineralSheets = []struct{ sheet, name string }{
	{"Cobalt", "cobalt"},
	{"Lithium (Li2O)", "lithium"},
	{"Rare Earths (REO)", "rare earths"},
	{"Graphite", "graphite"},
	{"Nickel", "nickel"},
	{"Copper", "copper"},
	{"Platinum", "platinum"},
	{"Palladium", "palladium"},
	{"Tungsten (W)", "tungsten"},
	{"Gallium", "gallium"},
	{"Germanium", "germanium"},
	{"Antimony", "antimony"},
	{"Manganese", "manganese"},
}

type MineralConcentration struct {
	client *http.Client
	geo    *geocoder
}

func NewMineralConcentration() *MineralConcentration {
	return &MineralConcentration{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (m *MineralConcentration) Name() string { return "mineral_concentration" }

// Weekly: the edition is annual and the cache holds it for six days, so a
// poll is a disk read and, once a week, one download.
func (m *MineralConcentration) Interval() time.Duration { return 7 * 24 * time.Hour }

// A cold run downloads the workbook and geocodes the few countries the
// shared table has not already met, at one request a second.
func (m *MineralConcentration) Timeout() time.Duration { return 4 * time.Minute }

// mineralShare is one row of one commodity sheet, as cached on disk.
type mineralShare struct {
	Commodity  string  `json:"commodity"`
	Country    string  `json:"country"` // as WMD writes it: "Congo, D.R."
	Unit       string  `json:"unit"`
	Production float64 `json:"production"`
	Share      float64 `json:"share_pct"`
	Rank       int     `json:"rank"`
	WorldTotal float64 `json:"world_total"`
	HHI        float64 `json:"hhi"` // market concentration, from the Total row
	Year       int     `json:"year"`
}

func (m *MineralConcentration) Fetch(ctx context.Context) ([]Point, error) {
	var shares []mineralShare
	if err := cachedJSON("mineral_concentration", mineralCacheFile, mineralCacheTTL, func() ([]byte, error) {
		rows, err := m.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(rows)
	}, &shares); err != nil {
		return nil, fmt.Errorf("mineral_concentration: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(shares))
	for _, s := range shares {
		if s.Share < mineralMinShare {
			continue
		}
		display, query := wmdCountry(s.Country)
		id := "country-name:" + strings.ToLower(query)
		loc, ok := m.geo.lookup(id)
		if !ok {
			loc, ok = m.geo.resolve(ctx, id, query, "")
		}
		if !ok {
			slog.Warn("mineral_concentration: country could not be placed",
				"country", s.Country, "commodity", s.Commodity)
			continue
		}
		points = append(points, Point{
			ID:  "mineral-" + slug(s.Commodity) + "-" + slug(query),
			Lat: loc.Lat,
			Lon: loc.Lon,
			Label: fmt.Sprintf("%s — %s, %.0f%% of world production (%d)",
				display, s.Commodity, s.Share, s.Year),
			Time: now,
			Props: map[string]any{
				"commodity":   s.Commodity,
				"share_pct":   round1(s.Share),
				"production":  s.Production,
				"unit":        s.Unit,
				"world_total": s.WorldTotal,
				"year":        s.Year,
				"rank":        s.Rank,
				"hhi":         round1(s.HHI),
				"country":     display,
				"precision":   "country",
				"source":      "World Mining Data (BMK Austria)",
			},
		})
	}
	m.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("mineral_concentration: no producer above %.0f%% in %d rows", mineralMinShare, len(shares))
	}
	return points, nil
}

// collect downloads the 6.5 workbook and reads the wanted sheets.
func (m *MineralConcentration) collect(ctx context.Context) ([]mineralShare, error) {
	u := m.discover(ctx)
	b, err := getBody(ctx, m.client, u, nil)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", u, err)
	}
	wb, err := openXLSX(b)
	if err != nil {
		return nil, fmt.Errorf("open workbook (%d bytes): %w", len(b), err)
	}

	// The year is in the filename; the sheet header ("Production 2024") is
	// checked as well, so a renamed file with the old content is caught.
	year := trailingYear(u)

	var out []mineralShare
	for _, want := range mineralSheets {
		rows, err := wb.sheet(want.sheet)
		if err != nil {
			slog.Warn("mineral_concentration: sheet unavailable", "sheet", want.sheet, "err", err)
			continue
		}
		shares := parseShareSheet(rows, want.name, year)
		if len(shares) == 0 {
			slog.Warn("mineral_concentration: sheet had no rows", "sheet", want.sheet)
			continue
		}
		out = append(out, shares...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("none of %d sheets parsed", len(mineralSheets))
	}
	return out, nil
}

// discover finds the current 6.5 link on the data-section page. The page is
// static HTML with plain hrefs; a single regexp is all the scraping there is.
// Any failure falls back to the last known link rather than failing the poll.
func (m *MineralConcentration) discover(ctx context.Context) string {
	page, err := getBody(ctx, m.client, wmdIndexURL, nil)
	if err != nil {
		slog.Warn("mineral_concentration: index page unavailable, using fallback link", "err", err)
		return wmdShareFallbackURL
	}
	mt := regexp.MustCompile(`href="([^"]*6\.5\.[^"]*\.xlsx)"`).FindSubmatch(page)
	if mt == nil {
		slog.Warn("mineral_concentration: no 6.5 link on index page, using fallback link")
		return wmdShareFallbackURL
	}
	href := html.UnescapeString(string(mt[1]))
	if !strings.HasPrefix(href, "http") {
		href = wmdSiteRoot + strings.TrimPrefix(href, "/")
	}
	// The filename has a space after "6.5." — served fine once escaped.
	return strings.ReplaceAll(href, " ", "%20")
}

// parseShareSheet reads one commodity sheet. Layout, from the sheet's own
// title row: A rank this year, B rank last year (as "(  3)"), C country,
// D unit, E production, F share %, G cumulative %, H HHI contribution. Row 1
// is the title, row 2 the headers, then one row per producer, then a "Total"
// row with the world figure in E and the market HHI in H.
func parseShareSheet(rows map[int]map[string]string, commodity string, year int) []mineralShare {
	if h, ok := rows[2]; ok {
		if y := trailingYear(h["E"]); y > 0 {
			year = y
		}
	}
	var out []mineralShare
	var total, hhi float64
	for _, r := range rows {
		c := strings.TrimSpace(r["C"])
		if c == "" {
			continue
		}
		if strings.EqualFold(c, "Total") {
			total, _ = parseFloat(r["E"])
			hhi, _ = parseFloat(r["H"])
			continue
		}
		rank, err := strconv.Atoi(strings.TrimSpace(r["A"]))
		if err != nil {
			continue // title, header, or a footnote line
		}
		prod, _ := parseFloat(r["E"])
		share, ok := parseFloat(r["F"])
		if !ok {
			continue
		}
		out = append(out, mineralShare{
			Commodity:  commodity,
			Country:    c,
			Unit:       wmdUnit(r["D"]),
			Production: prod,
			Share:      share,
			Rank:       rank,
			Year:       year,
		})
	}
	for i := range out {
		out[i].WorldTotal = total
		out[i].HHI = hhi
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rank < out[j].Rank })
	return out
}

// wmdCountry turns WMD's sorted-list spellings into a name to show and a
// name the gazetteer knows. "Congo, D.R." is the one that matters: the
// geocoder insists on a real country for country-name keys, and the bare
// "Congo" it would otherwise see is the OTHER Congo.
func wmdCountry(raw string) (display, query string) {
	s := strings.TrimSpace(raw)
	switch s {
	case "Congo, D.R.", "Congo, Dem. Rep.":
		return "DR Congo", "Democratic Republic of the Congo"
	case "Congo, Rep.", "Congo":
		return "Rep. Congo", "Republic of the Congo"
	case "Korea, North":
		return "North Korea", "North Korea"
	case "Korea, South":
		return "South Korea", "South Korea"
	case "United States":
		return "United States", "United States"
	}
	// "Name, Qualifier" in general reads better as "Qualifier Name"; the
	// gazetteer handles either.
	if i := strings.Index(s, ", "); i > 0 {
		q := s[i+2:]
		return q + " " + s[:i], q + " " + s[:i]
	}
	return s, s
}

// wmdUnit shortens the source's unit labels: "metr. t" is a metric tonne.
func wmdUnit(u string) string {
	u = strings.TrimSpace(u)
	if u == "metr. t" {
		return "t"
	}
	return u
}

// trailingYear finds a four-digit 20xx year anywhere in s, last one wins:
// "Production 2024", or a filename ending "_2024_by_Countries.xlsx".
func trailingYear(s string) int {
	ms := regexp.MustCompile(`20\d\d`).FindAllString(s, -1)
	if len(ms) == 0 {
		return 0
	}
	y, _ := strconv.Atoi(ms[len(ms)-1])
	return y
}

// ---- a minimal .xlsx reader --------------------------------------------
//
// Enough of the Office Open XML spreadsheet format to read a table: sheet
// names, the shared-string table, and the cells of one sheet as text. Not
// handled, because WMD's files do not use them: inline strings (t="inlineStr"),
// formula results with cached text (t="str"), dates, and styles — a date cell
// would come back as its serial number.

type xlsxBook struct {
	files   map[string]*zip.File
	strings []string
	sheets  map[string]string // sheet name -> worksheet path inside the zip
}

func openXLSX(b []byte) (*xlsxBook, error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	wb := &xlsxBook{files: map[string]*zip.File{}, sheets: map[string]string{}}
	for _, f := range zr.File {
		wb.files[f.Name] = f
	}

	// Which sheet is which file: workbook.xml gives name -> r:id, the rels
	// file gives r:id -> worksheets/sheetN.xml. The numbering usually lines
	// up (sheet3 is the third tab) but nothing guarantees it, hence the rels.
	var book struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := wb.decode("xl/workbook.xml", &book); err != nil {
		return nil, err
	}
	var rels struct {
		Rels []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := wb.decode("xl/_rels/workbook.xml.rels", &rels); err != nil {
		return nil, err
	}
	target := map[string]string{}
	for _, r := range rels.Rels {
		t := r.Target
		if strings.HasPrefix(t, "/") {
			t = strings.TrimPrefix(t, "/")
		} else {
			t = "xl/" + t
		}
		target[r.ID] = t
	}
	for _, s := range book.Sheets {
		if t, ok := target[s.RID]; ok {
			wb.sheets[strings.TrimSpace(s.Name)] = t
		}
	}

	// Shared strings: <si><t>text</t></si>, or rich text split into runs
	// <si><r><t>part</t></r><r><t>part</t></r></si>, joined back together.
	var sst struct {
		SI []struct {
			T []string `xml:"t"`
			R []struct {
				T string `xml:"t"`
			} `xml:"r"`
		} `xml:"si"`
	}
	if _, ok := wb.files["xl/sharedStrings.xml"]; ok {
		if err := wb.decode("xl/sharedStrings.xml", &sst); err != nil {
			return nil, err
		}
	}
	for _, si := range sst.SI {
		var sb strings.Builder
		for _, t := range si.T {
			sb.WriteString(t)
		}
		for _, r := range si.R {
			sb.WriteString(r.T)
		}
		wb.strings = append(wb.strings, sb.String())
	}
	return wb, nil
}

func (wb *xlsxBook) decode(name string, v any) error {
	f, ok := wb.files[name]
	if !ok {
		return fmt.Errorf("%s: not in archive", name)
	}
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// sheet returns a named sheet's cells as text, row number -> column letters
// -> value. Shared-string cells are resolved; everything else is the raw
// <v> text, which for a number is its full-precision decimal form.
func (wb *xlsxBook) sheet(name string) (map[int]map[string]string, error) {
	path, ok := wb.sheets[name]
	if !ok {
		return nil, fmt.Errorf("no sheet named %q", name)
	}
	var ws struct {
		Rows []struct {
			Cells []struct {
				R string `xml:"r,attr"`
				T string `xml:"t,attr"`
				V string `xml:"v"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := wb.decode(path, &ws); err != nil {
		return nil, err
	}
	out := map[int]map[string]string{}
	for _, row := range ws.Rows {
		for _, c := range row.Cells {
			if c.V == "" {
				continue
			}
			col, rowN := splitCellRef(c.R)
			if rowN == 0 {
				continue
			}
			v := c.V
			if c.T == "s" {
				i, err := strconv.Atoi(v)
				if err != nil || i < 0 || i >= len(wb.strings) {
					continue
				}
				v = wb.strings[i]
			}
			if out[rowN] == nil {
				out[rowN] = map[string]string{}
			}
			out[rowN][col] = v
		}
	}
	return out, nil
}

// splitCellRef turns "AB12" into ("AB", 12).
func splitCellRef(ref string) (string, int) {
	i := 0
	for i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z' {
		i++
	}
	n, err := strconv.Atoi(ref[i:])
	if err != nil {
		return "", 0
	}
	return ref[:i], n
}
