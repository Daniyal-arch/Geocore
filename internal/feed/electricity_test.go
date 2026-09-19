package feed

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A slice of Ember's real layout, reordered on purpose: the aggregate rows
// sit among the countries, the Demand row precedes Total generation, and
// the aggregate "Fossil" row for one year is absent so the coal+gas fallback
// is exercised. Columns are a subset in a different order from the file's,
// which the parser must tolerate because it finds them by name.
const electricitySample = `Electricity source,Area,ISO 3 code,Year,Area type,Is aggregated source,Generation (TWh),Share of generation (%)
Coal,World,,2024,Region,False,10000,35.0
Total generation,World,,2024,Region,True,30000,100.0
Coal,Poland,POL,2023,Country or economy,False,100,60.0
Gas,Poland,POL,2023,Country or economy,False,20,12.0
Wind,Poland,POL,2023,Country or economy,False,40,24.0
Total generation,Poland,POL,2023,Country or economy,True,166.67,100.0
Demand,Poland,POL,2024,Country or economy,True,200,111.1
Net imports,Poland,POL,2024,Country or economy,False,20,11.1
Coal,Poland,POL,2024,Country or economy,False,90,50.0
Gas,Poland,POL,2024,Country or economy,False,30,16.7
Wind,Poland,POL,2024,Country or economy,False,50,27.8
Fossil,Poland,POL,2024,Country or economy,True,120,66.7
Total generation,Poland,POL,2024,Country or economy,True,180,100.0
Hydro,Norway,NOR,2024,Country or economy,False,130,90.0
Net imports,Norway,NOR,2024,Country or economy,False,-15,-10.0
Fossil,Norway,NOR,2024,Country or economy,True,2,1.4
Total generation,Norway,NOR,2024,Country or economy,True,144,100.0
Hydro,Nowhere,XX,2024,Country or economy,False,1,100.0
`

func TestParseElectricity(t *testing.T) {
	recs, err := parseElectricity(strings.NewReader(electricitySample))
	if err != nil {
		t.Fatal(err)
	}
	byISO := map[string]electricityRecord{}
	for _, r := range recs {
		byISO[r.ISO] = r
	}
	if len(recs) != 2 {
		t.Fatalf("want Poland and Norway only, got %d records: %+v", len(recs), recs)
	}
	if _, leaked := byISO[""]; leaked {
		t.Error("World leaked through the aggregate filter")
	}
	pol := byISO["POL"]
	if pol.Year != 2024 || pol.Fuel != "Coal" || pol.FuelShare != 50.0 || pol.GenTWh != 180 {
		t.Errorf("Poland reduced wrongly: %+v", pol)
	}
	if pol.FossilShare != 66.7 {
		t.Errorf("Poland fossil share: want the Fossil row's 66.7, got %v", pol.FossilShare)
	}
	if pol.ImportShare == nil || round1(*pol.ImportShare) != 10.0 {
		t.Errorf("Poland import share: want 20/200 = 10%% of demand, got %v", pol.ImportShare)
	}
	if got := pol.Series["2023"]; got != 72.0 {
		t.Errorf("Poland 2023 with no Fossil row: want coal+gas = 72.0, got %v", got)
	}
	nor := byISO["NOR"]
	if nor.ImportShare == nil || *nor.ImportShare >= 0 {
		t.Errorf("Norway should be a net exporter (negative share), got %v", nor.ImportShare)
	}
	if nor.Fuel != "Hydro" {
		t.Errorf("Norway dominant fuel: want Hydro, got %q", nor.Fuel)
	}
}

// TestLiveElectricityMix downloads Ember's real yearly CSV and places the
// result. The shared liveOrSkip budget is two minutes; a COLD run downloads
// sixteen megabytes and then geocodes whatever the shared country table has
// not met, one Nominatim second each, so the deadline is replaced.
func TestLiveElectricityMix(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewElectricityMix().Fetch(ctx)
	report(t, "electricity_mix", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) < 100 {
		t.Fatalf("only %d countries placed; Ember publishes ~200", len(pts))
	}

	type ranked struct {
		label string
		v     float64
	}
	var byImport []ranked
	years := map[int]int{}
	ids := map[string]bool{}
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		iso := strings.TrimPrefix(p.ID, "ember-")
		if !isISO3(iso) {
			t.Errorf("%s: id is not ember-<ISO3>", p.ID)
		}
		country, _ := p.Props["country"].(string)
		if electricityAggregates[country] || electricityAggregates[strings.TrimSpace(strings.SplitN(p.Label, " — ", 2)[0])] {
			t.Errorf("aggregate leaked as a country: %s", p.Label)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.Label)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.Label, p.Lat, p.Lon)
		}
		if p.Props["precision"] != "country" {
			t.Errorf("%s: precision is %v, want country", p.Label, p.Props["precision"])
		}
		fossil, ok := p.Props["fossil_share_pct"].(float64)
		if !ok || fossil < 0 || fossil > 100.5 {
			t.Errorf("%s: fossil share %v out of range", p.Label, p.Props["fossil_share_pct"])
		}
		fuel, _ := p.Props["dominant_fuel"].(string)
		if !electricityFuels[fuel] {
			t.Errorf("%s: dominant fuel %q is not a base fuel", p.Label, fuel)
		}
		year, ok := p.Props["year"].(int)
		if !ok || year < 2015 {
			t.Errorf("%s: year %v is missing or stale", p.Label, p.Props["year"])
		}
		years[year]++
		series, ok := p.Props["series"].(map[string]float64)
		if !ok || len(series) == 0 {
			t.Errorf("%s: no series", p.Label)
		} else if _, has := series[strconv.Itoa(year)]; !has {
			t.Errorf("%s: series lacks its own latest year %d", p.Label, year)
		}
		if v, ok := p.Props["import_share_pct"].(float64); ok {
			byImport = append(byImport, ranked{p.Label, v})
		}
	}

	t.Logf("%d countries placed", len(pts))
	var ys []int
	for y := range years {
		ys = append(ys, y)
	}
	sort.Ints(ys)
	for _, y := range ys {
		t.Logf("latest year %d: %d countries", y, years[y])
	}
	sort.Slice(byImport, func(i, j int) bool { return byImport[i].v > byImport[j].v })
	t.Logf("%d countries with import data; top 5 by import share of demand:", len(byImport))
	for i := 0; i < len(byImport) && i < 5; i++ {
		t.Logf("  %5.1f%%  %s", byImport[i].v, byImport[i].label)
	}
	if len(byImport) == 0 {
		t.Error("no country carries an import share — the Net imports row has moved")
	}
}
