package feed

import (
	"context"
	"testing"
	"time"
)

func TestLiveCountryBoundaries(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	idx := NewBoundaryIndex()
	if err := idx.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	for _, iso3 := range []string{"USA", "CHN", "RUS", "KEN", "PAK"} {
		cb, ok := idx.ByISO3(iso3)
		if !ok {
			t.Errorf("%s: not found", iso3)
			continue
		}
		if len(cb.Rings) == 0 {
			t.Errorf("%s: zero rings", iso3)
			continue
		}
		totalVerts := 0
		for _, r := range cb.Rings {
			if len(r) < 3 {
				t.Errorf("%s: a ring has only %d points", iso3, len(r))
			}
			if r[0] != r[len(r)-1] {
				t.Errorf("%s: ring not closed", iso3)
			}
			totalVerts += len(r)
		}
		t.Logf("%s: %d ring(s), %d vertices", iso3, len(cb.Rings), totalVerts)
	}
}
