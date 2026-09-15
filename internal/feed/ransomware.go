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

// ransomware.live — who was hit this week, by country, and by whom.
//
// Ransomware groups post their victims on leak sites; ransomware.live watches
// the sites and publishes each claim with the group, the victim's country and
// sector, and when it appeared. It is the one cyber layer that names the
// target rather than the attacker's infrastructure — a hospital in France, a
// manufacturer in Japan — and a week of it is a map of where the pressure is.
//
// Country-level by nature: the victim is an organisation, not a place. The
// mark goes on the country and says so, and carries the groups, sectors and
// the latest names.
//
// The PRO tier is free with registration and sends the key as X-API-KEY. The
// public v2 API is documented and answers every path with the site's 404 page.
const ransomwareURL = "https://api-pro.ransomware.live/victims/recent?limit=200"

type Ransomware struct {
	client *http.Client
	key    string
	geo    *geocoder
}

func NewRansomware(key string) Source {
	if key == "" {
		return nil
	}
	return &Ransomware{
		client: NewClient(45 * time.Second),
		key:    key,
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (r *Ransomware) Name() string { return "ransomware" }

func (r *Ransomware) Interval() time.Duration { return 30 * time.Minute }
func (r *Ransomware) Timeout() time.Duration  { return 3 * time.Minute }

type rlVictim struct {
	Victim     string `json:"victim"`
	Group      string `json:"group"`
	Country    string `json:"country"`
	Sector     string `json:"activity"`
	Discovered string `json:"discovered"`
	Attack     string `json:"attackdate"`
	Post       string `json:"post_url"`
	Permalink  string `json:"permalink"`
}

func (r *Ransomware) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, r.client, ransomwareURL, map[string]string{"X-API-KEY": r.key})
	if err != nil {
		return nil, fmt.Errorf("ransomware: %w", Redact(err, r.key))
	}
	var out struct {
		Victims []rlVictim `json:"victims"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("ransomware: decode %d bytes: %w", len(b), err)
	}

	type country struct {
		victims []rlVictim
		groups  map[string]int
		sectors map[string]int
		latest  time.Time
	}
	byCC := map[string]*country{}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, v := range out.Victims {
		cc := strings.ToUpper(strings.TrimSpace(v.Country))
		if cc == "" {
			continue // a claim with no country has nowhere to go
		}
		at, _ := time.Parse(time.RFC3339Nano, v.Discovered)
		if at.IsZero() || at.Before(cutoff) {
			continue
		}
		c := byCC[cc]
		if c == nil {
			c = &country{groups: map[string]int{}, sectors: map[string]int{}}
			byCC[cc] = c
		}
		c.victims = append(c.victims, v)
		c.groups[v.Group]++
		if s := v.Sector; s != "" && s != "Not Found" {
			c.sectors[s]++
		}
		if at.After(c.latest) {
			c.latest = at.UTC()
		}
	}

	ccs := make([]string, 0, len(byCC))
	for cc := range byCC {
		ccs = append(ccs, cc)
	}
	sort.Strings(ccs)

	points := make([]Point, 0, len(ccs))
	for _, cc := range ccs {
		c := byCC[cc]
		id := "country:" + cc
		loc, ok := r.geo.lookup(id)
		if !ok {
			loc, ok = r.geo.resolve(ctx, id, countryNameOf(cc), strings.ToLower(cc))
		}
		if !ok {
			slog.Warn("ransomware: country could not be placed", "cc", cc)
			continue
		}
		sort.Slice(c.victims, func(i, j int) bool { return c.victims[i].Discovered > c.victims[j].Discovered })
		names := make([]string, 0, 3)
		for _, v := range c.victims {
			if len(names) == 3 {
				break
			}
			if v.Victim != "" {
				names = append(names, v.Victim+" ("+v.Group+")")
			}
		}
		name := countryNameOf(cc)
		points = append(points, Point{
			ID:    "rw-" + cc,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %d ransomware victim%s this week", name, len(c.victims), plural1(len(c.victims))),
			Time:  c.latest,
			Props: map[string]any{
				"victims_7d": len(c.victims),
				"groups":     topKeys(c.groups, 4),
				"sectors":    topKeys(c.sectors, 3),
				"latest":     strings.Join(names, "; "),
				"country":    name,
				"precision":  "country",
			},
		})
	}
	r.geo.save()
	return points, nil
}

func plural1(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
