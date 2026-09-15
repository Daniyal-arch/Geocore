package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Space-Track re-entries — what is falling out of orbit, where, and when.
//
// The 18th Space Defense Squadron publishes Tracking and Impact Prediction
// messages for objects about to re-enter: a predicted decay time, a window
// around it, and the latitude and longitude of the predicted impact point.
// The satellites layer shows what is up; this is the short list of what is
// coming down — a rocket body, a dead payload, a piece of debris — refined
// message by message as the decay approaches. Space-Track is the authority;
// everything else republishes it.
//
// HOW ACCESS WORKS. No API key: the account's username and password are
// POSTed once for a session cookie, and the queries follow. Their limits are
// thirty requests a minute and three hundred an hour, enforced; a poll here is
// three requests every half hour. Their user agreement forbids redistributing
// bulk catalogue data, and this layer does not — it carries the two dozen
// objects currently predicted to re-enter, enriched with their names.
//
// WHAT THE MARK MEANS. A predicted impact point is the centre of a ground
// track hundreds of kilometres long; the window is minutes to hours either
// side. The point says so, and the tooltip carries the window. It is where to
// look, not where it will land.
const (
	spaceTrackLogin = "https://www.space-track.org/ajaxauth/login"
	spaceTrackTIP   = "https://www.space-track.org/basicspacedata/query/class/tip/MSG_EPOCH/%3Enow-7/orderby/MSG_EPOCH%20desc/format/json"
	spaceTrackCat   = "https://www.space-track.org/basicspacedata/query/class/satcat/NORAD_CAT_ID/%s/format/json"
)

type SpaceTrack struct {
	client   *http.Client
	user     string
	pass     string
	mu       sync.Mutex
	loggedIn time.Time
}

// NewSpaceTrack returns nil without credentials; see NewRadar for the
// interface-typed return.
func NewSpaceTrack(user, pass string) Source {
	if user == "" || pass == "" {
		return nil
	}
	jar, _ := cookiejar.New(nil)
	return &SpaceTrack{
		client: &http.Client{Timeout: 90 * time.Second, Transport: feedTransport, Jar: jar},
		user:   user, pass: pass,
	}
}

func (s *SpaceTrack) Name() string { return "reentries" }

// Predictions refine a few times a day per object. Half an hour is prompt
// and stays far inside their hourly limit.
func (s *SpaceTrack) Interval() time.Duration { return 30 * time.Minute }
func (s *SpaceTrack) Timeout() time.Duration  { return 4 * time.Minute }

// tipMsg is one prediction. Every field is a STRING, numbers included; that is
// how Space-Track serialises JSON.
type tipMsg struct {
	NoradID      string `json:"NORAD_CAT_ID"`
	MsgEpoch     string `json:"MSG_EPOCH"`
	DecayEpoch   string `json:"DECAY_EPOCH"`
	Window       string `json:"WINDOW"` // minutes, either side
	Lat          string `json:"LAT"`
	Lon          string `json:"LON"`
	Incl         string `json:"INCL"`
	HighInterest string `json:"HIGH_INTEREST"`
	NextReport   string `json:"NEXT_REPORT"`
}

type satcatRow struct {
	NoradID string `json:"NORAD_CAT_ID"`
	Name    string `json:"OBJECT_NAME"`
	Type    string `json:"OBJECT_TYPE"`
	Country string `json:"COUNTRY"`
	Launch  string `json:"LAUNCH"`
	RCS     string `json:"RCS_SIZE"`
}

func (s *SpaceTrack) Fetch(ctx context.Context) ([]Point, error) {
	if err := s.login(ctx); err != nil {
		return nil, fmt.Errorf("reentries: %w", err)
	}

	var msgs []tipMsg
	if err := s.getJSON(ctx, spaceTrackTIP, &msgs); err != nil {
		return nil, fmt.Errorf("reentries: tip: %w", err)
	}

	// The LATEST message per object is the prediction; earlier ones are its
	// history. The query is newest-first, so first seen wins.
	latest := map[string]tipMsg{}
	order := []string{}
	for _, m := range msgs {
		if _, seen := latest[m.NoradID]; seen || m.NoradID == "" {
			continue
		}
		latest[m.NoradID] = m
		order = append(order, m.NoradID)
	}
	if len(order) == 0 {
		return []Point{}, nil // a quiet week is possible
	}
	sort.Strings(order)

	// Names, types and owners from the catalogue, one request for all.
	cat := map[string]satcatRow{}
	var rows []satcatRow
	if err := s.getJSON(ctx, fmt.Sprintf(spaceTrackCat, strings.Join(order, ",")), &rows); err != nil {
		slog.Warn("reentries: satcat lookup failed, marks unnamed", "err", err)
	}
	for _, r := range rows {
		cat[r.NoradID] = r
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(order))
	for _, id := range order {
		m := latest[id]
		lat, e1 := strconv.ParseFloat(m.Lat, 64)
		lon, e2 := strconv.ParseFloat(m.Lon, 64)
		if e1 != nil || e2 != nil {
			continue
		}
		// LONGITUDE IS 0..360 in TIP messages. 324.4 is 35.6°W, and read
		// literally it put a re-entry over the Indian Ocean instead of the
		// South Atlantic.
		if lon > 180 {
			lon -= 360
		}
		decay := stTime(m.DecayEpoch)
		// Already down for more than a day: history, not a prediction.
		if !decay.IsZero() && now.Sub(decay) > 24*time.Hour {
			continue
		}
		window, _ := strconv.Atoi(m.Window)

		c := cat[id]
		name := c.Name
		if name == "" {
			name = "Object " + id
		}
		status := "predicted"
		if !decay.IsZero() && decay.Before(now) {
			status = "re-entered"
		}
		label := fmt.Sprintf("%s — re-entry %s", name, status)
		if status == "predicted" && !decay.IsZero() {
			label = fmt.Sprintf("%s — re-entry in %s", name, humanDuration(decay.Sub(now)))
		}

		props := map[string]any{
			"norad_id":      id,
			"status":        status,
			"object_type":   strings.ToLower(c.Type),
			"window_min":    window,
			"high_interest": m.HighInterest == "Y",
			"message_time":  stTime(m.MsgEpoch).Format(time.RFC3339),
			// The centre of a ground track hundreds of kilometres long, with
			// the window either side. Where to look, not where it will land.
			"precision": fmt.Sprintf("predicted impact point ±%d min", window),
		}
		if !decay.IsZero() {
			props["decay_time"] = decay.Format(time.RFC3339)
		}
		if c.Country != "" {
			props["owner"] = c.Country
		}
		if c.Launch != "" {
			props["launched"] = c.Launch
		}
		if c.RCS != "" {
			props["size"] = strings.ToLower(c.RCS)
		}
		if i, err := strconv.ParseFloat(m.Incl, 64); err == nil {
			props["inclination"] = i
		}
		points = append(points, Point{
			ID:    "tip-" + id,
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Time:  decay,
			Props: props,
		})
	}
	return points, nil
}

// login posts the credentials for a session cookie, at most once an hour.
func (s *SpaceTrack) login(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.loggedIn) < time.Hour {
		return nil
	}
	form := url.Values{"identity": {s.user}, "password": {s.pass}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spaceTrackLogin, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return Redact(err, s.pass)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login: status %d", resp.StatusCode)
	}
	s.loggedIn = time.Now()
	return nil
}

func (s *SpaceTrack) getJSON(ctx context.Context, u string, v any) error {
	b, err := getBody(ctx, s.client, u, nil)
	if err != nil {
		return err
	}
	// An expired session answers 200 with an HTML login page, not a 401.
	if len(b) > 0 && b[0] == '<' {
		s.mu.Lock()
		s.loggedIn = time.Time{}
		s.mu.Unlock()
		return fmt.Errorf("session expired")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	return nil
}

// stTime parses Space-Track's "2026-09-15 23:05:00", which is UTC without
// saying so.
func stTime(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.0f h", d.Hours())
	}
	return fmt.Sprintf("%.0f days", d.Hours()/24)
}
