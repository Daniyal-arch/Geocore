package feed

import (
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Gauges — values with no place.
//
// A stock index, an oil price, the odds on a question: real intelligence
// inputs, and none of them is anywhere. The rule for this repo is that a
// coordinate is never invented, so these do not become points. They become
// GAUGES: a value, a unit, the change since the last period, and a series —
// published through the same Elementer path satellites use to ship a model
// instead of positions, and drawn by the client as a strip under the Economy
// heading rather than as marks on the globe.
//
// A gauge source's Fetch returns no points at all. Its work happens in
// FetchGauges, and Elements() is what the poller publishes.
type Gauge struct {
	ID    string  `json:"id"`
	Label string  `json:"label"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit,omitempty"`
	// Percent change against the previous period in the series, when there
	// is one. Absent for a gauge that has no history yet.
	Change *float64 `json:"change_pct,omitempty"`
	// Period -> value, same contract as a point's series.
	Series map[string]float64 `json:"series,omitempty"`
	Note   string             `json:"note,omitempty"`
	Link   string             `json:"link,omitempty"`
	At     time.Time          `json:"time"`
}

// gaugeSet is the piece every gauge source embeds: it holds the last good
// set and serialises it for Elements().
type gaugeSet struct {
	mu     sync.RWMutex
	gauges []Gauge
	raw    json.RawMessage
}

func (g *gaugeSet) publish(gs []Gauge) {
	sort.Slice(gs, func(i, j int) bool { return gs[i].ID < gs[j].ID })
	b, err := json.Marshal(gs)
	if err != nil {
		return
	}
	g.mu.Lock()
	g.gauges, g.raw = gs, b
	g.mu.Unlock()
}

func (g *gaugeSet) Elements() json.RawMessage {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.raw
}

// changePct is the last value against the one before it, from a period-keyed
// series, or nil when the series is too short to say.
func changePct(series map[string]float64) *float64 {
	if len(series) < 2 {
		return nil
	}
	keys := make([]string, 0, len(series))
	for k := range series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	prev, last := series[keys[len(keys)-2]], series[keys[len(keys)-1]]
	if prev == 0 {
		return nil
	}
	c := (last - prev) / prev * 100
	c = float64(int(c*100+0.5)) / 100
	return &c
}
