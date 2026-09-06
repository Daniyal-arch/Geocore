package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// USGS elevated volcano alerts — which volcanoes are currently restless.
//
// The GVP catalogue says where every volcano is. This says which of them the US
// observatories have raised to ADVISORY, WATCH or WARNING right now, with the
// aviation colour code. Typically fewer than ten at a time, and they are the
// only volcanoes on the map that are actually news.
//
// THIS FEED HAS NO COORDINATES OF ITS OWN.
// The API returns a volcano name, an alert level and `vnum` — the Smithsonian
// volcano number — and nothing else. The position comes from joining vnum
// against the GVP catalogue index that volcanoes.go builds.
//
// That is only possible because both sides key on a published identifier. Name
// matching would fail on the first "Mt." or "Volcano" suffix mismatch, and fail
// silently, which is worse.
const volcanoAlertURL = "https://volcanoes.usgs.gov/hans-public/api/volcano/getElevatedVolcanoes"

type VolcanoAlerts struct {
	client *http.Client
}

func NewVolcanoAlerts() *VolcanoAlerts {
	// Sized for the worst case, not the normal one: the alert list itself is
	// 3 KB and answers in under three seconds, but if this feed is the first to
	// need the GVP index it also pays for a 2.4 MB catalogue fetch.
	return &VolcanoAlerts{client: NewClient(150 * time.Second)}
}

func (v *VolcanoAlerts) Name() string            { return "usgs_volcano_alerts" }
func (v *VolcanoAlerts) Interval() time.Duration { return 15 * time.Minute }

// Timeout covers the lazy catalogue load described in Fetch. The poller's 30 s
// default would kill the very first poll of the day, which is the one that
// usually has to build the index.
func (v *VolcanoAlerts) Timeout() time.Duration { return 180 * time.Second }

type volcanoAlert struct {
	VNum        string `json:"vnum"`
	Name        string `json:"volcano_name"`
	ColorCode   string `json:"color_code"`
	AlertLevel  string `json:"alert_level"`
	Observatory string `json:"obs_fullname"`
	SentUTC     string `json:"sent_utc"`
	SentUnix    int64  `json:"sent_unixtime"`
	NoticeURL   string `json:"notice_url"`
}

func (v *VolcanoAlerts) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, volcanoAlertURL, nil)
	if err != nil {
		return nil, fmt.Errorf("volcano alerts: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("volcano alerts: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("volcano alerts: status %d", resp.StatusCode)
	}

	var out []volcanoAlert
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("volcano alerts: decode: %w", err)
	}

	// Loads the catalogue itself if no other feed has yet. Alerts have no
	// coordinates of their own, and placing them at (0,0) — null island, in the
	// Gulf of Guinea — would look like real data and be worse than an error.
	index, err := ensureGVPIndex(ctx, v.client)
	if err != nil {
		return nil, fmt.Errorf("volcano alerts: cannot place %d alerts: %w", len(out), err)
	}

	points := make([]Point, 0, len(out))
	var unplaced int

	for _, a := range out {
		pos, ok := index[a.VNum]
		if !ok {
			// A US observatory volcano missing from the Holocene catalogue is
			// possible (submarine seamounts, recent reclassifications). Skip it
			// rather than guess a position.
			unplaced++
			continue
		}

		t := time.Now().UTC()
		if a.SentUnix > 0 {
			t = time.Unix(a.SentUnix, 0).UTC()
		}

		points = append(points, Point{
			ID:    "usgs-valert-" + a.VNum,
			Lat:   pos[0],
			Lon:   pos[1],
			Label: a.Name,
			Time:  t,
			Props: map[string]any{
				"alert_level": a.AlertLevel,
				"color_code":  a.ColorCode,
				"observatory": a.Observatory,
				"url":         a.NoticeURL,
			},
		})
	}

	if unplaced > 0 && len(points) == 0 {
		return nil, fmt.Errorf("volcano alerts: none of %d alerts matched the GVP catalogue", unplaced)
	}

	return points, nil
}
