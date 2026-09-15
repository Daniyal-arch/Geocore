package feed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// IP geolocation, batched and cached, for the cyber layers.
//
// A threat feed is a list of addresses; a globe needs places. ip-api resolves
// a hundred addresses per POST at fifteen POSTs a minute, free for
// non-commercial use over plain HTTP, which is what this project is. Fifteen
// hundred Tor exits are fifteen calls.
//
// The table is kept on disk permanently. An address's location changes on the
// order of years; asking again every hour would be the whole quota spent on
// answers we already hold. Entries are re-asked after thirty days so a
// re-assigned block does eventually move.
//
// WHAT THE LOCATION MEANS: the registered location of the address's network,
// to the city where the database knows one. For a Tor exit or a hijacked
// netblock that is the right question — where is this infrastructure — and
// it is stated on every point as precision "ip geolocation (city)".
const ipAPIBatch = "http://ip-api.com/batch?fields=status,country,countryCode,city,lat,lon,isp,org,as,query"

const (
	ipGeoBatch   = 100
	ipGeoGap     = 4500 * time.Millisecond // 13 a minute; their limit is 15
	ipGeoRefresh = 30 * 24 * time.Hour
)

type ipLoc struct {
	Lat     float64   `json:"lat"`
	Lon     float64   `json:"lon"`
	Country string    `json:"country"`
	CC      string    `json:"cc"`
	City    string    `json:"city,omitempty"`
	ISP     string    `json:"isp,omitempty"`
	Org     string    `json:"org,omitempty"`
	AS      string    `json:"as,omitempty"`
	At      time.Time `json:"at"`
	Miss    bool      `json:"miss,omitempty"`
}

type ipGeocoder struct {
	client *http.Client
	mu     sync.Mutex
	table  map[string]ipLoc
	last   time.Time
	dirty  bool
}

const ipGeoCacheFile = "ipgeo.json"

var ipGeo = newIPGeocoder()

func newIPGeocoder() *ipGeocoder {
	g := &ipGeocoder{client: NewClient(30 * time.Second), table: map[string]ipLoc{}}
	if b, _, ok := loadCache(ipGeoCacheFile); ok {
		_ = json.Unmarshal(b, &g.table)
	}
	return g
}

// resolve returns a location for every address it can, asking ip-api only
// for the ones the table does not hold. Addresses it cannot place are simply
// absent from the result.
func (g *ipGeocoder) resolve(ctx context.Context, ips []string) map[string]ipLoc {
	out := map[string]ipLoc{}
	var ask []string

	g.mu.Lock()
	for _, ip := range ips {
		if e, ok := g.table[ip]; ok && time.Since(e.At) < ipGeoRefresh {
			if !e.Miss {
				out[ip] = e
			}
			continue
		}
		ask = append(ask, ip)
	}
	g.mu.Unlock()

	for start := 0; start < len(ask); start += ipGeoBatch {
		end := min(start+ipGeoBatch, len(ask))
		if ctx.Err() != nil {
			break
		}
		results, err := g.batch(ctx, ask[start:end])
		if err != nil {
			// Network trouble: leave these absent, they are asked again next
			// poll. The quota is per minute and a burst of failures would
			// otherwise wait a month.
			continue
		}
		g.mu.Lock()
		for ip, loc := range results {
			g.table[ip] = loc
			if !loc.Miss {
				out[ip] = loc
			}
		}
		g.dirty = true
		g.mu.Unlock()
	}
	g.save()
	return out
}

func (g *ipGeocoder) batch(ctx context.Context, ips []string) (map[string]ipLoc, error) {
	g.throttle(ctx)

	body, _ := json.Marshal(ips)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ipAPIBatch, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("ip-api: 429")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ip-api: status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Status  string  `json:"status"`
		Country string  `json:"country"`
		CC      string  `json:"countryCode"`
		City    string  `json:"city"`
		Lat     float64 `json:"lat"`
		Lon     float64 `json:"lon"`
		ISP     string  `json:"isp"`
		Org     string  `json:"org"`
		AS      string  `json:"as"`
		Query   string  `json:"query"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("ip-api: decode %d bytes: %w", len(b), err)
	}
	now := time.Now().UTC()
	out := make(map[string]ipLoc, len(rows))
	for _, r := range rows {
		if r.Status != "success" || r.Lat == 0 && r.Lon == 0 {
			out[r.Query] = ipLoc{At: now, Miss: true}
			continue
		}
		out[r.Query] = ipLoc{Lat: r.Lat, Lon: r.Lon, Country: r.Country, CC: r.CC,
			City: r.City, ISP: r.ISP, Org: r.Org, AS: r.AS, At: now}
	}
	return out, nil
}

func (g *ipGeocoder) throttle(ctx context.Context) {
	g.mu.Lock()
	wait := ipGeoGap - time.Since(g.last)
	g.last = time.Now().Add(max(0, wait))
	g.mu.Unlock()
	if wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

func (g *ipGeocoder) save() {
	g.mu.Lock()
	if !g.dirty {
		g.mu.Unlock()
		return
	}
	b, err := json.Marshal(g.table)
	g.dirty = false
	g.mu.Unlock()
	if err == nil {
		saveCache(ipGeoCacheFile, b)
	}
}

// cityKey groups addresses that geolocate to the same place. Two decimals is
// about a kilometre — the database's own precision for a city.
func cityKey(l ipLoc) string {
	return fmt.Sprintf("%.2f,%.2f", l.Lat, l.Lon)
}
