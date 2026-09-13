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
// coordinates.
//
// THE WHOLE FILE IN ONE REQUEST IS REFUSED, and this is not a transient blip.
// Asking for /api/fac with no limit returns HTTP 429 to an unauthenticated
// client, reproducibly, for as long as an hour after the last one — while the
// same request with limit=1000 returns 200 and a full page in the same second.
// PeeringDB throttles the unbounded bulk read specifically, which is a fair
// thing to do to a client that wants their entire database.
//
// So it is paged. See fetchPages.
const peeringDBURL = "https://www.peeringdb.com/api/fac?depth=0"

const (
	// 1,000 is measured, not guessed: it answers 200 where unbounded answers
	// 429, and at roughly 1 KB per facility that is a ~960 KB page.
	dcPageSize = 1000

	// Between pages. Four back-to-back requests produced two responses that
	// were TRUNCATED MID-RECORD and still returned 200; spacing them out did
	// not. A second per page costs five seconds once a day.
	dcPageDelay = 1 * time.Second

	// A stop, in case the API ever stops honouring skip. The dataset is 5,861
	// facilities, so this is fifty pages of headroom and still terminates.
	dcMaxPages = 50
)

type Datacenters struct {
	client *http.Client
	hdr    map[string]string
}

// NewDatacenters builds the feed. The key is OPTIONAL and the feed works
// without it — unlike the other keyed sources in this repo, which return nil
// and remove their layer entirely.
//
// PeeringDB's own throttle message is where this came from: "Authenticate for
// less restrictions". Anonymous reads are quota'd tightly enough that a few
// full passes in an hour exhaust them; a free key lifts that. Losing the layer
// for want of a key nobody has yet would be the wrong trade, so it degrades to
// anonymous instead.
func NewDatacenters(apiKey string) *Datacenters {
	d := &Datacenters{client: NewClient(120 * time.Second)}
	if apiKey != "" {
		// Their scheme, from docs.peeringdb.com/howto/api_keys — "Api-Key", not
		// "Bearer".
		d.hdr = map[string]string{"Authorization": "Api-Key " + apiKey}
	}
	return d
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
	var out peeringDBResponse
	if err := cachedJSON("datacenters", dcCacheFile, dcCacheTTL, func() ([]byte, error) {
		return d.fetchPages(ctx)
	}, &out); err != nil {
		return nil, fmt.Errorf("datacenters: %w", err)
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

// fetchPages walks the facility list and returns it as one document.
//
// The pages are stitched back together as RAW JSON rather than re-marshalled
// through peeringDBResponse. Re-marshalling would quietly reduce the cached
// copy to the fields this file happens to model today, so adding a field later
// would read as an empty value until the cache expired — a bug that would look
// like PeeringDB dropping data.
func (d *Datacenters) fetchPages(ctx context.Context) ([]byte, error) {
	var all []json.RawMessage

	for page, skip := 0, 0; page < dcMaxPages; page++ {
		if page > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(dcPageDelay):
			}
		}

		url := fmt.Sprintf("%s&limit=%d&skip=%d", peeringDBURL, dcPageSize, skip)
		b, err := getBody(ctx, d.client, url, d.hdr)
		if err != nil {
			return nil, fmt.Errorf("page at %d: %w", skip, err)
		}

		// A TRUNCATED PAGE LANDS HERE, not in getBody: PeeringDB stops
		// mid-record and still calls it 200, so the read succeeds and only the
		// decode can tell. Reporting the offset and the byte count is what
		// separates "they cut us off" from "the schema changed".
		var one struct {
			Data []json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(b, &one); err != nil {
			return nil, fmt.Errorf("page at %d: decode %d bytes: %w", skip, len(b), err)
		}

		all = append(all, one.Data...)

		// SHORT PAGE MEANS LAST PAGE. Advancing by what actually arrived rather
		// than by dcPageSize is the guard against the classic pagination bug —
		// an offset that is set but never advances, so the same page is read
		// forever and the layer reports a round number of records.
		if len(one.Data) < dcPageSize {
			break
		}
		skip += len(one.Data)
	}

	if len(all) == 0 {
		return nil, fmt.Errorf("no facilities returned")
	}
	return json.Marshal(struct {
		Data []json.RawMessage `json:"data"`
	}{all})
}
