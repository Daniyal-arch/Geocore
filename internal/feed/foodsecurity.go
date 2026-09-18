package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FAOSTAT — how much of a country's cereal supply arrives by ship.
//
// The intelligence here is DEPENDENCE, not volume. China imports more grain
// than anyone and could stop tomorrow; Egypt imports less and could not. The
// number that says which is which is FAO's cereal import dependency ratio —
// imports as a share of what the country actually has to eat, feed and plant:
//
//	IDR = imports / (production + imports − exports) × 100
//
// It is a three-year average, published in the Suite of Food Security
// Indicators (FAOSTAT domain FS), and it is the indicator behind "which
// countries are exposed when the Black Sea closes". Two companions come from
// the same file: the value of food imports as a share of merchandise EXPORT
// earnings, which is whether the country can pay for what it must buy (Yemen
// spends four times its export income on food), and the share of the diet
// that is cereals, roots and tubers, which is how much a grain shock hurts.
// Country-level by nature; the mark goes on the country and says so.
//
// WHY THE BULK FILE AND NOT THE API. FAOSTAT's documented JSON API no longer
// exists in keyless form. The old host, fenixservices.fao.org/faostat/api/v1,
// answers HTTP 521 (Cloudflare: origin down) for every path, and has for some
// time. Its replacement, faostatservices.fao.org/api/v1, answers 401 "Missing
// Authorization Header" from a CloudFront Lambda for everything including the
// code-list definitions — the FAOSTAT web app injects a token, and a token
// scraped from someone else's front end is not a keyless source. What IS
// keyless, stable and versioned is the bulk download host: plain S3 behind
// CloudFront, ETag and Last-Modified on every object, and the whole Food
// Security domain in a 2.2 MB zip. The 420 MB trade matrix on the same host
// is what a per-supplier breakdown would need, and is out of reach for a
// daily poll — so this layer says how exposed a country is, not to whom.
//
// One download a day, parsed once, cached as the reduced records.
const foodBulkURL = "https://bulks-faostat.fao.org/production/Food_Security_Data_E_All_Data_(Normalized).zip"

const (
	foodCacheFile = "food-dependence.json"
	// Twenty hours, under the 24 h interval, so a poll that lands exactly a day
	// after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL and skipping the network for another day.
	foodCacheTTL = 20 * time.Hour
	// The file goes back to 2000-2002. Ten windows is a decade of trend, which
	// is what the series is for; twenty-two is a scrollbar.
	foodSeriesFrom = 2012
)

// Item codes in the FS domain. Everything in FAOSTAT is a numeric code —
// areas, items, elements — and the human text beside each is a convenience
// that has been reworded between vintages. Match on the code.
const (
	foodItemCerealIDR  = "21035" // Cereal import dependency ratio (percent) (3-year average)
	foodItemImportsExp = "21033" // Value of food imports in total merchandise exports (percent) (3-year average)
	foodItemCerealDiet = "21012" // Share of dietary energy supply derived from cereals, roots and tubers (percent) (3-year average)
)

type FoodDependence struct {
	client *http.Client
	geo    *geocoder
}

func NewFoodDependence() *FoodDependence {
	return &FoodDependence{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (f *FoodDependence) Name() string { return "food_dependence" }

// The file is republished once or twice a year; the poll is daily so that a
// new vintage is picked up within a day of appearing, and no more often
// because there is nothing to pick up in between.
func (f *FoodDependence) Interval() time.Duration { return 24 * time.Hour }

// The first run geocodes whatever countries the shared table has not already
// met, at one Nominatim request a second — around two hundred countries, of
// which the displacement and outbreak feeds have usually placed half. After
// that the table is on disk and a poll takes the download and a few seconds
// of CSV.
func (f *FoodDependence) Timeout() time.Duration { return 8 * time.Minute }

// foodRecord is what survives the 52 MB CSV: one country, three indicators,
// each as window -> value. Windows are the three-year labels FAO prints,
// "2021-2023", which sort correctly as strings and read correctly as periods.
type foodRecord struct {
	M49    string             `json:"m49"`
	Area   int                `json:"area"` // FAO's own area code
	Name   string             `json:"name"` // FAO's statistical name
	Series map[string]float64 `json:"series"`
	// The two companions, kept as small series too so that "latest" can be
	// found per indicator: coverage differs, and a country with a 2021-2023
	// dependency ratio may have its last import bill in 2020-2022.
	ImportsVsExports map[string]float64 `json:"imports_vs_exports,omitempty"`
	CerealDiet       map[string]float64 `json:"cereal_diet,omitempty"`
}

func (f *FoodDependence) Fetch(ctx context.Context) ([]Point, error) {
	var records []foodRecord
	if err := cachedJSON("food_dependence", foodCacheFile, foodCacheTTL, func() ([]byte, error) {
		recs, err := f.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("food_dependence: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, window, note := foodCurrent(r.Series)
		if window == "" {
			continue
		}
		name := foodName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := f.geo.lookup(id)
		if !ok {
			loc, ok = f.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("food_dependence: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"country":                      name,
			"cereal_import_dependency_pct": value,
			"dependence":                   foodBand(value),
			"year":                         window,
			"series":                       r.Series,
			"series_unit":                  "% of cereal supply imported (3-year average)",
			"precision":                    "country",
		}
		if v, w := latestOf(r.ImportsVsExports); w != "" {
			props["food_imports_pct_of_exports"] = v
		}
		if v, w := latestOf(r.CerealDiet); w != "" {
			props["cereals_share_of_diet_pct"] = v
		}
		if note != "" {
			props["note"] = note
		}
		points = append(points, Point{
			ID:    "food-" + r.M49,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: foodLabel(name, value, window),
			Time:  now,
			Props: props,
		})
	}
	f.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("food_dependence: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect downloads the domain zip and reduces it to one record per country.
//
// THE FILE. Five CSVs in the archive; the data is the one named
// *_All_Data_(Normalized).csv, 52 MB, ~290,000 rows, one row per
// area × item × year:
//
//	Area Code,Area Code (M49),Area,Item Code,Item,Element Code,Element,Year Code,Year,Unit,Value,Flag,Note
//	"59","'818","Egypt","21035","Cereal import dependency ratio (percent) (3-year average)","6121","Value","20212023","2021-2023","%","42.8","E",
//
// Columns are found by header name rather than position, because FAO has
// added columns (Note is recent) and there is no reason to trust the order.
// Read straight from the zip entry: the archive is 2 MB in memory, the CSV
// never is.
func (f *FoodDependence) collect(ctx context.Context) ([]foodRecord, error) {
	b, err := getBody(ctx, f.client, foodBulkURL, nil)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("zip of %d bytes: %w", len(b), err)
	}
	var data *zip.File
	for _, zf := range zr.File {
		name := path.Base(zf.Name)
		if strings.Contains(name, "All_Data") && strings.HasSuffix(name, ".csv") {
			data = zf
			break
		}
	}
	if data == nil {
		return nil, fmt.Errorf("no All_Data CSV among %d entries", len(zr.File))
	}
	rc, err := data.Open()
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", data.Name, err)
	}
	defer rc.Close()
	return foodParse(rc)
}

func foodParse(r io.Reader) ([]foodRecord, error) {
	cr := csv.NewReader(r)
	cr.ReuseRecord = true
	cr.FieldsPerRecord = -1 // trust the header, not the width

	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}
	var idx [6]int
	for i, want := range []string{"Area Code", "Area Code (M49)", "Area", "Item Code", "Year", "Value"} {
		j, ok := col[want]
		if !ok {
			return nil, fmt.Errorf("column %q missing from header %q", want, header)
		}
		idx[i] = j
	}
	iArea, iM49, iName, iItem, iYear, iValue := idx[0], idx[1], idx[2], idx[3], idx[4], idx[5]

	byM49 := map[string]*foodRecord{}
	rows := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// A ParseError is per-record and the reader has moved past it;
			// one bad line must not throw away two hundred countries.
			if _, ok := err.(*csv.ParseError); ok {
				continue
			}
			return nil, fmt.Errorf("row %d: %w", rows, err)
		}
		rows++
		if len(rec) <= iValue {
			continue
		}
		item := rec[iItem]
		if item != foodItemCerealIDR && item != foodItemImportsExp && item != foodItemCerealDiet {
			continue
		}
		area, err := strconv.Atoi(rec[iArea])
		if err != nil || foodAggregate(area) {
			continue
		}
		// Windows are "2021-2023"; the start year is the first four characters.
		window := rec[iYear]
		if len(window) < 4 {
			continue
		}
		if start, err := strconv.Atoi(window[:4]); err != nil || start < foodSeriesFrom {
			continue
		}
		v, err := strconv.ParseFloat(rec[iValue], 64)
		if err != nil {
			continue // "" for a suppressed value, which the flag column explains
		}
		// THE M49 COLUMN CARRIES A LEADING APOSTROPHE: "'818". It is there to
		// stop Excel turning 004 into 4, and it is in the data, not the
		// quoting. Strip it or every id is "food-'818".
		m49 := strings.TrimPrefix(rec[iM49], "'")
		if m49 == "" {
			continue
		}
		fr := byM49[m49]
		if fr == nil {
			fr = &foodRecord{M49: m49, Area: area, Name: rec[iName], Series: map[string]float64{}}
			byM49[m49] = fr
		}
		switch item {
		case foodItemCerealIDR:
			fr.Series[window] = v
		case foodItemImportsExp:
			if fr.ImportsVsExports == nil {
				fr.ImportsVsExports = map[string]float64{}
			}
			fr.ImportsVsExports[window] = v
		case foodItemCerealDiet:
			if fr.CerealDiet == nil {
				fr.CerealDiet = map[string]float64{}
			}
			fr.CerealDiet[window] = v
		}
	}

	// A country with the companions but no dependency ratio has nothing to be
	// sized or coloured by; and a file with no ratio for anyone is a shape
	// change that must not be cached as an empty layer.
	out := make([]foodRecord, 0, len(byM49))
	for _, fr := range byM49 {
		if len(fr.Series) > 0 {
			out = append(out, *fr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no cereal import dependency rows (item %s) in %d rows", foodItemCerealIDR, rows)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].M49 < out[j].M49 })
	return out, nil
}

// foodAggregate reports whether a FAO area code names a grouping rather than
// a country.
//
// Regions, sub-regions, income groups and the development groupings (LDCs,
// LLDCs, SIDS, LIFDCs, World) all carry area codes of 5000 and above, and the
// M49 code beside them is a UN region code (002 Africa, 142 Asia) or an FAO
// invention (901-906 for income groups). Two aggregates sit in the country
// range and would pass a "< 5000" test: 351 "China", FAO's composite of the
// mainland, Hong Kong, Macao and Taiwan, carrying the made-up M49 159 —
// mainland China is 41, M49 156, and is the one to keep — and 420
// "Sub-Saharan Africa", M49 202. Let either through and the layer draws a
// second China on top of the first and a mark somewhere in the Congo basin
// labelled with a continent's figure.
func foodAggregate(area int) bool {
	return area >= 5000 || area == 351 || area == 420
}

// foodName turns FAO's statistical names into names a gazetteer knows and a
// label can carry. "Bolivia (Plurinational State of)" is correct as a
// classification and useless as a query; "China, mainland" queried literally
// lands anywhere. Explicit renames first, then the parenthetical qualifier
// is dropped from whatever remains.
func foodName(s string) string {
	if n, ok := foodRenames[s]; ok {
		return n
	}
	if i := strings.Index(s, " ("); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

var foodRenames = map[string]string{
	"China, mainland":                                      "China",
	"China, Hong Kong SAR":                                 "Hong Kong",
	"China, Macao SAR":                                     "Macao",
	"China, Taiwan Province of":                            "Taiwan",
	"Democratic People's Republic of Korea":                "North Korea",
	"Republic of Korea":                                    "South Korea",
	"Lao People's Democratic Republic":                     "Laos",
	"Republic of Moldova":                                  "Moldova",
	"Russian Federation":                                   "Russia",
	"Syrian Arab Republic":                                 "Syria",
	"United Kingdom of Great Britain and Northern Ireland": "United Kingdom",
	"United Republic of Tanzania":                          "Tanzania",
	"United States of America":                             "United States",
	"Viet Nam":                                             "Vietnam",
	"Brunei Darussalam":                                    "Brunei",
	// NOT via the parenthetical strip below, which would yield plain
	// "Micronesia" — and FAOSTAT publishes a REGION aggregate under exactly
	// that name. The country passed the aggregate filter correctly and then
	// took on the aggregate's name, which is the same thing as leaking from
	// anywhere downstream. Caught by the live test on first run.
	"Micronesia (Federated States of)": "Federated States of Micronesia",
	// The shared country table already knows this spelling from the
	// displacement feed; matching it saves a Nominatim round trip.
	"Côte d'Ivoire": "Cote d'Ivoire",
}

// foodCurrent picks the figure to show and the window it belongs to.
//
// THE 100% ARTEFACT. Exactly 100 means "imports equal the whole domestic
// supply", which is true of Djibouti, Malta and a dozen islands that grow no
// grain, and is reported consistently for them. It is ALSO what the formula
// produces when the production figure is missing: imports / (0 + imports −
// 0) = 100. Moldova, a net cereal exporter at −69% in 2019-2021, is 100% in
// the two windows since; Kazakhstan did the same in 2008-2010 and Paraguay in
// 2010-2012, each snapping back the moment production was filled in. A
// country does not go from growing more than it eats to growing nothing
// inside one year of a three-year average. So a run of exact 100s at the end
// of the series that follows a window below 50 is treated as missing data:
// the last credible window is shown, labelled with its own years so nothing
// is passed off as current, and the note says why. The series itself is
// published as FAO gives it.
func foodCurrent(series map[string]float64) (value float64, window, note string) {
	if len(series) == 0 {
		return 0, "", ""
	}
	keys := make([]string, 0, len(series))
	for k := range series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	last := len(keys) - 1
	j := last
	for j >= 0 && series[keys[j]] == 100 {
		j--
	}
	if j < last && j >= 0 && series[keys[j]] < 50 {
		return series[keys[j]], keys[j], fmt.Sprintf(
			"FAO reports exactly 100%% from %s on, after %.0f%% the window before; that is the signature of a missing production figure, not a real cliff, so the last credible window is shown",
			keys[j+1], series[keys[j]])
	}
	return series[keys[last]], keys[last], ""
}

// foodBand is the category the layer colours by.
//
// Negative is real and means net exporter: exports exceed imports, so the
// denominator is smaller than the imports and the ratio goes below zero —
// Paraguay's −1894% says it ships out nineteen times what it brings in. That
// is a different state from "low dependence", not a smaller version of it.
func foodBand(v float64) string {
	switch {
	case v <= 0:
		return "exporter"
	case v < 25:
		return "low"
	case v < 50:
		return "medium"
	case v < 75:
		return "high"
	}
	return "critical"
}

func foodLabel(name string, v float64, window string) string {
	if v <= 0 {
		return fmt.Sprintf("%s — net cereal exporter (%s)", name, window)
	}
	return fmt.Sprintf("%s — %.0f%% of cereals imported (%s)", name, v, window)
}
