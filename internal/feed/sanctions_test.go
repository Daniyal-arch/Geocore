package feed

import (
	"context"
	"testing"
	"time"
)

func TestLiveSanctionsList(t *testing.T) {
	// The shared liveOrSkip budget is two minutes, and this download needs
	// more: curl reports the SDN file as 7 MB because it is served gzipped,
	// but it decompresses to TWENTY-TWO, and the first run has to pull all of
	// it before anything can be parsed. It is cached for twenty hours
	// afterwards, so only a cold run is slow.
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	s := NewSanctionsList()
	if err := s.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	total, withIMO := s.Count()
	t.Logf("designated vessels: %d (%d with an IMO number)", total, withIMO)
	if total == 0 {
		t.Fatal("parsed 0 vessels — the SDN schema has moved")
	}

	// EBANO, IMO 7406784, was verified present by hand when this was written.
	// A delisting is normal and must not fail the test; a parser that stops
	// finding ANY IMO is the failure worth catching, and Count covers that.
	if v, exact := s.Match(7406784, ""); v != nil {
		t.Logf("IMO 7406784 -> %s  flag=%s  programs=%v  aka=%v  exact=%v",
			v.Name, v.Flag, v.Programs, v.AKA, exact)
	} else {
		t.Log("IMO 7406784 is no longer listed — delistings happen")
	}

	// A FORMER name must resolve to the current entry: that is the whole point
	// of indexing the aliases, since renaming is how a designated ship hides.
	if v, exact := s.Match(0, "SAND SWAN"); v != nil {
		t.Logf("former name SAND SWAN -> %s (exact=%v)", v.Name, exact)
		if exact {
			t.Error("a name match must never report itself as exact")
		}
	}

	n := 0
	for _, v := range s.vessels {
		if v.IMO != 0 && n < 6 {
			t.Logf("  IMO %d  %-30s %-24s %v", v.IMO, v.Name, v.Type, v.Programs)
			n++
		}
	}
}

func TestNormVesselName(t *testing.T) {
	// AIS names arrive padded, upper-cased and often with a typed-in prefix;
	// OFAC's are clean. Both spellings have to land on the same key or the
	// alias index silently never matches anything.
	same := [][2]string{
		{"M/V EBANO", "Ebano"},
		{"  SAND  SWAN ", "SAND-SWAN"},
		{"M/T ATLANTIC", "atlantic"},
	}
	for _, p := range same {
		if a, b := normVesselName(p[0]), normVesselName(p[1]); a != b {
			t.Errorf("%q and %q should normalise alike, got %q vs %q", p[0], p[1], a, b)
		}
	}
	// Residue too short to be a name must be discarded rather than collide.
	if got := normVesselName("M/V"); got != "" {
		t.Errorf("a bare prefix is not a name, got %q", got)
	}
}
