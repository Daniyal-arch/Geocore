package graph

import (
	"testing"

	"geocore/internal/feed"
	"geocore/internal/store"
)

func fakeStore() (*store.Store, *feed.CountryTable) {
	countries := feed.NewCountryTableFrom([]feed.Country{
		{ISO3: "CAN", ISO2: "CA", Name: "Canada", Lat: 45.4, Lon: -75.7},
		{ISO3: "USA", ISO2: "US", Name: "United States", Lat: 38.9, Lon: -77.0},
		{ISO3: "CHN", ISO2: "CN", Name: "China", Lat: 39.9, Lon: 116.4},
		{ISO3: "MEX", ISO2: "MX", Name: "Mexico", Lat: 19.4, Lon: -99.1},
		{ISO3: "KEN", ISO2: "KE", Name: "Kenya", Lat: -1.3, Lon: 36.8},
	})
	st := store.New()
	seg := func() []feed.Segment { return []feed.Segment{{{0, 0}, {1, 1}}} }
	// Canada exports: USA 75%, CHN 4%, MEX 1% — captive to the US.
	st.SetRoutes("trade_partners", []feed.Route{
		{ID: "tp-CAN-USA", Segments: seg(), Props: map[string]any{"from": "CAN", "to": "USA", "reporter": "Canada", "partner": "United States", "direction": "export", "usd": 4.4e11, "share_pct": 75.0, "year": "2024"}},
		{ID: "tp-CAN-CHN", Segments: seg(), Props: map[string]any{"from": "CAN", "to": "CHN", "reporter": "Canada", "partner": "China", "direction": "export", "usd": 2.3e10, "share_pct": 4.0, "year": "2024"}},
		{ID: "tp-CAN-MEX", Segments: seg(), Props: map[string]any{"from": "CAN", "to": "MEX", "reporter": "Canada", "partner": "Mexico", "direction": "export", "usd": 6e9, "share_pct": 1.0, "year": "2024"}},
		{ID: "tp-MEX-USA", Segments: seg(), Props: map[string]any{"from": "MEX", "to": "USA", "reporter": "Mexico", "partner": "United States", "direction": "export", "usd": 4.7e11, "share_pct": 80.0, "year": "2024"}},
	})
	st.Set("trade_partners", []feed.Point{
		{ID: "tp-CAN", Lat: 45.4, Lon: -75.7, Label: "Canada — 75% of exports to United States", Props: map[string]any{"reporter": "Canada", "concentration_band": "captive"}},
	})
	// Kenya's arms: China 60%, USA 35% — dual.
	st.SetRoutes("arms_transfers", []feed.Route{
		{ID: "at-CHN-KEN", Segments: seg(), Props: map[string]any{"from": "CHN", "to": "KEN", "supplier": "China", "recipient": "Kenya", "tiv_musd": 120.0, "share_of_recipient_imports": 60.0}},
		{ID: "at-USA-KEN", Segments: seg(), Props: map[string]any{"from": "USA", "to": "KEN", "supplier": "United States", "recipient": "Kenya", "tiv_musd": 70.0, "share_of_recipient_imports": 35.0}},
	})
	st.SetRoutes("china_projects", []feed.Route{
		{ID: "cp-1", Segments: seg(), Props: map[string]any{"from": "CHN", "to": "KEN", "recipient": "Kenya", "amount_usd": 3.6e9, "status": "Completion"}},
		{ID: "cp-2", Segments: seg(), Props: map[string]any{"from": "CHN", "to": "KEN", "recipient": "Kenya", "amount_usd": 1.5e9, "status": "Implementation"}},
	})
	return st, countries
}

func TestProfileAndExclude(t *testing.T) {
	st, countries := fakeStore()

	p, err := Build(st, countries, "CAN", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Country.ISO3 != "CAN" || len(p.Layers) != 1 {
		t.Fatalf("CAN: want 1 layer, got %+v", p.Layers)
	}
	tp := p.Layers[0]
	if tp.Band != "captive" || tp.BandAfter != "captive" {
		t.Errorf("CAN trade band = %q / %q, want captive / captive", tp.Band, tp.BandAfter)
	}
	if len(tp.Outbound) != 3 || tp.Outbound[0].ToISO3 != "USA" {
		t.Errorf("CAN outbound wrong: %+v", tp.Outbound)
	}
	if tp.Summary["concentration_band"] != "captive" {
		t.Errorf("summary point not joined: %v", tp.Summary)
	}
	if tp.CoveragePct != 80 {
		t.Errorf("coverage = %v, want 80", tp.CoveragePct)
	}

	// Remove the US: Canada's remaining published partners (5% of the total)
	// re-normalise to 100% — China 80, Mexico 20 — and the band recomputes
	// on that, which is the stated first-order approximation.
	p, err = Build(st, countries, "CAN", Options{Exclude: []string{"United States"}})
	if err != nil {
		t.Fatal(err)
	}
	tp = p.Layers[0]
	if tp.Removed != 1 || tp.Band != "captive" {
		t.Errorf("after exclude: removed=%d band=%q", tp.Removed, tp.Band)
	}
	var chn, usa *Edge
	for i := range tp.Outbound {
		switch tp.Outbound[i].ToISO3 {
		case "CHN":
			chn = &tp.Outbound[i]
		case "USA":
			usa = &tp.Outbound[i]
		}
	}
	if usa == nil || !usa.Removed || usa.ShareAfter != 0 {
		t.Errorf("USA edge not removed: %+v", usa)
	}
	if chn == nil || chn.ShareAfter != 16 {
		t.Errorf("CHN share after = %v, want 16 (4 / (100-75) * 100)", chn)
	}
	if p.Excluded[0] != "USA" {
		t.Errorf("excluded = %v", p.Excluded)
	}
}

func TestInboundBandsAndClose(t *testing.T) {
	st, countries := fakeStore()

	p, err := Build(st, countries, "KEN", Options{})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]LayerProfile{}
	for _, l := range p.Layers {
		by[l.Source] = l
	}
	if by["arms_transfers"].Band != "dual" {
		t.Errorf("KEN arms band = %q, want dual", by["arms_transfers"].Band)
	}
	if by["china_projects"].Band != "few" || len(by["china_projects"].Inbound) != 2 {
		t.Errorf("KEN projects: %+v", by["china_projects"])
	}

	// Excluding China: arms goes single-supplier (USA 35 -> 87.5% of what remains),
	// projects go to none.
	p, _ = Build(st, countries, "KEN", Options{Exclude: []string{"CHN"}})
	by = map[string]LayerProfile{}
	for _, l := range p.Layers {
		by[l.Source] = l
	}
	if by["arms_transfers"].BandAfter != "single" {
		t.Errorf("KEN arms after excluding CHN = %q, want single", by["arms_transfers"].BandAfter)
	}
	if by["china_projects"].BandAfter != "none" {
		t.Errorf("KEN projects after = %q, want none", by["china_projects"].BandAfter)
	}

	// Closing one project leaves one.
	p, _ = Build(st, countries, "KEN", Options{Close: []string{"china_projects:cp-1"}})
	for _, l := range p.Layers {
		if l.Source == "china_projects" && (l.Removed != 1 || l.BandAfter != "few") {
			t.Errorf("close one project: removed=%d band_after=%q", l.Removed, l.BandAfter)
		}
	}

	if _, err := Build(st, countries, "Atlantis", Options{}); err == nil {
		t.Error("unknown country must error")
	}
}
