package feed

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"testing"
	"time"
)

// TestLiveMigrantStock probes the real UN DESA download end to end.
//
// COLD START: the index page, a ~6 MB workbook, and — if the shared country
// table has not finished its own background load yet — a World Bank refresh
// on top of that. liveOrSkip's 120 s context does not comfortably cover all
// three, so a longer one is built here, the same pattern alliances_test.go
// and basins_test.go use for their own multi-download cold starts.
func TestLiveMigrantStock(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Give the shared country table a head start so the unresolved-name log
	// below reflects genuine misses rather than a table that simply had not
	// loaded yet — Fetch calls Refresh itself either way.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			t.Logf("country table refresh: %v (Fetch will retry)", err)
		}
	}

	m := NewMigrantStock()
	start := time.Now()
	pts, err := m.Fetch(ctx)
	report(t, "migrant_stock", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("migrant_stock: %v", err)
	}
	if len(pts) == 0 {
		t.Fatal("no countries at all — the country table or the workbook parse is broken")
	}

	routes, err := m.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no migration corridors at all")
	}

	year, _ := pts[0].Props["year"].(int)
	t.Logf("year=%d countries=%d corridors(routes)=%d", year, len(pts), len(routes))

	// AGGREGATES MUST NEVER LEAK — this is the exact failure mode the
	// location-code>=900 filter in parseMigrantStockSheet exists to prevent.
	// Checked here independently of that filter, by name, the same way
	// studentmobility_test.go double-checks UIS's own server-side filter.
	aggregateNames := map[string]bool{
		"World": true, "Africa": true, "Asia": true, "Europe": true, "Oceania": true, "Americas": true,
		"AFRICA": true, "EUROPE": true, "OCEANIA": true, "ASIA": true,
		"Sub-Saharan Africa": true, "More developed regions": true, "Less developed regions": true,
		"High-income countries": true, "Low-income countries": true, "Middle-income countries": true,
		"Others": true, "Least developed countries": true,
		"Latin America and the Caribbean": true, "Northern Africa and Western Asia": true,
		"Europe and Northern America": true, "Central and Southern Asia": true,
		"Eastern and South-Eastern Asia": true,
	}

	byCorridor := map[string]bool{}
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		origin, _ := r.Props["origin"].(string)
		destination, _ := r.Props["destination"].(string)
		if from == "" || to == "" {
			t.Errorf("route %s: missing from/to (from=%q to=%q)", r.ID, from, to)
			continue
		}
		if len(from) != 3 || len(to) != 3 {
			t.Errorf("route %s: from/to are not alpha-3 (from=%q to=%q)", r.ID, from, to)
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("route %s: want one two-point segment, got %v", r.ID, r.Segments)
		}
		if aggregateNames[origin] || aggregateNames[destination] {
			t.Errorf("route %s: aggregate leaked (origin=%q destination=%q)", r.ID, origin, destination)
		}
		if stock, ok := r.Props["stock"].(int64); !ok || stock <= 0 {
			t.Errorf("route %s: stock %v is not a positive int64", r.ID, r.Props["stock"])
		}
		if yr, ok := r.Props["year"].(int); !ok || yr < 2015 || yr > time.Now().Year() {
			t.Errorf("route %s: year %v is not a plausible vintage", r.ID, r.Props["year"])
		}
		if src, _ := r.Props["source"].(string); src == "" {
			t.Errorf("route %s: no source", r.ID)
		}
		byCorridor[from+"-"+to] = true
	}

	// MEX->USA (the world's single largest bilateral migration corridor) and
	// IND->ARE (India's expatriate workforce in the UAE) both anchor this
	// layer: real, large, well-attested moves that a parsing, filtering or
	// resolution bug would be first to drop.
	for _, want := range []string{"MEX-USA", "IND-ARE"} {
		if !byCorridor[want] {
			t.Errorf("expected corridor %s not found among %d routes", want, len(routes))
		}
	}

	roles := map[string]int{}
	for _, p := range pts {
		country, _ := p.Props["country"].(string)
		if aggregateNames[country] {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		iso3, _ := p.Props["iso3"].(string)
		if len(iso3) != 3 {
			t.Errorf("%s: iso3 %q is not alpha-3", p.ID, iso3)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: capital at 0,0", p.ID)
		}
		if _, ok := p.Props["immigrant_stock"].(int64); !ok {
			t.Errorf("%s: immigrant_stock missing or wrong type", p.ID)
		}
		if _, ok := p.Props["diaspora_abroad"].(int64); !ok {
			t.Errorf("%s: diaspora_abroad missing or wrong type", p.ID)
		}
		role, _ := p.Props["migration_role"].(string)
		if role != "corridor" && role != "destination" && role != "origin" && role != "minor" {
			t.Errorf("%s: unexpected migration_role %q", p.ID, role)
		}
		roles[role]++
	}

	// Top 10 corridors by stock — logged, not asserted: which corridor tops
	// the list is data, not a fact this test should pin down (though
	// MEX-USA topping it would surprise nobody).
	type ranked struct {
		label string
		stock int64
	}
	var all []ranked
	for _, r := range routes {
		stock, _ := r.Props["stock"].(int64)
		all = append(all, ranked{r.Label, stock})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].stock > all[j].stock })
	t.Logf("top 10 corridors by stock:")
	for _, r := range all[:min(10, len(all))] {
		t.Logf("  %14s  %s", commaInt(r.stock), r.label)
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("migration_role counts: %v", roles)
	if roles["corridor"]+roles["destination"] == 0 {
		t.Error("no country cleared the million-immigrant threshold in either direction — the value column or the threshold is wrong")
	}
}

// synthMigRows builds a small in-memory workbook sheet in the shape
// wb.sheet() returns, so parseMigrantStockSheet can be exercised without a
// network call. 200 synthetic countries, each with a World total and six
// bilateral partners, comfortably clear the parser's own 100-total /
// 1000-bilateral sanity floors — the point is to run the FULL validation
// path, not to special-case around it — with a handful of targeted rows
// appended for the assertions TestParseMigrantStockSheet makes.
func synthMigRows() map[int]map[string]string {
	rows := map[int]map[string]string{
		11: {
			"A": "Index",
			"B": "Region, development group, country or area of destination",
			"C": "Coverage",
			"D": "Data type",
			"E": "Location code of destination",
			"F": "Region, development group, country or area of origin",
			"G": "Location code of origin",
			"H": "1990", "I": "2024", // both sexes combined
			"J": "1990", "K": "2024", // males
			"L": "1990", "M": "2024", // females
		},
	}
	r := 12
	add := func(dest string, destCode int, origin string, originCode int, value string) {
		rows[r] = map[string]string{
			"B": dest, "E": strconv.Itoa(destCode),
			"F": origin, "G": strconv.Itoa(originCode),
			"I": value,
		}
		r++
	}

	const n = 200
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("Country%03d", i)
		add(name, i, "World", 900, strconv.Itoa(1_000_000+i))
		for k := 1; k <= 6; k++ {
			j := (i+k-1)%n + 1
			if j == i {
				j = j%n + 1
			}
			add(name, i, fmt.Sprintf("Country%03d", j), j, strconv.Itoa(1000*k))
		}
	}

	add("Testland", 201, "World", 900, "1000000")             // -> Totals["Testland"]
	add("World", 900, "Testland", 201, "200000")              // -> Diaspora["Testland"]
	add("Testland", 201, "Otherland", 202, "800000")          // -> a bilateral row
	add("Otherland", 202, "World", 900, "500000")             // -> Totals["Otherland"]
	add("Testland", 201, "Sub-Saharan Africa", 1834, "50000") // aggregate origin: must be dropped
	add("Testland", 201, "Suppressedland", 203, "..")         // suppressed cell: must be dropped
	add("World", 900, "World", 900, "999999999")              // aggregate/aggregate: must be dropped
	add("Testland", 201, "Testland", 201, "1")                // self-pair: must be dropped defensively

	return rows
}

func TestParseMigrantStockSheet(t *testing.T) {
	cache, err := parseMigrantStockSheet(synthMigRows())
	if err != nil {
		t.Fatalf("parseMigrantStockSheet: %v", err)
	}
	if cache.Year != 2024 {
		t.Errorf("year = %d, want 2024 (the highest year in the both-sexes block)", cache.Year)
	}
	if got := cache.Totals["Testland"]; got != 1_000_000 {
		t.Errorf("Totals[Testland] = %d, want 1000000", got)
	}
	if got := cache.Diaspora["Testland"]; got != 200_000 {
		t.Errorf("Diaspora[Testland] = %d, want 200000", got)
	}
	if got := cache.Totals["Otherland"]; got != 500_000 {
		t.Errorf("Totals[Otherland] = %d, want 500000", got)
	}
	if len(cache.Totals) < 100 {
		t.Errorf("only %d totals, want >= 100", len(cache.Totals))
	}
	if len(cache.Bilateral) < 1000 {
		t.Errorf("only %d bilateral rows, want >= 1000", len(cache.Bilateral))
	}

	found := false
	for _, b := range cache.Bilateral {
		if b.Dest == "Testland" && b.Origin == "Otherland" {
			found = true
			if b.Stock != 800_000 {
				t.Errorf("Testland<-Otherland stock = %d, want 800000", b.Stock)
			}
		}
		if b.Dest == b.Origin {
			t.Errorf("self-pair leaked into bilateral rows: %+v", b)
		}
		if b.Origin == "Sub-Saharan Africa" || b.Dest == "Sub-Saharan Africa" {
			t.Errorf("aggregate leaked into bilateral rows: %+v", b)
		}
		if b.Origin == "World" || b.Dest == "World" {
			t.Errorf("\"World\" leaked into bilateral rows: %+v", b)
		}
		if b.Origin == "Suppressedland" {
			t.Errorf("a suppressed (\"..\") value produced a bilateral row: %+v", b)
		}
	}
	if !found {
		t.Error("Testland<-Otherland bilateral row is missing")
	}
	if _, ok := cache.Totals["Suppressedland"]; ok {
		t.Error("Suppressedland got a total despite never having a valid value")
	}
}

func TestMigTrimName(t *testing.T) {
	cases := map[string]string{
		"United Kingdom*": "United Kingdom",
		"  Samoa* ":       "Samoa",
		"India":           "India",
		"":                "",
		"*":               "",
	}
	for in, want := range cases {
		if got := migTrimName(in); got != want {
			t.Errorf("migTrimName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMigCountryQuery(t *testing.T) {
	cases := map[string]string{
		"China, Hong Kong SAR":             "Hong Kong",
		"China, Macao SAR":                 "Macao",
		"China, Taiwan Province of China":  "Taiwan",
		"Dem. People's Republic of Korea":  "North Korea",
		"Lao People's Democratic Republic": "Laos",
		"Brunei Darussalam":                "Brunei",
		"Syrian Arab Republic":             "Syria",
		"Bolivia (Plurinational State of)": "Bolivia",                     // via govName's parenthetical trim, no rename entry needed
		"United Republic of Tanzania":      "United Republic of Tanzania", // unchanged; countries.go's own alias table resolves this one
	}
	for in, want := range cases {
		if got := migCountryQuery(in); got != want {
			t.Errorf("migCountryQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMigRole(t *testing.T) {
	const M = migStockMajorThreshold
	cases := []struct {
		immigrant, diaspora int64
		want                string
	}{
		{0, 0, "minor"},
		{M - 1, M - 1, "minor"},
		{M, 0, "destination"},
		{0, M, "origin"},
		{M, M, "corridor"},
		{M * 10, M * 5, "corridor"},
	}
	for _, tc := range cases {
		if got := migRole(tc.immigrant, tc.diaspora); got != tc.want {
			t.Errorf("migRole(%d, %d) = %q, want %q", tc.immigrant, tc.diaspora, got, tc.want)
		}
	}
}

func TestMigColToNum(t *testing.T) {
	cases := map[string]int{"A": 1, "Z": 26, "AA": 27, "AE": 31, "AZ": 52, "BA": 53}
	for col, want := range cases {
		if got := migColToNum(col); got != want {
			t.Errorf("migColToNum(%q) = %d, want %d", col, got, want)
		}
	}
}
