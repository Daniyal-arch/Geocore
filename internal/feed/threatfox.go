package feed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ThreatFox — where malware is being commanded from, today.
//
// abuse.ch's ThreatFox is a shared list of indicators of compromise: the
// addresses, domains and hashes that current malware campaigns use. The ones
// with an address are the map-shaped ones — a botnet's command-and-control
// server is a machine in a datacentre somewhere, and geolocating it puts the
// campaign's infrastructure on the globe next to the Tor exits and the rogue
// netblocks. Each mark carries the malware families seen there and the
// reporter's confidence.
//
// Free with an Auth-Key; the same key serves URLhaus and MalwareBazaar. One
// POST an hour returns the last day's indicators, about 2,500 of them, of
// which several hundred are IP:port.
const threatFoxURL = "https://threatfox-api.abuse.ch/api/v1/"

type ThreatFox struct {
	client *http.Client
	key    string
}

func NewThreatFox(key string) Source {
	if key == "" {
		return nil
	}
	// A day's indicators is several megabytes served slowly; sixty seconds
	// was not enough to read the body.
	return &ThreatFox{client: NewClient(180 * time.Second), key: key}
}

func (t *ThreatFox) Name() string { return "malware_c2" }

func (t *ThreatFox) Interval() time.Duration { return 1 * time.Hour }
func (t *ThreatFox) Timeout() time.Duration  { return 6 * time.Minute }

type tfIOC struct {
	IOC        string `json:"ioc"`
	Type       string `json:"ioc_type"`
	ThreatType string `json:"threat_type"`
	Malware    string `json:"malware_printable"`
	Confidence int    `json:"confidence_level"`
	FirstSeen  string `json:"first_seen"`
	Reporter   string `json:"reporter"`
}

func (t *ThreatFox) Fetch(ctx context.Context) ([]Point, error) {
	body, _ := json.Marshal(map[string]any{"query": "get_iocs", "days": 1})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, threatFoxURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Auth-Key", t.key)

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("threatfox: %w", Redact(err, t.key))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("threatfox: status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		Status string  `json:"query_status"`
		Data   []tfIOC `json:"data"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("threatfox: decode %d bytes: %w", len(b), err)
	}
	if out.Status != "ok" {
		return nil, fmt.Errorf("threatfox: %s", out.Status)
	}

	// Addresses only. Domains and hashes are real indicators with nowhere to
	// stand on a globe.
	type hit struct{ malware, threat string }
	byIP := map[string][]hit{}
	var ips []string
	for _, i := range out.Data {
		if i.Type != "ip:port" {
			continue
		}
		host, _, err := net.SplitHostPort(i.IOC)
		if err != nil {
			host = i.IOC
		}
		if net.ParseIP(host) == nil {
			continue
		}
		if _, seen := byIP[host]; !seen {
			ips = append(ips, host)
		}
		byIP[host] = append(byIP[host], hit{i.Malware, i.ThreatType})
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("threatfox: no addresses among %d indicators", len(out.Data))
	}

	points := placeAddresses(ctx, "tf", ips, nil)

	// placeAddresses counts addresses per place; this layer's meaning is the
	// families behind them. Re-derive per place from the same geolocation.
	locs := ipGeo.resolve(ctx, ips)
	families := map[string]map[string]int{}
	threats := map[string]map[string]int{}
	for ip, hits := range byIP {
		l, ok := locs[ip]
		if !ok {
			continue
		}
		k := cityKey(l)
		if families[k] == nil {
			families[k], threats[k] = map[string]int{}, map[string]int{}
		}
		for _, h := range hits {
			families[k][h.malware]++
			threats[k][strings.ReplaceAll(h.threat, "_", " ")]++
		}
	}
	for i := range points {
		k := strings.ReplaceAll(strings.TrimPrefix(points[i].ID, "tf-"), "_", ",")
		points[i].Props["servers"] = points[i].Props["count"]
		delete(points[i].Props, "count")
		points[i].Props["malware"] = topKeys(families[k], 4)
		points[i].Props["threat"] = topKeys(threats[k], 2)
		points[i].Label = strings.Replace(points[i].Label, " — ", " — ", 1) + " C2 servers"
	}
	return points, nil
}

// topKeys lists the most frequent keys, most first.
func topKeys(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var all []kv
	for k, v := range m {
		if k != "" {
			all = append(all, kv{k, v})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v || all[i].v == all[j].v && all[i].k < all[j].k })
	out := make([]string, 0, n)
	for i := 0; i < len(all) && i < n; i++ {
		out = append(out, all[i].k)
	}
	if len(all) > n {
		out = append(out, fmt.Sprintf("+%d", len(all)-n))
	}
	return strings.Join(out, ", ")
}
