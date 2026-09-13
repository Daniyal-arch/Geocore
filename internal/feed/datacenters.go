package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// PeeringDB — where the internet is physically kept.
//
// WHY PeeringDB AND NOT A "DATACENTER LIST"
// The registry asked for datacenters and cited sources ranging from 2,000 to
// 4,351 entries, which is the tell: those lists are marketing directories that
// disagree with each other because nobody has to keep them true.
//
// PeeringDB is different because it is OPERATIONALLY LOAD-BEARING. Network
// engineers maintain it to arrange peering — if a facility's record is wrong,
// their interconnection does not happen. It carries `net_count` and `ix_count`
// per facility, so a building is not just a dot but a measure of how much of the
// internet actually terminates there.
//
// That pairs directly with the submarine cable layer: cables come ashore at
// landing points, and the traffic then goes to these buildings.
//
// Free, no authentication for reads. Verified: 5,861 facilities, 5,256 with
// coordinates, 21 s for the whole file.
const peeringDBURL = "https://www.peeringdb.com/api/fac?depth=0"

type Datacenters struct {
	client *http.Client
}

func NewDatacenters() *Datacenters {
	return &Datacenters{client: NewClient(120 * time.Second)}
}

func (d *Datacenters) Name() string { return "datacenters" }

// Buildings. They do not move, and new ones are registered weekly at most.
func (d *Datacenters) Interval() time.Duration { return 24 * time.Hour }

func (d *Datacenters) Timeout() time.Duration { return 180 * time.Second }

// The whole facility list, cached across restarts.
//
// PeeringDB answers a client that pulls this file repeatedly with 429, and it is
// right to. The list changes when somebody opens a datacenter, so the copy on
// disk is as true as the copy on the wire for hours at a time.
//
// The TTL sits just under the 24-hour poll interval: a scheduled poll always
// refreshes, a restart five minutes later never does.
const (
	dcCacheFile = "peeringdb-fac.json"
	dcCacheTTL  = 20 * time.Hour
)

type peeringDBResponse struct {
	Data []struct {
		ID      int    `json:"id"`
		Name    string `json:"name"`
		Org     string `json:"org_name"`
		City    string `json:"city"`
		Country string `json:"country"`
		// Nullable: about 600 of 5,861 facilities have never been geocoded.
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
		NetCount  int      `json:"net_count"`
		IXCount   int      `json:"ix_count"`
		Website   string   `json:"website"`
		Status    string   `json:"status"`
	} `json:"data"`
}

func (d *Datacenters) Fetch(ctx context.Context) ([]Point, error) {
	body, err := cachedBody("datacenters", dcCacheFile, dcCacheTTL, func() ([]byte, error) {
		return getBody(ctx, d.client, peeringDBURL)
	})
	if err != nil {
		return nil, fmt.Errorf("datacenters: %w", err)
	}

	var out peeringDBResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("datacenters: decode %d bytes: %w", len(body), err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.Data))

	for _, f := range out.Data {
		// Coordinates are POINTERS because they are genuinely nullable. Decoded
		// as plain float64 they would silently become 0,0 and put six hundred
		// datacenters in the Gulf of Guinea.
		if f.Latitude == nil || f.Longitude == nil {
			continue
		}
		// "ok" excludes pending and deleted records, which the API still returns.
		if f.Status != "ok" {
			continue
		}

		props := map[string]any{
			// The two numbers that make this more than a dot: how many networks
			// and how many exchanges are present in the building.
			"networks":  f.NetCount,
			"exchanges": f.IXCount,
		}
		if f.Org != "" {
			props["operator"] = f.Org
		}
		if f.City != "" {
			props["city"] = f.City
		}
		if f.Country != "" {
			props["country"] = f.Country
		}
		if f.Website != "" {
			props["website"] = f.Website
		}

		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = strings.TrimSpace(f.Org)
		}
		if name == "" {
			name = "Datacenter"
		}

		points = append(points, Point{
			ID:    fmt.Sprintf("pdb-%d", f.ID),
			Lat:   *f.Latitude,
			Lon:   *f.Longitude,
			Label: name,
			Time:  now,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("datacenters: no geocoded facilities in %d records", len(out.Data))
	}
	return points, nil
}
