package feed

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveBotnet probes both abuse.ch trackers and geolocates the result.
//
// The shared liveOrSkip budget is two minutes and this needs more: URLhaus is a
// 6.2 MB download, and a COLD ip-api table then costs one 4.5 s batch per
// hundred addresses — about five batches, twenty-three seconds, on top. A warm
// run (the geolocation table is kept on disk for thirty days, the downloads for
// fifty minutes) finishes in a couple of seconds. liveOrSkip is still called,
// for the GEOCORE_LIVE gate and nothing else; the deadline is replaced.
func TestLiveBotnet(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewBotnet().Fetch(ctx)
	report(t, "botnet_c2", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		return
	}

	// Which tracker each mark rests on, and how many marks each side carries.
	// Feodo has gone quiet — five addresses, last updated 2026-03-04 — so a
	// handful of Feodo marks and hundreds of URLhaus ones is the CORRECT shape
	// today. Logged rather than asserted, because the number that matters is
	// whether Feodo ever comes back, and a test must not fail when it does.
	trackers := map[string]int{}
	families := map[string]int{}
	var hosts, live, urls int
	for _, p := range pts {
		tr, _ := p.Props["tracker"].(string)
		switch tr {
		case "Feodo Tracker", "URLhaus", "Feodo + URLhaus":
		default:
			t.Errorf("%s: unknown tracker %q", p.ID, tr)
		}
		trackers[tr]++

		// The honesty prop. An IP geolocation is the registered city of the
		// address's network — a datacentre's paperwork, not a person's home —
		// and every cyber layer says so on every point. Losing it is the kind
		// of regression nobody notices by looking at the globe.
		if got, _ := p.Props["precision"].(string); got != "ip geolocation (city)" {
			t.Errorf("%s: precision is %q, want %q", p.ID, got, "ip geolocation (city)")
		}

		// placeAddresses' generic "count" must have been renamed. If it is
		// still here the frontend is sizing marks off a field this layer does
		// not define.
		if _, stale := p.Props["count"]; stale {
			t.Errorf("%s: still carries the generic count prop", p.ID)
		}

		nh := propInt(t, p.ID, p.Props, "hosts")
		nl := propInt(t, p.ID, p.Props, "live")
		nu := propInt(t, p.ID, p.Props, "urls")
		if nh < 1 {
			t.Errorf("%s: a place with no hosts should not exist", p.ID)
		}
		if nl > nh {
			t.Errorf("%s: %d live of %d hosts — live counts a subset", p.ID, nl, nh)
		}
		hosts, live, urls = hosts+nh, live+nl, urls+nu

		// 0,0 is the Gulf of Guinea, and it is where a failed geolocation lands
		// if one is ever allowed through instead of dropped.
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: null island — an unplaced address was kept", p.ID)
		}

		for _, f := range strings.Split(mustString(p.Props["malware"]), ", ") {
			if f = strings.TrimSpace(f); f != "" && !strings.HasPrefix(f, "+") {
				families[f]++
			}
		}
	}
	t.Logf("%d marks after city grouping, from %d addresses (%d live, %d payload URLs)",
		len(pts), hosts, live, urls)
	t.Logf("by tracker: %v", trackers)
	t.Logf("families on the most marks: %s", topKeys(families, 12))

	// THE REGRESSION THAT MATTERS. URLhaus tags mix malware families with file
	// formats, CPU architectures and user-agent strings, and unfiltered the
	// commonest "family" on this layer is "elf", with "ua-wget" second. If the
	// denylist is ever bypassed the globe silently starts colouring the world's
	// botnets by executable format, and it still LOOKS fine.
	for _, junk := range []string{"elf", "exe", "32-bit", "mips", "arm", "ua-wget", "censys", "honeypot"} {
		if families[junk] > 0 {
			t.Errorf("%q reached the malware prop on %d marks — the tag denylist is not being applied",
				junk, families[junk])
		}
	}

	// The layer is meant to be a picture of where hosting is tolerated, not a
	// pile on one datacentre. If grouping collapsed everything to a few places
	// the geolocation is failing, and if it grouped nothing the city key is.
	if len(pts) < 20 {
		t.Logf("only %d places — thin. Both trackers quiet, or ip-api rate-limiting a cold run?", len(pts))
	}
	if hosts > 0 && len(pts) > hosts {
		t.Errorf("%d places from %d addresses — grouping cannot invent marks", len(pts), hosts)
	}
}

func propInt(t *testing.T, id string, props map[string]any, key string) int {
	t.Helper()
	v, ok := props[key]
	if !ok {
		t.Errorf("%s: missing %q prop", id, key)
		return 0
	}
	n, ok := v.(int)
	if !ok {
		t.Errorf("%s: %q is %T, want int", id, key, v)
		return 0
	}
	return n
}

func mustString(v any) string {
	s, _ := v.(string)
	return s
}

// TestUrlhausRecentIsAnObjectOfArrays pins the shape that is easy to get wrong.
//
// Every other abuse.ch download is a JSON array. json_recent is an OBJECT keyed
// by listing id whose values are ONE-ELEMENT ARRAYS, so the obvious []entry and
// the almost-as-obvious map[string]entry both fail to decode — and they fail at
// the top of Fetch, where the whole layer goes empty at once. No network needed
// to hold that shape still.
func TestUrlhausRecentIsAnObjectOfArrays(t *testing.T) {
	const payload = `{
	  "3917980": [{"url":"http://182.126.102.26:41130/i","url_status":"online",
	    "dateadded":"2026-09-17 11:27:27 UTC","last_online":"2026-09-17 11:27:27 UTC",
	    "threat":"malware_download","tags":["32-bit","elf","mips","Mozi"],"reporter":"geenensp"}],
	  "3917979": [{"url":"https://www.dropbox.com/scl/fi/x/bundle.zip?dl=1","url_status":"online",
	    "dateadded":"2026-09-17 11:24:42 UTC","last_online":null,
	    "threat":"malware_download","tags":null,"reporter":"anonymous"}],
	  "3917978": [{"url":"http://185.196.9.9/bins/x.arm7","url_status":"offline",
	    "dateadded":"2026-09-16 09:00:00 UTC","last_online":"2026-09-16 09:10:00 UTC",
	    "threat":"malware_download","tags":["mirai","arm7"],"reporter":"abuse_ch"}]
	}`
	var recent map[string][]urlhausEntry
	if err := json.Unmarshal([]byte(payload), &recent); err != nil {
		t.Fatalf("the documented shape must decode: %v", err)
	}
	if len(recent) != 3 {
		t.Fatalf("want 3 listings, got %d", len(recent))
	}
	// A null tags array must arrive as an empty slice, not a panic on range.
	if got := recent["3917979"][0].Tags; got != nil {
		t.Errorf("null tags should decode to nil, got %v", got)
	}
	// And the flat array everyone reaches for first must NOT decode, or this
	// test is pinning nothing.
	var flat []urlhausEntry
	if json.Unmarshal([]byte(payload), &flat) == nil {
		t.Error("json_recent decoded as a flat array — the payload shape has changed")
	}
}

// TestBotnetFiltersUrlhausToLiveAddresses covers the three decisions that turn
// 12,872 noisy entries into a layer, on a payload small enough to read.
func TestBotnetFiltersUrlhausToLiveAddresses(t *testing.T) {
	cases := []struct {
		url  string
		want string
		why  string
	}{
		{"http://182.126.102.26:41130/i", "182.126.102.26", "a port must not defeat ParseIP"},
		{"http://185.196.9.9/bins/x.arm7", "185.196.9.9", "the plain case"},
		{"https://www.dropbox.com/scl/fi/x/bundle.zip?dl=1", "", "a domain has no coordinate without DNS"},
		{"http://127.0.0.1/x", "", "loopback is not infrastructure"},
		{"http://192.168.1.10:8080/x", "", "RFC1918 is not reachable, let alone locatable"},
		{"http://[fe80::1]/x", "", "link-local, same reasoning as RFC1918"},
		{"http://[fd00::1]:8080/x", "", "IPv6 unique-local is the RFC1918 of v6"},
		// No IPv6 host has been seen in the online set, but Hostname strips the
		// brackets and ip-api resolves v6, so one would be handled rather than
		// quietly dropped the day it appears.
		{"http://[2606:4700::1111]:8443/x", "2606:4700::1111", "a global v6 host is kept, brackets stripped"},
		{"not a url at all", "", "junk must not become a host"},
		{"", "", "an empty url must not become a host"},
	}
	for _, c := range cases {
		if got := addressHost(c.url); got != c.want {
			t.Errorf("addressHost(%q) = %q, want %q — %s", c.url, got, c.want, c.why)
		}
	}
}

// TestBotnetFamilyDropsFormatAndFetcherTags is the unit half of the live
// denylist check: the raw tag stream's top entries are "elf" and "ua-wget", and
// only two of the six below are anything to do with a malware family.
func TestBotnetFamilyDropsFormatAndFetcherTags(t *testing.T) {
	drop := []string{"elf", "ELF", "32-bit", "mips", "arm7", "ua-wget", "censys",
		"honeypot", "cowrie", "opendir", "iot", "docker", "stego", "arc",
		"SuperH", "c2-monitor-auto", "malware-download", "", "   ",
		// Bare categories. Dropped whole, which is what lets the families that
		// merely END in one of these words survive (see keep, below).
		"rat", "loader", "stealer", "miner", "trojan", "botnet",
		// Tags that carry a shape rather than a name, which no word list can
		// enumerate: an address with the dots turned into dashes (four of these
		// are in the top twenty raw tags), a date written with x separators,
		// and six-character fragments of a sample hash. Each would otherwise
		// appear on the globe as a malware family.
		"176-65-139-227", "176-65-139-136", "10.0.0.1", "8080",
		"10x09x2026", "54e64e", "d52f85", "x86-32"}
	for _, tag := range drop {
		if got := botnetFamily(tag); got != "" {
			t.Errorf("botnetFamily(%q) = %q, want it dropped", tag, got)
		}
	}
	keep := []string{"Mozi", "mirai", "gafgyt", "P2Pinfect", "Vidar", "AsyncRAT",
		"dropped-by-amadey", "QakBot", "Emotet", "Kaiji", "sora", "Tsunami",
		// The shape rules must not eat a name that merely looks technical.
		// "deadbeef" is all hex but has no digit; "b374k" has a digit but a
		// non-hex letter; "SolarisLoader" ends in a word the denylist holds.
		"deadbeef", "b374k", "SolarisLoader", "donutloader", "RedLineStealer",
		// An unknown new family must survive: the denylist fails OPEN on
		// purpose, because family names are invented faster than this file is
		// edited.
		"SomeBrandNewLoader2027"}
	for _, tag := range keep {
		if got := botnetFamily(tag); got != tag {
			t.Errorf("botnetFamily(%q) = %q, want it kept", tag, got)
		}
	}
}

// TestAbuseTimeReadsAllThreeFormats — two feeds, three timestamp layouts, none
// of them RFC 3339. Getting this wrong does not error, it silently zeroes
// last_seen and makes a six-month-old Feodo mark look as fresh as a URLhaus one.
func TestAbuseTimeReadsAllThreeFormats(t *testing.T) {
	cases := []struct{ in, want string }{
		{"2022-06-04 21:24:53", "2022-06-04T21:24:53Z"},     // Feodo first_seen
		{"2026-03-07", "2026-03-07T00:00:00Z"},              // Feodo last_online: date only
		{"2026-09-17 11:27:27 UTC", "2026-09-17T11:27:27Z"}, // URLhaus, with the suffix
		{"  2026-09-17 11:27:27 UTC  ", "2026-09-17T11:27:27Z"},
	}
	for _, c := range cases {
		got := abuseTime(c.in)
		if got.IsZero() {
			t.Errorf("abuseTime(%q) failed to parse", c.in)
			continue
		}
		if s := got.Format(time.RFC3339); s != c.want {
			t.Errorf("abuseTime(%q) = %s, want %s", c.in, s, c.want)
		}
	}
	// 163 rows of Feodo's archive have an empty last_online. The zero Time is
	// the right answer because it loses every After() comparison, so callers
	// need no branch.
	for _, bad := range []string{"", "   ", "UTC", "never", "2026-13-45", "2026/03/07"} {
		if got := abuseTime(bad); !got.IsZero() {
			t.Errorf("abuseTime(%q) = %s, want the zero Time", bad, got)
		}
	}
}

func TestBotnetTrackerNamesBothSources(t *testing.T) {
	cases := []struct {
		feodo, urlhaus int
		want           string
	}{
		{0, 12, "URLhaus"},
		{3, 0, "Feodo Tracker"},
		{1, 4, "Feodo + URLhaus"},
	}
	for _, c := range cases {
		if got := botnetTracker(c.feodo, c.urlhaus); got != c.want {
			t.Errorf("botnetTracker(%d, %d) = %q, want %q", c.feodo, c.urlhaus, got, c.want)
		}
	}
	// The denylist is a literal and literals rot. A quick sanity sweep: every
	// key lower-case, because botnetFamily looks them up lower-cased and a
	// capitalised entry would silently never match.
	var wrong []string
	for k := range botnetTagNoise {
		if k != strings.ToLower(k) {
			wrong = append(wrong, k)
		}
	}
	sort.Strings(wrong)
	if len(wrong) > 0 {
		t.Errorf("denylist keys must be lower-case, these are not: %v", wrong)
	}
}
