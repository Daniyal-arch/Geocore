package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Polymarket — what people with money at stake think will happen.
//
// A prediction market is a forecast with a price on it. The geopolitics tag
// carries the questions an analyst is actually asked — "Will the U.S. invade
// Iran before 2027?", "Bab el-Mandeb Strait effectively closed by…?" — and
// the price is a probability that moves the moment news does. It is not
// truth; it is the crowd's current estimate, which is a different and useful
// thing, and the strip labels it as odds.
//
// Keyless. The Gamma API lists events; each event holds several markets (date
// buckets, candidates). The most-traded market in each event is the one shown,
// with a week of its price from the CLOB history endpoint so the series shows
// where the odds came from.
const (
	polymarketEventsURL  = "https://gamma-api.polymarket.com/events?closed=false&limit=%d&order=volume24hr&ascending=false&tag_slug=%s"
	polymarketHistoryURL = "https://clob.polymarket.com/prices-history?market=%s&interval=1w&fidelity=1440"
	polymarketTag        = "geopolitics"
	polymarketLimit      = 12
)

type Polymarket struct {
	gaugeSet
	client *http.Client
}

func NewPolymarket() *Polymarket {
	return &Polymarket{client: NewClient(30 * time.Second)}
}

func (p *Polymarket) Name() string { return "prediction_markets" }

func (p *Polymarket) Interval() time.Duration { return 15 * time.Minute }
func (p *Polymarket) Timeout() time.Duration  { return 2 * time.Minute }

type pmEvent struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Slug    string `json:"slug"`
	EndDate string `json:"endDate"`
	Vol24   any    `json:"volume24hr"`
	Markets []struct {
		Question string `json:"question"`
		Group    string `json:"groupItemTitle"`
		EndDate  string `json:"endDate"`
		Vol24    any    `json:"volume24hr"`
		// JSON-encoded STRINGS holding JSON arrays: "[\"0.165\", \"0.835\"]".
		// Decoded twice on purpose; that is how Gamma serialises them.
		Outcomes      string `json:"outcomes"`
		OutcomePrices string `json:"outcomePrices"`
		TokenIDs      string `json:"clobTokenIds"`
	} `json:"markets"`
}

func (p *Polymarket) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, p.client, fmt.Sprintf(polymarketEventsURL, polymarketLimit, polymarketTag), nil)
	if err != nil {
		return nil, fmt.Errorf("polymarket: %w", err)
	}
	var events []pmEvent
	if err := json.Unmarshal(b, &events); err != nil {
		return nil, fmt.Errorf("polymarket: decode %d bytes: %w", len(b), err)
	}

	now := time.Now().UTC()
	gauges := make([]Gauge, 0, len(events))
	for _, ev := range events {
		if len(ev.Markets) == 0 {
			continue
		}
		// The most-traded market in the event is the one people are actually
		// pricing; the others are date buckets nobody is arguing about.
		best := 0
		for i := range ev.Markets {
			if anyFloat(ev.Markets[i].Vol24) > anyFloat(ev.Markets[best].Vol24) {
				best = i
			}
		}
		m := ev.Markets[best]

		var outcomes, prices []string
		_ = json.Unmarshal([]byte(m.Outcomes), &outcomes)
		_ = json.Unmarshal([]byte(m.OutcomePrices), &prices)
		if len(prices) == 0 {
			continue
		}
		yes, err := strconv.ParseFloat(prices[0], 64)
		if err != nil {
			continue
		}

		label := ev.Title
		if len(ev.Markets) > 1 && m.Group != "" {
			label = ev.Title + " — " + m.Group
		}
		if len(outcomes) > 0 && !strings.EqualFold(outcomes[0], "yes") {
			label += " (" + outcomes[0] + ")"
		}

		var series map[string]float64
		var tokens []string
		if json.Unmarshal([]byte(m.TokenIDs), &tokens) == nil && len(tokens) > 0 {
			if s, err := p.history(ctx, tokens[0]); err == nil {
				series = s
			} else {
				slog.Debug("polymarket: history unavailable", "event", ev.Slug, "err", err)
			}
		}

		note := ""
		if m.EndDate != "" {
			if t, err := time.Parse(time.RFC3339, m.EndDate); err == nil {
				note = "resolves " + t.Format("2 Jan 2006")
			}
		}
		if v := anyFloat(ev.Vol24); v > 0 {
			note = strings.TrimSpace(note + fmt.Sprintf(" · $%s traded today", humanCount(int64(v))))
		}

		gauges = append(gauges, Gauge{
			ID:     "pm-" + ev.ID,
			Label:  label,
			Value:  round2(yes * 100),
			Unit:   "% odds",
			Change: changePct(series),
			Series: series,
			Note:   note,
			Link:   "https://polymarket.com/event/" + ev.Slug,
			At:     now,
		})
	}
	if len(gauges) == 0 {
		return nil, fmt.Errorf("polymarket: no priced markets in %d events", len(events))
	}
	p.publish(gauges)
	return []Point{}, nil
}

// history returns a week of daily prices for one outcome token, as percent.
func (p *Polymarket) history(ctx context.Context, token string) (map[string]float64, error) {
	b, err := getBody(ctx, p.client, fmt.Sprintf(polymarketHistoryURL, url.QueryEscape(token)), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		History []struct {
			T int64   `json:"t"`
			P float64 `json:"p"`
		} `json:"history"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	series := make(map[string]float64, len(out.History))
	for _, h := range out.History {
		// Daily fidelity still returns two points for today; the later one
		// overwrites, which is the one we want.
		series[time.Unix(h.T, 0).UTC().Format("01-02")] = round2(h.P * 100)
	}
	return series, nil
}

// anyFloat reads a number Gamma may serialise as a number or a string.
func anyFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}
