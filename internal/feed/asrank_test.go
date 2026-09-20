package feed

import (
	"context"
	"testing"
	"time"
)

// TestLiveASRank probes the real CAIDA publicdata mirror: a directory
// listing, a ~1.7 MB bz2 relationship file, and a ~4 MB gzip org file.
func TestLiveASRank(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	idx := NewASRankIndex()
	start := time.Now()
	if err := idx.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	t.Logf("parsed in %s", time.Since(start).Round(time.Millisecond))

	n := idx.Count()
	t.Logf("ASNs indexed: %d", n)
	if n < asrankMinASNs {
		t.Fatalf("only %d ASNs, want at least %d", n, asrankMinASNs)
	}

	// AS3356 (Lumen/Level 3) and AS174 (Cogent) are two of the largest
	// transit networks on earth — if the customer/provider parse is wired
	// backwards, these are exactly the entries that would come back with
	// zero customers instead of thousands.
	for _, want := range []struct {
		asn         int
		orgContains string
		minCust     int
	}{
		{3356, "Level 3", 1000},
		{174, "Cogent", 1000},
	} {
		e := idx.Lookup(want.asn)
		if e == nil {
			t.Fatalf("AS%d: not found", want.asn)
		}
		t.Logf("AS%d: org=%q country=%q customers=%d peers=%d providers=%v",
			want.asn, e.Org, e.Country, e.Customers, e.Peers, e.Providers)
		if e.Customers < want.minCust {
			t.Errorf("AS%d: %d customers, want at least %d — provider/customer direction may be swapped",
				want.asn, e.Customers, want.minCust)
		}
	}

	// AS12389 (Rostelecom) is a clean check that country resolution works
	// through the RIPE half of the org file, not just ARIN's.
	if e := idx.Lookup(12389); e == nil {
		t.Error("AS12389 (Rostelecom): not found")
	} else if e.Country != "RU" {
		t.Errorf("AS12389: country = %q, want RU", e.Country)
	} else {
		t.Logf("AS12389: org=%q country=%q", e.Org, e.Country)
	}

	top := idx.TopByCustomers(10)
	for _, e := range top {
		t.Logf("top: AS%d %q (%s) — %d customers, %d peers", e.ASN, e.Org, e.Country, e.Customers, e.Peers)
	}
}
