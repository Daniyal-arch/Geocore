package feed

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Tor exit nodes — where anonymised traffic re-enters the open internet.
//
// The Tor Project publishes the current exit list itself: every relay that
// will carry traffic out to the web, by address, refreshed hourly. On a globe
// it is a map of the anonymity infrastructure — dense in Germany and the
// Netherlands, thin where hosting is policed — and a reference layer for the
// other cyber feeds: an attack from an exit is an attack from anywhere.
//
// Fifteen hundred addresses collapse to a few hundred places; one mark per
// place, sized by how many exits sit there.
const torExitURL = "https://check.torproject.org/exit-addresses"

type Tor struct {
	client *http.Client
}

func NewTor() *Tor { return &Tor{client: NewClient(60 * time.Second)} }

func (t *Tor) Name() string { return "tor_exits" }

// The list is regenerated hourly upstream.
func (t *Tor) Interval() time.Duration { return 1 * time.Hour }

// Fifteen geolocation batches at ~4.5 s each on a cold table.
func (t *Tor) Timeout() time.Duration { return 4 * time.Minute }

func (t *Tor) Fetch(ctx context.Context) ([]Point, error) {
	body, err := getBody(ctx, t.client, torExitURL, nil)
	if err != nil {
		return nil, fmt.Errorf("tor: %w", err)
	}

	// The file is a sequence of stanzas:
	//   ExitNode <fingerprint>
	//   Published <ts>
	//   LastStatus <ts>
	//   ExitAddress <ip> <ts>
	// Only the addresses matter here; a relay may list more than one.
	seen := map[string]bool{}
	var ips []string
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "ExitAddress" && !seen[f[1]] {
			seen[f[1]] = true
			ips = append(ips, f[1])
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("tor: no exit addresses in %d bytes", len(body))
	}

	return placeAddresses(ctx, "tor", ips, nil), nil
}

// placeAddresses geolocates a list of addresses and returns one point per
// place, carrying the count and the networks behind it. Shared by the cyber
// layers, which are all "a list of addresses" at heart.
//
// extra, if given, adds per-address properties (a netblock, a listing id) to
// the place they land on.
func placeAddresses(ctx context.Context, idPrefix string, ips []string, extra map[string]string) []Point {
	locs := ipGeo.resolve(ctx, ips)

	type place struct {
		loc   ipLoc
		count int
		orgs  map[string]int
		notes []string
	}
	byPlace := map[string]*place{}
	for _, ip := range ips {
		l, ok := locs[ip]
		if !ok {
			continue
		}
		k := cityKey(l)
		p := byPlace[k]
		if p == nil {
			p = &place{loc: l, orgs: map[string]int{}}
			byPlace[k] = p
		}
		p.count++
		org := l.Org
		if org == "" {
			org = l.ISP
		}
		if org != "" {
			p.orgs[org]++
		}
		if extra != nil {
			if n, ok := extra[ip]; ok && len(p.notes) < 5 {
				p.notes = append(p.notes, n)
			}
		}
	}

	keys := make([]string, 0, len(byPlace))
	for k := range byPlace {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	now := time.Now().UTC()
	points := make([]Point, 0, len(keys))
	for _, k := range keys {
		p := byPlace[k]
		// The network hosting most of them, for the label.
		topOrg, topN := "", 0
		for o, n := range p.orgs {
			if n > topN {
				topOrg, topN = o, n
			}
		}
		where := p.loc.City
		if where == "" {
			where = p.loc.Country
		} else if p.loc.Country != "" {
			where += ", " + p.loc.Country
		}
		props := map[string]any{
			"count":     p.count,
			"country":   p.loc.Country,
			"city":      p.loc.City,
			"precision": "ip geolocation (city)",
		}
		if topOrg != "" {
			props["network"] = topOrg
			props["networks"] = len(p.orgs)
		}
		if len(p.notes) > 0 {
			props["listings"] = strings.Join(p.notes, ", ")
		}
		points = append(points, Point{
			ID:    idPrefix + "-" + strings.ReplaceAll(k, ",", "_"),
			Lat:   p.loc.Lat,
			Lon:   p.loc.Lon,
			Label: fmt.Sprintf("%s — %d", where, p.count),
			Time:  now,
			Props: props,
		})
	}
	return points
}
