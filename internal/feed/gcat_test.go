package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestLiveGCAT(t *testing.T) {
	// liveOrSkip's shared budget is two minutes; satcat.tsv alone is 19 MB
	// from a single modest server (plus a 4 MB orgs.tsv), so a cold run gets
	// its own longer window — the same pattern screening_test.go uses for the
	// 34 MB CSL.
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	g := NewGCATIndex()
	start := time.Now()
	if err := g.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	t.Logf("refreshed in %s", time.Since(start).Round(time.Millisecond))

	count := g.Count()
	t.Logf("entries: %d", count)
	if count <= 5000 {
		t.Fatalf("expected more than 5000 numbered objects, got %d — the satcat schema may have moved", count)
	}
	if !g.Loaded() {
		t.Error("Loaded() false after a successful Refresh")
	}

	// ISS: a payload that has been in orbit and NORAD-numbered for decades —
	// if this does not resolve, NORAD lookup itself is broken.
	iss := g.Lookup(25544)
	if iss == nil {
		t.Fatal("NORAD 25544 (ISS) did not resolve")
	}
	t.Logf("25544 -> %-20s owner=%-12s (%-20s) state=%-6s (%-20s) class=%s status=%s launched=%s source=%s",
		iss.Name, iss.Owner, iss.OwnerName, iss.State, iss.StateName, iss.Class, iss.Status, iss.LaunchDate, iss.Source)
	if iss.Source != "gcat" {
		t.Errorf("ISS entry Source = %q, want %q", iss.Source, "gcat")
	}
	if iss.NORAD != 25544 {
		t.Errorf("ISS entry NORAD = %d, want 25544", iss.NORAD)
	}

	// Starlink: try the id given in the task brief first, but the constellation
	// is large and constantly launching/deorbiting, so fall back to scanning
	// the loaded entries for the name prefix rather than trusting one fixed
	// NORAD number to still be a Starlink (or still be numbered) on any given
	// day.
	star := g.Lookup(44713)
	if star == nil || !strings.HasPrefix(strings.ToUpper(star.Name), "STARLINK") {
		star = nil
		for i := range g.entries {
			if strings.HasPrefix(strings.ToUpper(g.entries[i].Name), "STARLINK") {
				star = &g.entries[i]
				break
			}
		}
	}
	if star == nil {
		t.Fatal("no Starlink entry found by NORAD 44713 or by Name prefix \"Starlink\"")
	}
	t.Logf("%d (%s) -> owner=%s (%s) state=%s (%s) status=%s",
		star.NORAD, star.Name, star.Owner, star.OwnerName, star.State, star.StateName, star.Status)
	// Starlink's owner code is SPXS ("SpaceX/Seattle"), not SPX — see the
	// comment on GCATEntry.Owner. Match on the resolved name, not the code.
	if !strings.Contains(strings.ToUpper(star.OwnerName), "SPACEX") {
		t.Errorf("Starlink OwnerName = %q, want it to mention SpaceX", star.OwnerName)
	}
	if star.State != "US" {
		t.Errorf("Starlink State = %q, want US", star.State)
	}

	// StateName should resolve the same code Lookup just handed back.
	if got := g.StateName(star.State); !strings.Contains(strings.ToUpper(got), "USA") && !strings.Contains(strings.ToUpper(got), "UNITED STATES") {
		t.Errorf("StateName(%q) = %q, want a USA-ish name", star.State, got)
	}

	// Top 10 states, historical totals over every status (reentered objects
	// included — ByState does not filter, see its doc comment).
	byState := g.ByState()
	total := 0
	for _, n := range byState {
		total += n
	}
	if total != count {
		t.Errorf("ByState totals %d, Count() is %d — every entry should land in exactly one state bucket", total, count)
	}
	type stateCount struct {
		code  string
		count int
	}
	ranked := make([]stateCount, 0, len(byState))
	for code, n := range byState {
		ranked = append(ranked, stateCount{code, n})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].count != ranked[j].count {
			return ranked[i].count > ranked[j].count
		}
		return ranked[i].code < ranked[j].code
	})
	t.Logf("states: %d distinct, %d objects total", len(ranked), total)
	t.Logf("top 10 states:")
	for i := 0; i < len(ranked) && i < 10; i++ {
		t.Logf("  %-6s %6d  %s", ranked[i].code, ranked[i].count, g.StateName(ranked[i].code))
	}
	if len(ranked) > 0 && ranked[0].code != "US" {
		t.Logf("note: top state by historical count is %s, not US as the file header documents — data may have shifted since profiling", ranked[0].code)
	}

	// A second Refresh within the TTL must be a cache hit, not a second
	// 19 MB+4 MB download — this is the whole point of cachedJSON.
	restart := time.Now()
	if err := g.Refresh(ctx); err != nil {
		t.Errorf("second refresh (should be cache hit): %v", err)
	}
	if d := time.Since(restart); d > 5*time.Second {
		t.Errorf("second refresh took %s — expected a near-instant cache hit", d.Round(time.Millisecond))
	} else {
		t.Logf("second refresh (cache hit) in %s", d.Round(time.Millisecond))
	}
}
