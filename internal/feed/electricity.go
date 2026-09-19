package feed

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Ember — what each country's electricity is made of, and how much of it is
// bought in, year by year.
//
// The global, annual complement to the live ENTSO-E layer: ENTSO-E says what
// Europe is burning this hour, this says what every country burned last
// year. Per country, latest year: the fossil share of generation, the net
// import share of demand, the fuel that produces the most and its share,
// and total generation. The series is the fossil share over the last ten
// years, which is the number that says whether a grid is actually changing.
// Country-level by nature; the mark goes on the country and says so.
//
// Ember publishes one long-format CSV (CC BY 4.0) on a public bucket, keyless.
// Its REST API returns 403 "No API key set" to every unauthenticated call,
// so the CSV is the only route that needs no plumbing and it is used alone.
// Sixteen megabytes and ~100,000 rows, reduced on the spot to ~200 records;
// the REDUCED records are what the disk cache holds, never the CSV.
const electricityURL = "https://files.ember-energy.org/public-downloads/generation/outputs/release_generation_yearly_global.csv"

const (
	electricityCacheFile = "ember-electricity.json"
	electricityCacheTTL  = 20 * time.Hour
	electricitySeriesLen = 10
)

// The one CSV mixes countries with regional aggregates in the same column.
// The 'Area type' column separates them ("Country or economy" vs "Region")
// and every aggregate row has an empty ISO 3 code, so either rule alone is
// enough today. Both are applied, AND the names are listed, because a
// silent leak here draws "World" as a country the size of a dot wherever
// the gazetteer picks — exactly the failure the other country feeds have
// each found once.
var electricityAggregates = map[string]bool{
	"World": true, "EU": true, "OECD": true, "G20": true, "G7": true,
	"ASEAN": true, "AU": true, "MENA": true, "Africa": true, "Asia": true,
	"Europe": true, "North America": true, "Oceania": true,
	"Middle East": true, "Latin America and Caribbean": true,
}

// The fuels a country can be said to run on. Ember also publishes summed
// rows — Fossil, Clean, Renewables, "Wind and solar" — flagged as
// aggregated sources; those must not compete for "dominant fuel" or every
// country would be dominated by "Total generation". The list is explicit
// rather than driven by the flag because the flag is not stable across
// Ember's files: the lower-frequency file splits Coal into Lignite and Hard
// coal and marks Coal itself as aggregated.
var electricityFuels = map[string]bool{
	"Solar": true, "Wind": true, "Hydro": true, "Bioenergy": true,
	"Other renewables": true, "Nuclear": true, "Coal": true, "Gas": true,
	"Other fossil": true,
}

type ElectricityMix struct {
	client *http.Client
	geo    *geocoder
}

func NewElectricityMix() *ElectricityMix {
	return &ElectricityMix{
		client: NewClient(3 * time.Minute),
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (e *ElectricityMix) Name() string { return "electricity_mix" }

// Daily: the file is republished a few times a year.
func (e *ElectricityMix) Interval() time.Duration { return 24 * time.Hour }

// The download is sixteen megabytes and the first run geocodes whatever
// the shared country table has not met, at one request a second.
func (e *ElectricityMix) Timeout() time.Duration { return 6 * time.Minute }

// electricityRecord is one country, reduced. ImportShare is a pointer
// because "no imports" and "no import data" are different: Ember has no
// Net imports row for some countries in the most recent years, and a
// missing row read as zero would call Lithuania self-sufficient.
type electricityRecord struct {
	ISO         string             `json:"iso"`
	Name        string             `json:"name"`
	Year        int                `json:"year"`
	FossilShare float64            `json:"fossil_share"`
	ImportShare *float64           `json:"import_share,omitempty"`
	Fuel        string             `json:"fuel"`
	FuelShare   float64            `json:"fuel_share"`
	GenTWh      float64            `json:"generation_twh"`
	Series      map[string]float64 `json:"series"` // year -> fossil share (%)
}

func (e *ElectricityMix) Fetch(ctx context.Context) ([]Point, error) {
	var records []electricityRecord
	if err := cachedJSON("electricity_mix", electricityCacheFile, electricityCacheTTL, func() ([]byte, error) {
		b, err := getBody(ctx, e.client, electricityURL, nil)
		if err != nil {
			return nil, err
		}
		recs, err := parseElectricity(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("electricity_mix: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		name := emberName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := e.geo.lookup(id)
		if !ok {
			loc, ok = e.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			// Dependent territories — Guam, Martinique, Réunion — are recorded
			// misses in the shared table: the gazetteer will not call them
			// countries and the strict country rule is right not to bend.
			slog.Debug("electricity_mix: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"fossil_share_pct":        round1(r.FossilShare),
			"dominant_fuel":           r.Fuel,
			"dominant_fuel_share_pct": round1(r.FuelShare),
			"generation_twh":          round1(r.GenTWh),
			"year":                    r.Year,
			"country":                 r.Name,
			"series":                  r.Series,
			"series_unit":             "fossil share of generation (%)",
			"precision":               "country",
		}
		imports := "imports n/a"
		if r.ImportShare != nil {
			props["import_share_pct"] = round1(*r.ImportShare)
			switch {
			case *r.ImportShare >= 0.5:
				imports = fmt.Sprintf("%.0f%% imported", *r.ImportShare)
			case *r.ImportShare <= -0.5:
				// Negative net imports are exports; the share is kept signed
				// in the props and said in words on the label.
				imports = "net exporter"
			default:
				imports = "self-sufficient"
			}
		}
		points = append(points, Point{
			ID:    "ember-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %.0f%% fossil, %s (%d)", r.Name, r.FossilShare, imports, r.Year),
			Time:  now,
			Props: props,
		})
	}
	e.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("electricity_mix: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// electricityYear accumulates the rows of one country-year while the CSV
// streams past; the rows for a year arrive together but in no fixed order.
type electricityYear struct {
	fossilShare      float64
	haveFossil       bool
	totalGen         float64
	demand           float64
	haveDemand       bool
	netImports       float64
	haveImports      bool
	fuel             string
	fuelGen          float64
	fuelShare        float64
	coalGasOtherSum  float64 // fallback if the Fossil row is missing
	haveCoalGasOther bool
}

// parseElectricity reduces Ember's long-format CSV to one record per
// country. Columns are found by NAME from the header row, never by
// position: Ember's two yearly files carry different column sets (one has
// Capacity, the other does not), so positions are not a contract.
func parseElectricity(r io.Reader) ([]electricityRecord, error) {
	cr := csv.NewReader(r)
	cr.ReuseRecord = true
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.TrimSpace(strings.TrimPrefix(h, string(rune(0xFEFF))))] = i
	}
	need := []string{"Area", "ISO 3 code", "Year", "Area type", "Electricity source", "Generation (TWh)", "Share of generation (%)"}
	for _, n := range need {
		if _, ok := col[n]; !ok {
			return nil, fmt.Errorf("column %q missing from header %v", n, header)
		}
	}
	cArea, cISO, cYear, cType := col["Area"], col["ISO 3 code"], col["Year"], col["Area type"]
	cSrc, cGen, cShare := col["Electricity source"], col["Generation (TWh)"], col["Share of generation (%)"]

	type key struct {
		iso  string
		year int
	}
	years := map[key]*electricityYear{}
	names := map[string]string{}
	rows := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", rows+2, err)
		}
		rows++
		iso, area := strings.TrimSpace(rec[cISO]), strings.TrimSpace(rec[cArea])
		if !isISO3(iso) || rec[cType] != "Country or economy" || electricityAggregates[area] {
			continue
		}
		year, err := strconv.Atoi(strings.TrimSpace(rec[cYear]))
		if err != nil {
			continue
		}
		gen, okGen := parseFloat(rec[cGen])
		share, okShare := parseFloat(rec[cShare])
		k := key{iso, year}
		y := years[k]
		if y == nil {
			y = &electricityYear{}
			years[k] = y
			names[iso] = area
		}
		switch src := rec[cSrc]; src {
		case "Fossil":
			if okShare {
				y.fossilShare, y.haveFossil = share, true
			}
		case "Total generation":
			if okGen {
				y.totalGen = gen
			}
		case "Demand":
			if okGen {
				y.demand, y.haveDemand = gen, true
			}
		case "Net imports":
			if okGen {
				y.netImports, y.haveImports = gen, true
			}
		default:
			if !electricityFuels[src] || !okGen {
				break
			}
			if src == "Coal" || src == "Gas" || src == "Other fossil" {
				if okShare {
					y.coalGasOtherSum += share
					y.haveCoalGasOther = true
				}
			}
			if y.fuel == "" || gen > y.fuelGen {
				y.fuel, y.fuelGen, y.fuelShare = src, gen, share
			}
		}
	}
	if len(years) == 0 {
		return nil, fmt.Errorf("no country rows in %d", rows)
	}

	// Latest year per country is the newest USABLE one — see usable — and
	// the current release carries a partial 2025 (92 of 209 countries), so
	// "latest" is per country, not the file's max year.
	latest := map[string]int{}
	for k, y := range years {
		if !y.usable() {
			continue
		}
		if k.year > latest[k.iso] {
			latest[k.iso] = k.year
		}
	}
	out := make([]electricityRecord, 0, len(latest))
	for iso, yr := range latest {
		y := years[key{iso, yr}]
		rec := electricityRecord{
			ISO: iso, Name: names[iso], Year: yr,
			FossilShare: fossilShareOf(y),
			Fuel:        y.fuel, FuelShare: y.fuelShare, GenTWh: y.totalGen,
			Series: map[string]float64{},
		}
		// Import share is of DEMAND, not of generation: a country that
		// generates 80 and imports 20 imports a fifth of what it uses, not a
		// quarter. Demand is Ember's own row when present, else the sum.
		if y.haveImports {
			demand := y.totalGen + y.netImports
			if y.haveDemand && y.demand > 0 {
				demand = y.demand
			}
			if demand > 0 {
				s := y.netImports / demand * 100
				rec.ImportShare = &s
			}
		}
		for py := yr - electricitySeriesLen + 1; py <= yr; py++ {
			if p := years[key{iso, py}]; p != nil && p.usable() {
				rec.Series[strconv.Itoa(py)] = round1(fossilShareOf(p))
			}
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// usable says whether a country-year can be reported at all: it generated
// something, it has a fossil figure, and that figure is not negative.
//
// THE NEGATIVE CASE IS REAL. In Ember's preliminary year — 2025 in the
// current release — "Other fossil" is a balancing residual, and for Belgium,
// Costa Rica, Croatia, Kyrgyzstan and Slovenia it comes out below zero. For
// Costa Rica it drags the Fossil row itself to -9.9%, with renewables at
// 110% of generation. Such a year is not a measurement yet; it is skipped,
// so the country falls back to its last complete year and the series does
// not dip below the axis.
func (y *electricityYear) usable() bool {
	return y.totalGen > 0 && (y.haveFossil || y.haveCoalGasOther) && fossilShareOf(y) >= 0 && y.fuel != ""
}

func fossilShareOf(y *electricityYear) float64 {
	if y.haveFossil {
		return y.fossilShare
	}
	return y.coalGasOtherSum
}

func isISO3(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range s {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

// emberName turns Ember's labels into names the shared country table
// already holds, so most cost no gazetteer round trip. "Cote d'Ivoire" and
// a bare "Congo" are deliberately left alone: the first is in the table as
// spelled, and the geocoder itself asks for the second by its full name.
func emberName(s string) string {
	if n, ok := emberRenames[s]; ok {
		return n
	}
	if i := strings.Index(s, " ("); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

var emberRenames = map[string]string{
	"Congo (DRC)":                       "Democratic Republic of the Congo",
	"Hong Kong (SAR of China)":          "Hong Kong",
	"Macao (SAR of China)":              "Macao",
	"Lao PDR":                           "Laos",
	"Taiwan (China)":                    "Taiwan",
	"Tanzania (the United Republic of)": "Tanzania",
	"The Philippines":                   "Philippines",
	"Viet Nam":                          "Vietnam",
	"Virgin Islands (U.S.)":             "United States Virgin Islands",
	"Virgin Islands (British)":          "British Virgin Islands",
	"Palestine (State of)":              "Palestinian Territories",
	"Brunei Darussalam":                 "Brunei",
	"Bosnia Herzegovina":                "Bosnia and Herzegovina",
	"Cook Islands (the)":                "Cook Islands",
	"Falkland Islands (Malvinas)":       "Falkland Islands",
}
