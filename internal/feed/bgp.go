package feed

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// BGP hijacks — someone announcing address space that is not theirs.
//
// A hijack is the internet's routing table being lied to: an autonomous
// system originates a prefix belonging to another, and traffic for the victim
// flows to the hijacker instead. Cloudflare Radar detects these from its BGP
// vantage points and scores each by how many independent signals agree —
// RPKI invalid, IRR mismatch, a bogon origin. Most low scores are fat-fingered
// configuration; the high ones are the interesting kind.
//
// One mark per hijacking network, placed on its registered country, listing
// the victims and prefixes. The country is what Radar knows, and the mark says
// so.
//
// Same token as the outage layer, same envelope.
const bgpMinConfidence = 4

type BGPHijacks struct {
	radar *Radar
}

// NewBGPHijacks returns nil without a token; see NewRadar for why the return
// type is the interface.
func NewBGPHijacks(token string) Source {
	if token == "" {
		return nil
	}
	return &BGPHijacks{radar: &Radar{
		client: NewClient(60 * time.Second),
		token:  token,
		geo:    newGeocoder("radar-countries.json"),
	}}
}

func (b *BGPHijacks) Name() string { return "bgp_hijacks" }

func (b *BGPHijacks) Interval() time.Duration { return 15 * time.Minute }
func (b *BGPHijacks) Timeout() time.Duration  { return 3 * time.Minute }

type bgpEvent struct {
	ID              int64    `json:"id"`
	HijackerASN     int64    `json:"hijacker_asn"`
	HijackerCountry string   `json:"hijacker_country"`
	VictimASNs      []int64  `json:"victim_asns"`
	VictimCountries []string `json:"victim_countries"`
	Prefixes        []string `json:"prefixes"`
	Confidence      int      `json:"confidence_score"`
	OnGoing         int      `json:"on_going_count"`
	Stale           bool     `json:"is_stale"`
	MaxMsgTS        string   `json:"max_msg_ts"`
	MinHijackTS     string   `json:"min_hijack_ts"`
	Tags            []struct {
		Name  string `json:"name"`
		Score int    `json:"score"`
	} `json:"tags"`
}

func (b *BGPHijacks) Fetch(ctx context.Context) ([]Point, error) {
	q := url.Values{}
	q.Set("per_page", "100")
	q.Set("dateRange", "1d")
	q.Set("format", "json")
	var out struct {
		Result struct {
			Events  []bgpEvent `json:"events"`
			ASNInfo []struct {
				ASN         int64  `json:"asn"`
				Name        string `json:"org_name"`
				CountryCode string `json:"country_code"`
			} `json:"asn_info"`
		} `json:"result"`
	}
	if err := b.radar.get(ctx, "bgp/hijacks/events", q, &out); err != nil {
		return nil, fmt.Errorf("bgp: %w", err)
	}

	asName := map[int64]string{}
	for _, a := range out.Result.ASNInfo {
		asName[a.ASN] = a.Name
	}

	// One mark per hijacker AS. The same network usually originates several
	// prefixes in one incident; that is one event on the map, not five.
	type hijacker struct {
		asn      int64
		cc       string
		events   []bgpEvent
		prefixes map[string]bool
		victims  map[string]bool
		best     int
		ongoing  int
		latest   time.Time
	}
	byAS := map[int64]*hijacker{}
	for _, e := range out.Result.Events {
		if e.Confidence < bgpMinConfidence || e.HijackerASN == 0 {
			continue
		}
		h := byAS[e.HijackerASN]
		if h == nil {
			h = &hijacker{asn: e.HijackerASN, cc: e.HijackerCountry,
				prefixes: map[string]bool{}, victims: map[string]bool{}}
			byAS[e.HijackerASN] = h
		}
		h.events = append(h.events, e)
		for _, p := range e.Prefixes {
			h.prefixes[p] = true
		}
		for i, v := range e.VictimASNs {
			cc := ""
			if i < len(e.VictimCountries) && e.VictimCountries[i] != "null" {
				cc = " (" + e.VictimCountries[i] + ")"
			}
			name := asName[v]
			if name == "" {
				name = fmt.Sprintf("AS%d", v)
			}
			h.victims[name+cc] = true
		}
		if e.Confidence > h.best {
			h.best = e.Confidence
		}
		h.ongoing += e.OnGoing
		if t := radarTime(e.MaxMsgTS + "Z"); t.After(h.latest) {
			h.latest = t
		}
	}

	asns := make([]int64, 0, len(byAS))
	for a := range byAS {
		asns = append(asns, a)
	}
	sort.Slice(asns, func(i, j int) bool { return asns[i] < asns[j] })

	points := make([]Point, 0, len(asns))
	for _, a := range asns {
		h := byAS[a]
		cc := strings.ToLower(h.cc)
		if cc == "" || cc == "eu" || cc == "null" {
			continue // no registered country to place it on
		}
		id := "country:" + strings.ToUpper(cc)
		loc, ok := b.radar.geo.lookup(id)
		if !ok {
			loc, ok = b.radar.geo.resolve(ctx, id, countryNameOf(strings.ToUpper(cc)), cc)
		}
		if !ok {
			slog.Warn("bgp: hijacker country could not be placed", "cc", cc)
			continue
		}
		name := asName[a]
		if name == "" {
			name = fmt.Sprintf("AS%d", a)
		}
		prefixes := keysOf(h.prefixes)
		victims := keysOf(h.victims)

		level := "possible"
		if h.best >= 8 {
			level = "likely"
		}
		props := map[string]any{
			"hijacker":   fmt.Sprintf("AS%d %s", a, name),
			"country":    strings.ToUpper(h.cc),
			"confidence": h.best,
			"level":      level,
			"events_24h": len(h.events),
			"ongoing":    h.ongoing,
			"prefixes":   strings.Join(prefixes, ", "),
			"victims":    strings.Join(victims, "; "),
			"precision":  "country of the hijacking network",
		}
		if !h.latest.IsZero() {
			props["latest"] = h.latest.Format(time.RFC3339)
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("bgp-%d", a),
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %d prefix hijack%s", name, len(prefixes), plural(len(prefixes))),
			Time:  h.latest,
			Props: props,
		})
	}
	b.radar.geo.save()
	return points, nil
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = append(out[:8], fmt.Sprintf("+%d more", len(out)-8))
	}
	return out
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// countryNameOf gives an ISO 3166-1 alpha-2 code its English name, for the
// geocoder and for labels. x/text carries the CLDR table — every code,
// including Kosovo — and the small map below is kept as the fallback for
// anything CLDR spells unhelpfully ("Congo - Kinshasa").
func countryNameOf(cc string) string {
	cc = strings.ToUpper(cc)
	if n, ok := isoNames[cc]; ok {
		return n
	}
	if r, err := language.ParseRegion(cc); err == nil {
		if n := display.English.Regions().Name(r); n != "" {
			return n
		}
	}
	return cc
}

var isoNames = map[string]string{
	"US": "United States", "RU": "Russia", "GB": "United Kingdom", "FR": "France", "DE": "Germany",
	"CN": "China", "BD": "Bangladesh", "ES": "Spain", "IN": "India", "BR": "Brazil", "IR": "Iran",
	"UA": "Ukraine", "NL": "Netherlands", "JP": "Japan", "KR": "South Korea", "TR": "Turkey",
	"ID": "Indonesia", "VN": "Vietnam", "PK": "Pakistan", "NG": "Nigeria", "ZA": "South Africa",
	"MX": "Mexico", "AR": "Argentina", "IT": "Italy", "PL": "Poland", "CA": "Canada", "AU": "Australia",
	"HK": "Hong Kong", "SG": "Singapore", "TW": "Taiwan", "TH": "Thailand", "MY": "Malaysia",
	"SA": "Saudi Arabia", "AE": "United Arab Emirates", "EG": "Egypt", "IQ": "Iraq", "IL": "Israel",
	"SE": "Sweden", "NO": "Norway", "FI": "Finland", "CH": "Switzerland", "AT": "Austria", "BE": "Belgium",
	"CZ": "Czechia", "RO": "Romania", "HU": "Hungary", "BG": "Bulgaria", "GR": "Greece", "PT": "Portugal",
	"KZ": "Kazakhstan", "UZ": "Uzbekistan", "PH": "Philippines", "CO": "Colombia", "CL": "Chile", "PE": "Peru",
	"VE": "Venezuela", "KE": "Kenya", "ET": "Ethiopia", "MA": "Morocco", "DZ": "Algeria", "TN": "Tunisia",
	"CD": "Democratic Republic of the Congo", "CG": "Republic of the Congo", "MM": "Myanmar",
	"CI": "Ivory Coast", "LA": "Laos", "SY": "Syria", "MD": "Moldova", "MK": "North Macedonia",
}
