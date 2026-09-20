package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Border crossings — the land gates between states, from OpenStreetMap.
//
// Every conflict and trade layer on this globe talks about countries as
// shapes; this one draws the specific points where people, trucks and
// refugees actually cross from one to the other, and what closes when
// relations break. A barrier=border_control node is a mapped checkpoint —
// a staffed post, a boom gate, a document check — not a notional line on
// the EEZ or river-basin layers next door.
//
// # THE QUERY
//
// One Overpass QL query, no bbox: `node["barrier"="border_control"];`.
// Two upstream instances are tried in order — overpass-api.de, then the
// kumi.systems mirror — because both were measured busy enough on a
// mid-sized bbox probe to answer 504 "server is probably too busy" on the
// first attempt and succeed on a retry a few seconds later. A GLOBAL query
// over the whole node type is heavier still, so each host gets a few
// retries with a short backoff before the next host is tried.
//
// # A DESCRIPTIVE USER-AGENT IS NOT OPTIONAL HERE
//
// Measured directly: the same request with curl's default User-Agent
// answers HTTP 406 from Apache before it ever reaches the Overpass engine
// — a fair-use block on generic/anonymous clients, not an error from the
// query itself. A descriptive UA with a contact address gets past it and
// on to the real "busy" response underneath.
//
// # RIGHTS
//
// © OpenStreetMap contributors, ODbL — attribution is a licence condition,
// not a courtesy, and is carried in the "source" prop on every point.
const (
	bordersQuery = `[out:json][timeout:180];node["barrier"="border_control"];out body;`

	bordersCacheFile = "border_crossings.json"
	// Seven days: OSM's own map of checkpoints changes on the timescale of
	// actual border policy, not hourly, and this is a heavy global query on
	// a shared community server — reissuing it inside the TTL is exactly
	// the kind of load the licence's fair-use expectations ask against.
	bordersCacheTTL = 7 * 24 * time.Hour

	bordersRetries      = 3
	bordersRetryBackoff = 10 * time.Second
)

var bordersHosts = []string{
	"https://overpass-api.de/api/interpreter",
	"https://overpass.kumi.systems/api/interpreter",
}

type bordersElement struct {
	ID   int64             `json:"id"`
	Lat  float64           `json:"lat"`
	Lon  float64           `json:"lon"`
	Tags map[string]string `json:"tags"`
}

type bordersResponse struct {
	Elements []bordersElement `json:"elements"`
}

type BorderCrossings struct {
	client *http.Client
}

func NewBorderCrossings() *BorderCrossings {
	return &BorderCrossings{client: NewClient(4 * time.Minute)}
}

func (bc *BorderCrossings) Name() string { return "border_crossings" }

func (bc *BorderCrossings) Interval() time.Duration { return bordersCacheTTL + time.Hour }

// Timeout covers the query's own [timeout:180] plus room for a busy-server
// retry across both hosts.
func (bc *BorderCrossings) Timeout() time.Duration { return 8 * time.Minute }

func (bc *BorderCrossings) Fetch(ctx context.Context) ([]Point, error) {
	var elements []bordersElement
	err := cachedJSON("border_crossings", bordersCacheFile, bordersCacheTTL, func() ([]byte, error) {
		return bc.collect(ctx)
	}, &elements)
	if err != nil {
		return nil, fmt.Errorf("border_crossings: %w", err)
	}
	if len(elements) == 0 {
		return nil, fmt.Errorf("border_crossings: decoded to 0 crossings")
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(elements))
	byBand := map[string]int{}
	skipped := 0
	for _, e := range elements {
		if bordersDisused(e.Tags) {
			skipped++
			continue
		}
		if e.Lat == 0 && e.Lon == 0 {
			skipped++
			continue
		}
		band := bordersAccessBand(e.Tags)
		byBand[band]++
		props := map[string]any{
			"osm_id":    e.ID,
			"precision": "OSM node position",
			"source":    "OpenStreetMap contributors, ODbL",
		}
		name := bordersName(e.Tags)
		if name != "" {
			props["name"] = name
		}
		if c := bordersCountry(e.Tags); c != "" {
			props["country"] = c
		}
		if bt := e.Tags["border_type"]; bt != "" {
			props["border_type"] = bt
		}
		if oh := e.Tags["opening_hours"]; oh != "" {
			props["opening_hours"] = oh
		}
		if ac := e.Tags["access"]; ac != "" {
			props["access"] = ac
		}
		props["access_band"] = band

		label := name
		if label == "" {
			label = "Border control"
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("bordercrossing-%d", e.ID),
			Lat:   e.Lat,
			Lon:   e.Lon,
			Label: label,
			Time:  now,
			Props: props,
		})
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("border_crossings: %d nodes, none usable after filtering", len(elements))
	}
	slog.Debug("border_crossings: fetched", "total", len(elements), "plotted", len(points),
		"skipped", skipped, "by_band", byBand)
	return points, nil
}

// collect tries each host in bordersHosts, retrying a busy response a few
// times before moving to the next host — see the doc comment for why this
// is expected, not exceptional, behaviour on this query.
func (bc *BorderCrossings) collect(ctx context.Context) ([]byte, error) {
	form := url.Values{"data": {bordersQuery}}
	var lastErr error
	for _, host := range bordersHosts {
		for attempt := 0; attempt < bordersRetries; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(bordersRetryBackoff):
				}
			}
			body, err := bordersPost(ctx, bc.client, host, form)
			if err == nil {
				var resp bordersResponse
				if derr := json.Unmarshal(body, &resp); derr != nil {
					lastErr = fmt.Errorf("%s: decode %d bytes: %w", host, len(body), derr)
					continue
				}
				if len(resp.Elements) == 0 {
					lastErr = fmt.Errorf("%s: zero elements — the query or the tag has changed shape", host)
					continue
				}
				out, merr := json.Marshal(resp.Elements)
				if merr != nil {
					return nil, merr
				}
				return out, nil
			}
			lastErr = err
		}
	}
	return nil, fmt.Errorf("all overpass hosts failed after retries: %w", lastErr)
}

func bordersPost(ctx context.Context, client *http.Client, host string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Measured directly against overpass-api.de: curl's default UA gets a
	// 406 from Apache before Overpass ever sees the query. A contact
	// address is also what OSM's own fair-use guidance asks heavy users to
	// publish.
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", host, resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: read body after %d bytes: %w", host, len(b), err)
	}
	return b, nil
}

// bordersDisused drops a crossing OSM itself marks as no longer active —
// the `disused:`/`abandoned:` namespace prefixes a tag rather than
// replacing it, so a plain "border_control" check would still count these.
func bordersDisused(tags map[string]string) bool {
	for k := range tags {
		if strings.HasPrefix(k, "disused:barrier") || strings.HasPrefix(k, "abandoned:barrier") {
			return true
		}
	}
	return false
}

func bordersName(tags map[string]string) string {
	if n := strings.TrimSpace(tags["name:en"]); n != "" {
		return n
	}
	return strings.TrimSpace(tags["name"])
}

func bordersCountry(tags map[string]string) string {
	if c := tags["addr:country"]; c != "" {
		return c
	}
	return tags["country"]
}

// bordersAccessBand is the categoryProp: whether the crossing is staffed
// around the clock, restricted to particular travellers, or ordinary.
func bordersAccessBand(tags map[string]string) string {
	if strings.TrimSpace(tags["opening_hours"]) == "24/7" {
		return "24h"
	}
	switch strings.ToLower(strings.TrimSpace(tags["access"])) {
	case "private", "no", "permit", "military", "customers":
		return "restricted"
	}
	return "open"
}
