package feed

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Botnet hosts abuse.ch has CHECKED and found serving.
//
// WHAT THIS LAYER CLAIMS, AND HOW IT DIFFERS FROM malware_c2 (ThreatFox)
// ThreatFox next door is a REPORTING feed: anybody with an account submits an
// indicator — a domain, a hash, an address — and it appears with a confidence
// score attached. It is broad by design, it covers every malware type there is,
// and most of it is somebody's word.
//
// This layer takes the opposite trade. Both of its sources are keyless abuse.ch
// trackers that go and LOOK: Feodo Tracker only lists an address once it has
// answered with a valid botnet C2 response, and URLhaus re-checks every URL it
// holds and records whether the payload is still being served from it. So every
// mark here is a machine that was confirmed to be distributing or commanding
// malware at the last check, not one that somebody reported. Narrower,
// verified, and with a live/dead answer attached — which is why it earns a slot
// beside ThreatFox instead of duplicating it. The distinction is carried onto
// every point as the "tracker" prop, where ThreatFox's layer carries
// "confidence": a probe result versus a reporter's opinion.
//
// THE UNPLEASANT FINDING: FEODO TRACKER HAS GONE QUIET
// This layer was specified as "live botnet command-and-control servers" on the
// strength of Feodo. Feodo is not that any more, and the code must not pretend
// otherwise. Measured 2026-09-17:
//
//   - ipblocklist.json is 1.8 KB and holds FIVE addresses, one of them online.
//   - Its CSV twin carries the header "Last updated: 2026-03-04" — six months
//     stale.
//   - The five-year archive (ipblocklist_aggressive.csv, 7,980 rows) shows the
//     collapse plainly. Rows by year of last sighting: 2021: 1,540, 2022: 3,207,
//     2023: 2,958, 2024: 91, 2025: 13, 2026: 8. Eleven rows in the whole of the
//     last twelve months.
//   - feodotracker.abuse.ch/blocklist/ carries abuse.ch's own banner across the
//     top: "Our Feodo Tracker datasets are currently empty."
//
// That is not a parser fault and a future reader should not go hunting for one.
// Feodo is kept anyway, for four reasons: it costs 1.8 KB a poll; it is the only
// source here for BANKING-TROJAN C2 (QakBot, Emotet, Dridex, TrickBot,
// BumbleBee, Pikabot, BazarLoader), a class URLhaus's IoT-heavy mix does not
// contain; its five rows are still five real C2 servers; and if abuse.ch
// restarts the tracker this layer picks it up with no code change. Today it
// contributes about four marks. URLhaus carries the rest.
//
// WHY FEODO'S ARCHIVE IS NOT USED
// ipblocklist_aggressive.csv would give 7,607 addresses and a satisfying
// scatter, and it would be a lie: it is a museum of infrastructure taken down
// years ago, on addresses long since re-leased to somebody innocent. abuse.ch
// say so themselves — "definitely will cause false positives". Mapping 2021's
// dead C2 as though it were today's is precisely the failure this comment
// exists to prevent.
//
// WHY URLHAUS IS INCLUDED, AND WHAT WAS THROWN AWAY TO MAKE IT SANE
// json_recent is a rolling 30-day window: 12,872 entries, 6.2 MB (it was
// described as 4.1 MB — it has grown). Two filters cut it down to something a
// globe can say something true with:
//
//   - ONLINE ONLY. 11,468 of the 12,872 are offline — already taken down. They
//     are a month of history, not live infrastructure, and keeping them would
//     also take the geolocation bill from 455 addresses to 4,637 (five batches
//     to forty-seven; twenty-three seconds to three and a half minutes) in order
//     to make the layer claim the opposite of what it means.
//   - IP-LITERAL HOSTS ONLY. 1,419 entries are served from a domain name. A
//     domain has no coordinate without a DNS lookup, and resolving 572 names on
//     every poll is a different and much slower job than this one. Dropped
//     deliberately, and said out loud here rather than silently.
//
// What survives is 1,404 live URLs on 455 distinct addresses, and the tag mix
// confirms it is genuinely botnet-shaped rather than generic malware: Mozi on
// 178 addresses, mirai on 174, then P2Pinfect, connectwise, gafgyt, Vidar. Mozi
// and Mirai spread by making each infected device serve the next victim its
// payload, so an online Mozi host IS a botnet node rather than merely a file
// server — which is what lets both sources sit honestly under one name.
const (
	feodoIPBlocklistURL = "https://feodotracker.abuse.ch/downloads/ipblocklist.json"
	urlhausRecentURL    = "https://urlhaus.abuse.ch/downloads/json_recent/"
)

// botnetCacheTTL is deliberately just under the poll interval.
//
// Above a development restart loop and below a scheduled poll: a restart inside
// the hour serves the copy on disk, while the hourly poll always refreshes.
// Without it, every `go run` re-pulls 6.2 MB from a service funded by donations,
// which is the behaviour diskcache.go exists to stop.
const botnetCacheTTL = 50 * time.Minute

type Botnet struct {
	client *http.Client
}

// NewBotnet needs no credential: both downloads are open, which is half the
// reason this layer is worth having next to the keyed ThreatFox one.
func NewBotnet() *Botnet {
	// URLhaus is 6.2 MB from a volunteer-run host and is not always quick.
	// The same sixty seconds that was too short for ThreatFox is too short here.
	return &Botnet{client: NewClient(180 * time.Second)}
}

func (b *Botnet) Name() string { return "botnet_c2" }

// One hour.
//
// Upstream, URLhaus updates continuously and Feodo regenerates every five
// minutes — but neither MOVES on that scale: a payload host that is up now is
// almost certainly up in ten minutes, and Feodo currently has nothing to
// regenerate. Against that, one poll costs a 6.2 MB download from a donated
// server plus five ip-api batches out of a quota of fifteen a minute that Tor
// and ThreatFox are drawing on too. Hourly is the rate at which the answer
// actually changes; anything faster spends somebody else's bandwidth to redraw
// the same dots.
func (b *Botnet) Interval() time.Duration { return 1 * time.Hour }

// The download can take a minute and a half on a bad line, and a COLD
// geolocation table adds five batches at 4.5 s apiece. Eight minutes leaves room
// for both, plus growth in the online host count.
func (b *Botnet) Timeout() time.Duration { return 8 * time.Minute }

// feodoC2 is one row of ipblocklist.json.
//
// The payload also carries port (int), hostname (string OR null — reverse DNS,
// absent for most), as_number (int) and as_name (string). None is decoded: the
// network behind an address is already derived by placeAddresses from the same
// ip-api lookup that produced the coordinate, so taking Feodo's copy as well
// would put two differently-spelled answers on one mark — the live payload
// spells one operator both "DIGITALOCEAN-ASN" and "DIGITALOCEAN-ASN -
// DigitalOcean, LLC".
type feodoC2 struct {
	IP         string `json:"ip_address"`
	Status     string `json:"status"` // "online" | "offline"
	Country    string `json:"country"`
	FirstSeen  string `json:"first_seen"`
	LastOnline string `json:"last_online"`
	Malware    string `json:"malware"`
}

// urlhausEntry is one record of json_recent.
//
// TRAP: json_recent IS NOT A LIST. It is an OBJECT keyed by URLhaus id, and
// every value is a ONE-ELEMENT ARRAY holding the record:
//
//	{"3917980": [{"url": "...", "url_status": "online", ...}], ...}
//
// Decoding it into []urlhausEntry — the shape every other abuse.ch download has
// — fails with "cannot unmarshal object into Go value of type []feed.…", and
// map[string]urlhausEntry fails the same way one level down. All 12,872 values
// were checked and every one holds exactly one element; the extra nesting is
// still read as a slice, because that is what it is.
type urlhausEntry struct {
	URL        string   `json:"url"`
	Status     string   `json:"url_status"` // "online" | "offline" | "unknown"
	DateAdded  string   `json:"dateadded"`
	LastOnline string   `json:"last_online"`
	Tags       []string `json:"tags"` // may be null
}

// botnetHost is what is known about one address, merged across both trackers.
type botnetHost struct {
	families map[string]int
	urls     int  // live payload URLs served from it (URLhaus)
	live     bool // confirmed serving at the tracker's last check
	feodo    bool
	urlhaus  bool
	lastSeen time.Time
}

func (b *Botnet) Fetch(ctx context.Context) ([]Point, error) {
	hosts := map[string]*botnetHost{}
	var ips []string
	host := func(ip string) *botnetHost {
		h := hosts[ip]
		if h == nil {
			h = &botnetHost{families: map[string]int{}}
			hosts[ip] = h
			ips = append(ips, ip)
		}
		return h
	}

	// --- Feodo Tracker: banking-trojan C2 --------------------------------
	var feodo []feodoC2
	ferr := cachedJSON("botnet_c2", "feodo-ipblocklist.json", botnetCacheTTL,
		func() ([]byte, error) { return getBody(ctx, b.client, feodoIPBlocklistURL, nil) },
		&feodo)
	for _, c := range feodo {
		if net.ParseIP(c.IP) == nil {
			continue
		}
		h := host(c.IP)
		h.feodo = true
		if c.Malware != "" {
			h.families[c.Malware]++
		}
		// Feodo's "online" means its own probe got a valid C2 response, which
		// is the same kind of claim as a URLhaus online check.
		if strings.EqualFold(c.Status, "online") {
			h.live = true
		}
		// last_online is a bare DATE here and a full timestamp in URLhaus, and
		// first_seen is a third format again. See abuseTime.
		if t := abuseTime(c.LastOnline); t.After(h.lastSeen) {
			h.lastSeen = t
		}
		if t := abuseTime(c.FirstSeen); t.After(h.lastSeen) {
			h.lastSeen = t
		}
	}

	// --- URLhaus: live malware-distribution hosts ------------------------
	var recent map[string][]urlhausEntry
	uerr := cachedJSON("botnet_c2", "urlhaus-recent.json", botnetCacheTTL,
		func() ([]byte, error) { return getBody(ctx, b.client, urlhausRecentURL, nil) },
		&recent)
	for _, entries := range recent {
		for _, e := range entries {
			if !strings.EqualFold(e.Status, "online") {
				continue
			}
			ip := addressHost(e.URL)
			if ip == "" {
				continue
			}
			h := host(ip)
			h.urlhaus = true
			h.live = true
			h.urls++
			for _, tag := range e.Tags {
				if f := botnetFamily(tag); f != "" {
					h.families[f]++
				}
			}
			if t := abuseTime(e.LastOnline); t.After(h.lastSeen) {
				h.lastSeen = t
			}
			if t := abuseTime(e.DateAdded); t.After(h.lastSeen) {
				h.lastSeen = t
			}
		}
	}

	// One tracker down is a thinner layer, not a dead one — and cachedJSON has
	// already tried the copy on disk before reporting a failure, so reaching the
	// error branch means both the network AND the cache had nothing.
	switch {
	case ferr != nil && uerr != nil:
		return nil, fmt.Errorf("botnet: both trackers failed: feodo: %v; urlhaus: %w", ferr, uerr)
	case ferr != nil:
		slog.Warn("feodo unavailable, serving urlhaus only", "source", "botnet_c2", "err", ferr)
	case uerr != nil:
		slog.Warn("urlhaus unavailable, serving feodo only", "source", "botnet_c2", "err", uerr)
	}
	if len(ips) == 0 {
		// Genuinely reachable now that Feodo is empty: if URLhaus also had no
		// online IP-literal host this would be a real, quiet answer rather than
		// a bug. Name both sides so the log says which one went silent.
		return nil, fmt.Errorf("botnet: no live addresses (feodo %d rows, urlhaus %d ids)",
			len(feodo), len(recent))
	}

	// Map iteration order is random in Go. The point ids come from the
	// geolocation rather than from this slice, so ordering does not affect the
	// output — but the ip-api BATCHES are cut from it, and sorting keeps each
	// request body identical between polls instead of reshuffling a hundred
	// addresses across batch boundaries every hour.
	sort.Strings(ips)

	// --- place them ------------------------------------------------------
	//
	// An address has no coordinate. placeAddresses (tor.go) geolocates the lot
	// and returns ONE MARK PER CITY, which is the only reading that is any use:
	// 455 hosts drawn as 455 dots are mostly invisible, because half of them are
	// stacked on the same handful of datacentres. Grouped, the layer answers the
	// question it is actually for — where is botnet hosting tolerated — and the
	// count on each mark is the strength of the answer.
	//
	// The honesty about what that coordinate means rides along: placeAddresses
	// stamps every point with precision "ip geolocation (city)", which is the
	// registered city of the address's NETWORK — a datacentre's paperwork, not
	// where any person is. A mark in Ashburn is a rack in Ashburn.
	points := placeAddresses(ctx, "botnet", ips, nil)

	// FEODO CARRIES A COUNTRY CODE. IT IS STILL NOT USED FOR PLACEMENT.
	// Every Feodo row has "country": "US" / "GB" / "JP", and it is tempting to
	// treat that as authoritative because it comes from the tracker itself. It
	// cannot be, for a simple reason: a country code has no coordinate.
	// Honouring it would mean placing a machine at a country centroid — QakBot
	// in a field in Kansas — which is a WORSE answer than ip-api's city, not a
	// safer one, and it could not be mixed with URLhaus's addresses, which carry
	// no country at all; two sources placed by two different rules is not one
	// layer. So ip-api decides position for both, uniformly. Feodo's code was
	// used as a cross-CHECK instead, which is what it is good for: on all five
	// current rows the two agree (US/US, US/US, US/US, GB/GB, JP/JP). That
	// agreement is the evidence for trusting ip-api at country level, and the
	// reason no disagreement prop is emitted — there is presently nothing to
	// disagree about.

	// placeAddresses counts ADDRESSES per place. This layer's meaning is which
	// families are hosted there and how much of it is live, so re-derive per
	// place from the same geolocation table. This second resolve() costs nothing
	// and makes no request: the call inside placeAddresses has already filled
	// the in-memory table for every one of these addresses.
	locs := ipGeo.resolve(ctx, ips)
	type agg struct {
		families map[string]int
		urls     int
		live     int
		feodo    int
		urlhaus  int
		lastSeen time.Time
	}
	byPlace := map[string]*agg{}
	for ip, h := range hosts {
		l, ok := locs[ip]
		if !ok {
			continue // ip-api could not place it; placeAddresses dropped it too
		}
		k := cityKey(l)
		a := byPlace[k]
		if a == nil {
			a = &agg{families: map[string]int{}}
			byPlace[k] = a
		}
		for f, n := range h.families {
			a.families[f] += n
		}
		a.urls += h.urls
		if h.live {
			a.live++
		}
		if h.feodo {
			a.feodo++
		}
		if h.urlhaus {
			a.urlhaus++
		}
		if h.lastSeen.After(a.lastSeen) {
			a.lastSeen = h.lastSeen
		}
	}

	for i := range points {
		// Recover the place key from the id placeAddresses built: "botnet-"
		// followed by cityKey with its comma swapped for an underscore.
		k := strings.ReplaceAll(strings.TrimPrefix(points[i].ID, "botnet-"), "_", ",")
		a := byPlace[k]
		if a == nil {
			continue
		}
		p := points[i].Props
		// "count" is placeAddresses' generic name. Every cyber layer renames it
		// to what it actually counts — servers, netblocks — so that the tooltip
		// reads as a sentence rather than as a field dump.
		p["hosts"] = p["count"]
		delete(p, "count")
		p["live"] = a.live
		p["urls"] = a.urls
		p["malware"] = topKeys(a.families, 4)
		p["tracker"] = botnetTracker(a.feodo, a.urlhaus)
		if !a.lastSeen.IsZero() {
			// Deliberately visible. On a Feodo-only mark this reads as a date
			// six months ago, which is the true state of that tracker and must
			// not be hidden behind a freshly-stamped Point.Time.
			p["last_seen"] = a.lastSeen.Format("2006-01-02")
		}
		// Most marks are a single host, so the plural is worth a branch:
		// "Suzano, Brazil — 1 botnet hosts" is the sort of thing that makes a
		// tooltip look machine-made.
		if n, _ := p["hosts"].(int); n == 1 {
			points[i].Label += " botnet host"
		} else {
			points[i].Label += " botnet hosts"
		}
	}
	return points, nil
}

// addressHost returns the host of a URL when it is a literal IP address, and ""
// for a domain name or an unparseable URL.
//
// url.Hostname strips the port and the brackets round an IPv6 literal, and both
// matter: URLhaus is full of high-numbered ports
// ("http://182.126.102.26:41130/i") and net.ParseIP rejects the host:port form
// outright. No IPv6 host has been seen in the online set, but the bracket
// handling comes free with Hostname.
func addressHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return ""
	}
	// Loopback, RFC1918 and friends would come back from ip-api as a failed
	// lookup anyway, but each one still burns a slot in a batch of a hundred and
	// a month in the geolocation table remembering that it failed.
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return ""
	}
	return u.Hostname()
}

// botnetTagNoise is the set of URLhaus tags that are NOT a malware family.
//
// WHY A FILTER IS NEEDED AT ALL — THIS IS THE "NOISIER" PART
// URLhaus tags are freeform and describe several unrelated things at once: the
// family, the file format, the CPU architecture the ELF was built for, the tool
// that fetched it, and sometimes the honeypot that caught it. Counted raw over
// the online set, the commonest "malware family" is "elf" (686 sightings),
// followed by "ua-wget" (485) — a user-agent string. The real families, mirai
// and Mozi, come second and fourth. Colouring a globe by that would label the
// world's botnets by executable format.
//
// A DENYLIST, NOT AN ALLOWLIST, and the direction is the whole point: malware
// family names are open-ended and new ones appear weekly, whereas file formats
// and CPU architectures are a closed and stable set. A denylist therefore fails
// OPEN — an unrecognised new family shows through as itself — and its worst
// failure is cosmetic, one format tag leaking into a label. An allowlist would
// fail CLOSED and silently hide every family invented after this file was
// written, which is the bug you do not find for a year.
//
// Measured against the live online set: 352 of 455 addresses keep at least one
// real family tag, and the top of the list becomes Mozi 178, mirai 174,
// P2Pinfect 12, connectwise 7, gafgyt 6 — which is a description of the modern
// IoT botnet population, and correct.
var botnetTagNoise = map[string]bool{
	// file formats and containers
	"elf": true, "exe": true, "dll": true, "sh": true, "bat": true, "hta": true,
	"lnk": true, "js": true, "vbs": true, "ps1": true, "php": true, "py": true,
	"perl": true, "html": true, "zip": true, "rar": true, "jar": true, "apk": true,
	"iso": true, "img": true, "msi": true, "doc": true, "docx": true, "xls": true,
	"xlsx": true, "xlsm": true, "pdf": true, "7z": true, "gzip": true, "bin": true,
	"ascii": true, "text": true, "script": true, "shell-script": true,
	// CPU architectures
	"32-bit": true, "64-bit": true, "mips": true, "mipsel": true, "arm": true,
	"arm7": true, "armv7": true, "aarch64": true, "x86": true, "x86-64": true,
	"x86-32": true, "i686": true, "i586": true, "powerpc": true, "ppc": true,
	"sparc": true, "sparc64": true, "m68k": true, "sh2": true, "sh3": true,
	"sh4": true, "superh": true, "arc": true, "riscv": true, "motorola": true,
	"renesas": true,
	// platforms and protocols
	"iot": true, "android": true, "linux": true, "windows": true, "macos": true,
	"docker": true, "adb": true, "ssh": true, "telnet": true, "http": true,
	"ftp": true,
	// how it was fetched, caught or hidden — not what it is
	"ua-wget": true, "ua-curl": true, "ua-python-requests": true,
	"ua-go-http-client": true, "censys": true, "honeypot": true, "cowrie": true,
	"dionaea": true, "opendir": true, "unknown": true, "encrypted": true,
	"base64": true, "geofenced": true, "obfuscated": true, "stego": true,
	"c2-monitor-auto": true,
	// restatements of the feed's own category, or of malware in general. Note
	// these are matched WHOLE: "loader" is dropped, "SolarisLoader" and
	// "donutloader" are families and survive.
	"malware-download": true, "payload": true, "loader-payload": true,
	"botnetdomain": true, "rat": true, "loader": true, "downloader": true,
	"dropper": true, "stealer": true, "miner": true, "trojan": true,
	"backdoor": true, "worm": true, "ransomware": true, "botnet": true,
}

// botnetFamily normalises one URLhaus tag to a malware family, or "" when the
// tag says nothing about family.
func botnetFamily(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" || botnetTagNoise[strings.ToLower(tag)] {
		return ""
	}
	// A name cannot be made of shape alone — see shapeOnlyTag.
	if shapeOnlyTag(tag) {
		return ""
	}
	return tag
}

// shapeOnlyTag reports whether a tag carries no name at all, only a shape: an
// address, a date, or a fragment of a hash.
//
// TRAP, AND IT SURVIVED THE FIRST DENYLIST. The tags that are not families are
// not all vocabulary — some are IDENTIFIERS, which no word list can enumerate:
//
//	"176-65-139-227"  an address with the dots turned into dashes, used as a
//	                  campaign label for a block of hosts. Four are in the top
//	                  twenty raw tags, and each would otherwise appear as a
//	                  "malware family" that is really the mark's own coordinates.
//	"10x09x2026"      a date, written with x for a separator.
//	"54e64e", "d52f85" six-character fragments of a sample hash.
//
// Hence two shape rules rather than more entries in the list:
//
//   - digits and separators only (. - _ : x X), with at least one digit. The
//     digit requirement is what keeps a one-letter tag out of it, and x as a
//     separator is what catches the date form. It also sweeps up architecture
//     spellings nobody thought to list, "x86-32" among them.
//   - six or more characters, all hexadecimal, at least one of them a digit.
//     The digit requirement again: it saves any family whose name happens to be
//     spelled out of a-f, while "54e64e" goes.
func shapeOnlyTag(s string) bool {
	if s == "" {
		return true
	}
	digits, hexOnly, sepOnly := 0, true, true
	for _, r := range s {
		isDigit := r >= '0' && r <= '9'
		isHexLetter := r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
		isSep := r == '.' || r == '-' || r == '_' || r == ':' || r == 'x' || r == 'X'
		if isDigit {
			digits++
		}
		if !isDigit && !isHexLetter {
			hexOnly = false
		}
		if !isDigit && !isSep {
			sepOnly = false
		}
	}
	if digits == 0 {
		return false
	}
	return sepOnly || hexOnly && len(s) >= 6
}

// abuseTime parses the THREE timestamp formats these two feeds use between
// them, which is two more than either of them needs.
//
//	Feodo   first_seen   "2022-06-04 21:24:53"       space-separated, UTC implied
//	Feodo   last_online  "2026-03-07"                DATE ONLY, no time at all
//	URLhaus dateadded    "2026-09-17 11:27:27 UTC"   the first form plus " UTC"
//
// None is RFC 3339, so time.Time's own UnmarshalJSON cannot be used on these
// fields — they are carried as strings and parsed here. An empty or
// unparseable value yields the zero Time, which never wins an After()
// comparison and so drops out without a branch at every call site. Feodo's
// last_online is empty on 163 rows of the archive, so this is not theoretical.
func abuseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, "UTC"))
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// botnetTracker names which of the two trackers saw the addresses at a place.
// This is the prop that states the claim: which tracker LOOKED, and therefore
// what kind of confirmation the mark rests on.
func botnetTracker(feodo, urlhaus int) string {
	switch {
	case feodo > 0 && urlhaus > 0:
		return "Feodo + URLhaus"
	case feodo > 0:
		return "Feodo Tracker"
	default:
		return "URLhaus"
	}
}
