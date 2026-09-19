package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

func TestLiveScreeningList(t *testing.T) {
	// The shared liveOrSkip budget is two minutes; the CSL is 34 MB
	// decompressed and the endpoint has been seen to accept a connection and
	// then go silent, so a cold run gets the client's full ten minutes. It is
	// cached for twenty hours afterwards.
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	defer cancel()

	s := NewScreeningList()
	start := time.Now()
	if err := s.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	t.Logf("refreshed in %s", time.Since(start).Round(time.Millisecond))

	perList, total := s.Count()
	if total == 0 {
		t.Fatal("parsed 0 entities — the CSL schema has moved")
	}
	codes := make([]string, 0, len(perList))
	for c := range perList {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	t.Logf("entities: %d across %d lists", total, len(codes))
	for _, c := range codes {
		t.Logf("  %-8s %6d", c, perList[c])
	}
	if len(codes) < 10 {
		t.Errorf("expected eleven-ish source lists, got %d: %v", len(codes), codes)
	}

	imo, mmsi, reg, hex := s.Coverage()
	t.Logf("vessels with IMO: %d   with MMSI: %d   aircraft with registration: %d   with ICAO hex: %d",
		imo, mmsi, reg, hex)
	if imo == 0 {
		t.Error("no vessel carries an IMO — the ids[] shape has moved")
	}

	// EBANO, IMO 7406784, was verified present by hand when this was written,
	// and is the same anchor sanctions_test.go uses. A delisting would be a
	// normal event; as long as it is listed, it must resolve here too.
	if e := s.MatchIMO(7406784); e != nil {
		t.Logf("IMO 7406784 -> %s  list=%s  flag=%s  programs=%v  aliases=%v",
			e.Name, e.SourceList, e.Flag, e.Programs, e.Aliases)
		if e.SourceList == "" || e.Source == "" {
			t.Error("a match must say which list designated it")
		}
		if e.Type != "Vessel" {
			t.Errorf("IMO 7406784 resolved to a %q, not a Vessel", e.Type)
		}
	} else {
		t.Error("IMO 7406784 (EBANO) did not resolve — delisted, or the IMO extraction broke")
	}

	// The company-number trap: SDN entities carry "IMO nnnnnnn" ids that are
	// registry company numbers, not hulls. Nothing in the IMO index may be a
	// non-vessel.
	for k, e := range s.byIMO {
		if e.Type != "Vessel" {
			t.Errorf("IMO index holds a %s (%s) under %d — company numbers leaked in", e.Type, e.Name, k)
			break
		}
	}

	// Bare seven-digit registrations are accepted only when the check digit
	// agrees; 8606173 was such a record when this was written.
	if e := s.MatchIMO(8606173); e != nil {
		t.Logf("bare-digit IMO 8606173 -> %s (%s)", e.Name, e.Flag)
	}

	// Aircraft: the entity name is the registration, so a lookup by the
	// hyphenated form and by the bare form must both land.
	n := 0
	for _, e := range s.entities {
		if e.Type == "Aircraft" && n < 5 {
			t.Logf("  aircraft %-10s hex=%-6s model=%-28s op=%s", e.Registration, e.ICAOHex, e.Model, e.Operator)
			n++
		}
	}
	if hit, basis := s.MatchAircraft("ep-gol", ""); hit != nil {
		t.Logf("registration ep-gol -> %s via %s (%s)", hit.Name, basis, hit.SourceList)
	} else {
		t.Log("EP-GOL is no longer listed — delistings happen")
	}
	for _, e := range s.entities {
		if e.ICAOHex != "" {
			hit, basis := s.MatchAircraft("", e.ICAOHex)
			if hit == nil || basis != "icao_hex" {
				t.Errorf("hex %s should resolve via icao_hex, got %v/%q", e.ICAOHex, hit, basis)
			}
			break
		}
	}
	// A previous tail number is an alias, not a key.
	if hit, _ := s.MatchAircraft("YI-NAE", ""); hit != nil && hit.Registration != "YI-NAE" {
		t.Errorf("previous tail number YI-NAE matched %s — aliases must not be indexed", hit.Name)
	}
	// A TIS-B address is not an aircraft identity.
	if hit, _ := s.MatchAircraft("", "~140AE7"); hit != nil {
		t.Error("a ~-prefixed non-ICAO address must never match")
	}

	n = 0
	for _, e := range s.entities {
		if e.Type == "Vessel" && e.IMO != 0 && n < 5 {
			t.Logf("  IMO %d  MMSI %-9d  %-24s %-26s %v", e.IMO, e.MMSI, e.Name, e.VesselType, e.Programs)
			n++
		}
	}
}

func TestValidIMO(t *testing.T) {
	for _, n := range []int{7406784, 8606173, 9894387, 9187629} {
		if !validIMO(n) {
			t.Errorf("%d is a real IMO and must pass the check digit", n)
		}
	}
	for _, n := range []int{7406785, 15411, 150443, 1234568} {
		if validIMO(n) {
			t.Errorf("%d must fail the check digit", n)
		}
	}
}

func TestShortListCode(t *testing.T) {
	cases := map[string]string{
		"Specially Designated Nationals (SDN) - Treasury Department":            "SDN",
		"Non-SDN Menu-Based Sanctions List (NS-MBS List) - Treasury Department": "NS-MBS",
		"Military End User (MEU) List - Bureau of Industry and Security":        "MEU",
		"Entity List (EL) - Bureau of Industry and Security":                    "EL",
	}
	for in, want := range cases {
		if got := shortListCode(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestNormAircraftKeys(t *testing.T) {
	if normAircraftReg("EP-GOL") != normAircraftReg(" epgol") {
		t.Error("hyphenated and bare registrations must normalise alike")
	}
	if normAircraftReg("EP") != "" {
		t.Error("a bare country prefix is not a registration")
	}
	if normICAOHex("140ae7") != "140AE7" {
		t.Error("hex must upper-case")
	}
	if normICAOHex("~140AE7") != "" || normICAOHex("140AE") != "" {
		t.Error("only exactly six hex digits are an ICAO address")
	}
}
