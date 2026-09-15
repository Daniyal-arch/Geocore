package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Neptun — Ukraine's air-raid alert map, per district, live.
//
// The official siren network publishes which oblasts and raions are under an
// active alert and why: missile threat, attack drones, ballistic launch,
// artillery. Neptun mirrors it as one small JSON document that updates by the
// minute. A single-conflict feed, and worth carrying for exactly as long as
// the conflict runs — it is the most immediate "something is happening right
// now" signal on the map.
//
// Region names arrive in Ukrainian ("Бахмутський район") and carry no
// coordinates. OpenStreetMap holds native-language names, so the shared
// geocoder places them with countrycodes=ua; fifty-odd districts fit inside
// one poll's budget and the table is then permanent.
const neptunURL = "https://neptun.in.ua/api/v1/alerts"

type Neptun struct {
	client *http.Client
	geo    *geocoder
}

func NewNeptun() *Neptun {
	return &Neptun{
		client: NewClient(30 * time.Second),
		geo:    newGeocoder("neptun-regions.json"),
	}
}

func (n *Neptun) Name() string { return "ukraine_air_alerts" }

// Alerts change by the minute. Two is prompt without leaning on a volunteer
// service that answers in under two seconds.
func (n *Neptun) Interval() time.Duration { return 2 * time.Minute }

func (n *Neptun) Timeout() time.Duration { return 3 * time.Minute }

type neptunRegion struct {
	Key     string   `json:"key"`
	Name    string   `json:"name"`
	Oblast  string   `json:"oblast"`
	Since   string   `json:"since"`
	Level   string   `json:"level"`
	Reasons []string `json:"reasons"`
}

type neptunFeed struct {
	UpdatedAt string         `json:"updatedAt"`
	Oblasts   []neptunRegion `json:"oblasts"`
	Raions    []neptunRegion `json:"raions"`
}

func (n *Neptun) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, n.client, neptunURL, nil)
	if err != nil {
		return nil, fmt.Errorf("neptun: %w", err)
	}
	var feed neptunFeed
	if err := json.Unmarshal(b, &feed); err != nil {
		return nil, fmt.Errorf("neptun: decode %d bytes: %w", len(b), err)
	}

	type item struct {
		r     neptunRegion
		scope string // "oblast" or "raion"
	}
	items := make([]item, 0, len(feed.Oblasts)+len(feed.Raions))
	for _, r := range feed.Oblasts {
		items = append(items, item{r, "oblast"})
	}
	for _, r := range feed.Raions {
		items = append(items, item{r, "raion"})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].r.Key < items[j].r.Key })

	now := time.Now().UTC()
	points := make([]Point, 0, len(items))
	unplaced := 0

	for _, it := range items {
		r := it.r
		if r.Name == "" {
			continue
		}
		id := it.scope + ":" + r.Key
		loc, ok := n.geo.lookup(id)
		if !ok {
			loc, ok = n.geo.resolve(ctx, id, r.Name, "ua")
		}
		if !ok {
			unplaced++
			continue
		}

		since := neptunTime(r.Since)
		threat, reason := neptunThreat(r.Reasons)
		label := r.Name + " — " + threat
		props := map[string]any{
			"level":     r.Level,
			"threat":    threat,
			"scope":     it.scope,
			"oblast":    r.Oblast,
			"precision": it.scope,
		}
		if reason != "" {
			props["reason"] = reason
		}
		if !since.IsZero() {
			props["since"] = since.Format(time.RFC3339)
			props["minutes"] = int(now.Sub(since).Minutes())
		}

		points = append(points, Point{
			ID:    "ua-" + it.scope + "-" + r.Key,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: label,
			Time:  since,
			Props: props,
		})
	}
	n.geo.save()

	if unplaced > 0 {
		slog.Warn("neptun: regions without coordinates yet", "unplaced", unplaced, "placed", len(points))
	}
	if len(points) == 0 && len(items) > 0 {
		return nil, fmt.Errorf("neptun: %d regions alerted, none placeable yet", len(items))
	}
	return points, nil
}

func neptunTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// neptunThreat reads the reasons the sirens give and names the threat in
// English. The Ukrainian phrasing is kept verbatim in `reason`; the mapping
// only covers the standard categories the network uses.
func neptunThreat(reasons []string) (threat, reason string) {
	reason = strings.Join(reasons, "; ")
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "баліст"):
		return "ballistic missile threat", reason
	case strings.Contains(lower, "ракет"):
		return "missile threat", reason
	case strings.Contains(lower, "бпла") || strings.Contains(lower, "дрон") || strings.Contains(lower, "шахед"):
		return "attack drones", reason
	case strings.Contains(lower, "артил"):
		return "artillery shelling", reason
	case strings.Contains(lower, "авіа"):
		return "aviation threat", reason
	case strings.Contains(lower, "хіміч"):
		return "chemical threat", reason
	case reason == "":
		return "air-raid alert", ""
	}
	return "air-raid alert", reason
}
