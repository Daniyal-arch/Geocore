package feed

import (
	"context"
	"testing"
	"time"
)

func TestCountryKey(t *testing.T) {
	for in, want := range map[string]string{
		"The Bahamas":       "bahamas",
		"Korea, Rep.":       "korea rep",
		"Côte d'Ivoire":     "côte divoire",
		"  United  States ": "united states",
		"Guinea-Bissau":     "guinea bissau",
	} {
		if got := countryKey(in); got != want {
			t.Errorf("countryKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLiveCountries pulls the World Bank table and checks the resolutions the
// relationship layers depend on — every spelling here is one a real source
// uses.
func TestLiveCountries(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	tab := NewCountryTable()
	if err := tab.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	t.Logf("countries: %d", tab.Count())
	if tab.Count() < countriesMinRows {
		t.Fatalf("only %d countries", tab.Count())
	}

	for in, want := range map[string]string{
		"CHN":                              "CHN",
		"cn":                               "CHN",
		"China":                            "CHN",
		"Korea, Rep.":                      "KOR",
		"South Korea":                      "KOR",
		"Russian Federation":               "RUS",
		"Russia":                           "RUS",
		"United States":                    "USA",
		"United States of America":         "USA",
		"Congo, Dem. Rep.":                 "COD",
		"Democratic Republic of the Congo": "COD",
		"Congo":                            "COG",
		"Egypt, Arab Rep.":                 "EGY",
		"Türkiye":                          "TUR",
		"Turkey":                           "TUR",
		"Viet Nam":                         "VNM",
		"Iran, Islamic Rep.":               "IRN",
		"United Kingdom":                   "GBR",
		"UK":                               "GBR",
	} {
		c, ok := tab.Resolve(in)
		if !ok {
			t.Errorf("Resolve(%q): not found", in)
			continue
		}
		if c.ISO3 != want {
			t.Errorf("Resolve(%q) = %s (%s), want %s", in, c.ISO3, c.Name, want)
		}
	}

	// Capitals are the point of this table over a centroid gazetteer.
	for iso3, capital := range map[string]string{"CAN": "Ottawa", "CHN": "Beijing", "KEN": "Nairobi"} {
		c, ok := tab.ByISO3(iso3)
		if !ok {
			t.Errorf("%s: not in table", iso3)
			continue
		}
		if c.Capital != capital || c.Lat == 0 || c.Lon == 0 {
			t.Errorf("%s: capital %q at %v,%v — want %s with coordinates", iso3, c.Capital, c.Lat, c.Lon, capital)
		}
		t.Logf("%s: %s, %s at %.2f,%.2f (%s)", c.ISO3, c.Name, c.Capital, c.Lat, c.Lon, c.Region)
	}

	if _, ok := tab.Resolve("WLD"); ok {
		t.Error("WLD (World aggregate) resolved — aggregates must be dropped")
	}
	if _, ok := tab.Resolve("High income"); ok {
		t.Error("'High income' resolved — aggregates must be dropped")
	}
}
