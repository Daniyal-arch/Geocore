package feed

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// IODA — Internet Outage Detection and Analysis, Georgia Tech.
//
// WHY A THIRD OUTAGE WITNESS
// Cloudflare Radar (radar.go) sees outages from its own traffic; OONI
// (censorship.go) sees them from volunteers' probes. IODA is the independent
// academic view: it watches three things nobody else on the map watches —
// the BGP routing table (are this place's prefixes still announced?), active
// pings of every /24 (do its addresses still answer?), and a network
// telescope (is unsolicited background traffic from it still arriving?) —
// and raises an alert when a signal drops below its recent median. Three
// witnesses that disagree is information; three that agree is a fact.
//
// AND IT REPORTS PER REGION. Radar and OONI know countries. IODA knows
// sub-national units — Sakarya, Kano, Pará — so a provincial shutdown or a
// storm that took out one state's grid shows as a mark on that state, not a
// vague one on the capital.
//
// Two endpoints feed one layer, each asked twice (country, region):
//
//   - outages/alerts: every level TRANSITION in the window. Not a list of
//     outages — a stream of "critical"/"warning" and "normal" events per
//     (entity, datasource). An entity is currently out when the LATEST
//     alert for any of its datasources is not "normal".
//   - outages/summary: per-entity aggregated outage scores for the window,
//     which the alerts do not carry. Joined by entity code.
//
// Keyless, free. Docs: https://api.ioda.inetintel.cc.gatech.edu/v2/
//
// TRAPS, IN ORDER OF HOW MUCH TIME EACH ONE COST
//
//   - `from` and `until` are REQUIRED and must be ABSOLUTE UNIX SECONDS. A
//     relative value ("-1d"), or omitting them, does not error — the request
//     HANGS until the client gives up.
//   - THE DEFAULT `limit` IS 500 AND THE STREAM IS ASCENDING BY TIME. Region
//     alerts run 400-600 a day, so the default silently drops the NEWEST
//     alerts — the very ones that decide whether an outage is still on. An
//     entity that recovered an hour ago stayed "critical" until the limit
//     was raised. Always pass it.
//   - The datasource names are not the ones in the docs. The telescope is
//     "merit-nt" (it moved from UCSD to Merit), and there is a fourth,
//     "gtr" (Google Transparency Report), at country level only.
//   - The first region request of the day can take over a minute server-side
//     (subsequent ones answer in 3 s from their cache). The client budget is
//     sized for the slow case; the poller's default 30 s would cancel it.
//   - THE SERVER HANGS ON A TLS 1.3 CLIENT HELLO. Every Go request died with
//     "TLS handshake timeout" while curl answered in a second — because
//     Windows curl speaks TLS 1.2, and Go 1.27 opens with 1.3. Something in
//     front of the API (the handshake never completes; it is not refused)
//     drops 1.3 hellos on the floor. Disabling the post-quantum key share
//     did not help; capping at 1.2 did, instantly. Hence the private
//     transport below — the shared one must not be pinned for everyone.
const iodaBase = "https://api.ioda.inetintel.cc.gatech.edu/v2/outages/"

// The dashboard's per-entity page; the same path shape for both kinds.
const iodaDashboard = "https://ioda.inetintel.cc.gatech.edu/"

const (
	// A day of transitions is enough to know what is out NOW; an outage that
	// began earlier still has its "critical" alert inside the window unless
	// it also cleared, in which case it is not current.
	iodaWindow   = 24 * time.Hour
	iodaCacheTTL = 8 * time.Minute
	// Well above the busiest day seen (544 region alerts); see the trap.
	iodaLimit = "5000"
)

type IODA struct {
	client *http.Client
	geo    *geocoder
}

func NewIODA() *IODA {
	// The shared transport's dial, handshake and pool settings, with one
	// change for this host only — see the TLS trap above.
	tr := feedTransport.Clone()
	tr.TLSClientConfig = &tls.Config{MaxVersion: tls.VersionTLS12}
	return &IODA{
		// The region alerts call has been measured at 60+ s cold.
		client: &http.Client{Timeout: 150 * time.Second, Transport: tr},
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (o *IODA) Name() string { return "ioda_outages" }

// IODA's detectors run on 5-10 minute bins; ten is as fresh as it gets.
func (o *IODA) Interval() time.Duration { return 10 * time.Minute }

// Four upstream calls, one of which can be slow, plus a Nominatim second per
// region the shared table has not met yet — a cold first poll geocodes
// thirty or forty of them.
func (o *IODA) Timeout() time.Duration { return 5 * time.Minute }

type iodaEntity struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Attrs struct {
		FQID        string `json:"fqid"`
		CountryCode string `json:"country_code"` // regions only
		CountryName string `json:"country_name"` // regions only
	} `json:"attrs"`
}

type iodaAlert struct {
	Datasource   string     `json:"datasource"`
	Entity       iodaEntity `json:"entity"`
	Time         int64      `json:"time"`
	Level        string     `json:"level"` // critical, warning, normal
	Condition    string     `json:"condition"`
	Value        float64    `json:"value"`
	HistoryValue float64    `json:"historyValue"`
	Method       string     `json:"method"`
}

type iodaSummary struct {
	Scores   map[string]float64 `json:"scores"` // "overall", "bgp.median", ...
	EventCnt int                `json:"event_cnt"`
	Entity   iodaEntity         `json:"entity"`
}

// iodaResponse is the envelope every v2 endpoint uses.
type iodaResponse[T any] struct {
	Type  string `json:"type"`
	Error any    `json:"error"`
	Data  []T    `json:"data"`
}

// outage is one entity's current state, reduced from its alert stream.
type iodaOutage struct {
	entity  iodaEntity
	started time.Time
	level   string
	// The datasource whose alert started this outage, and every one that is
	// currently alerting. Two or three agreeing is a stronger claim than one.
	datasource  string
	datasources []string
	condition   string
	value       float64
	history     float64
	latest      time.Time
}

func (o *IODA) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()
	from := now.Add(-iodaWindow)

	var outages []iodaOutage
	scores := map[string]iodaSummary{} // keyed by "<type>/<code>"
	fetched := 0
	for _, et := range []string{"country", "region"} {
		alerts, err := o.alerts(ctx, et, from, now)
		if err != nil {
			// One level down is a thinner layer, not a dead one.
			slog.Warn("ioda: alerts unavailable", "entity_type", et, "err", err)
			continue
		}
		fetched++
		outages = append(outages, iodaReduce(alerts)...)

		summ, err := o.summary(ctx, et, from, now)
		if err != nil {
			slog.Warn("ioda: summary unavailable, marks will carry no score", "entity_type", et, "err", err)
			continue
		}
		for _, s := range summ {
			scores[s.Entity.Type+"/"+s.Entity.Code] = s
		}
	}
	if fetched == 0 {
		return nil, fmt.Errorf("ioda: neither country nor region alerts could be fetched")
	}

	// Deterministic order: countries first, then regions, each by code.
	sort.Slice(outages, func(i, j int) bool {
		a, b := outages[i].entity, outages[j].entity
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return a.Code < b.Code
	})

	points := make([]Point, 0, len(outages))
	placedC, placedR, missed := 0, 0, 0
	for _, out := range outages {
		e := out.entity
		var (
			loc       geoLoc
			ok        bool
			precision string
			country   string
			cc        string
			label     string
		)
		switch e.Type {
		case "country":
			country, cc = e.Name, e.Code
			// THE SHARED COUNTRY KEY. Other country-level feeds use the same
			// convention, so Syria placed once is placed for all of them,
			// and the geocoder's country-only rule stops "Georgia" landing
			// in Atlanta. The code restricts the search as well.
			id := "country-name:" + strings.ToLower(e.Name)
			if loc, ok = o.geo.lookup(id); !ok {
				loc, ok = o.geo.resolve(ctx, id, e.Name, strings.ToLower(cc))
			}
			precision = "country"
			label = e.Name
		case "region":
			country, cc = e.Attrs.CountryName, e.Attrs.CountryCode
			// IODA's geolocation has a catch-all bucket per country for
			// addresses it cannot place, named literally "Unknown Region in
			// <country>". It alerts like any other region and is nowhere;
			// asked for, the gazetteer records a miss and asks again weekly.
			if strings.HasPrefix(e.Name, "Unknown Region") {
				continue
			}
			// A DISTINCT PREFIX. "country-name:" keys demand a country; a
			// region must be allowed to resolve to a state, province or
			// district, so it gets its own namespace, keyed by IODA's stable
			// numeric code rather than a name that may not be unique.
			// The search is restricted to the country and the query names
			// it too, which is what lifts the right "Camden" to the top.
			id := "ioda-region:" + e.Code
			name := e.Name
			if country != "" {
				name = e.Name + ", " + country
			}
			if loc, ok = o.geo.lookup(id); !ok {
				loc, ok = o.geo.resolve(ctx, id, name, strings.ToLower(cc))
			}
			precision = "region"
			if loc.Approx {
				// The geocoder found only the parent place named inside the
				// region's name — coarser than the region itself.
				precision = "region (approximate)"
			}
			label = name
		default:
			continue
		}
		if !ok {
			missed++
			slog.Warn("ioda: entity could not be placed", "type", e.Type, "code", e.Code, "name", e.Name)
			continue
		}
		if e.Type == "country" {
			placedC++
		} else {
			placedR++
		}

		props := map[string]any{
			"entity_type":  e.Type,
			"entity":       e.Name,
			"country":      country,
			"country_code": cc,
			"level":        out.level,
			"datasource":   out.datasource,
			"datasources":  out.datasources,
			"started":      out.started.Format(time.RFC3339),
			"last_alert":   out.latest.Format(time.RFC3339),
			"condition":    out.condition,
			"value":        out.value,
			"history":      out.history,
			"link":         iodaLink(e, from, now),
			"precision":    precision,
		}
		if s, ok := scores[e.Type+"/"+e.Code]; ok {
			props["score"] = float64(int(s.Scores["overall"] + 0.5))
			props["events_24h"] = s.EventCnt
		}

		points = append(points, Point{
			ID:    "ioda-" + e.Type + "-" + e.Code,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %s internet outage (%s)", label, out.level, strings.Join(out.datasources, ", ")),
			Time:  out.started,
			Props: props,
		})
	}
	o.geo.save()

	slog.Info("ioda: current outages", "countries", placedC, "regions", placedR, "unplaced", missed)
	if len(points) == 0 {
		// A quiet day is a real answer; say what arrived so it can be told
		// from a schema change.
		slog.Info("ioda: no current outages", "reduced", len(outages))
		return []Point{}, nil
	}
	return points, nil
}

// iodaReduce turns the alert stream into the set of entities currently out.
//
// Per (entity, datasource), alerts are walked in time order: a non-normal
// alert opens a run if none is open, "normal" closes it. A run still open at
// the end of the window is a current outage on that datasource. The
// entity's outage starts at its earliest open run and carries the worst
// level among them.
func iodaReduce(alerts []iodaAlert) []iodaOutage {
	sort.SliceStable(alerts, func(i, j int) bool { return alerts[i].Time < alerts[j].Time })

	type run struct {
		start  time.Time
		latest iodaAlert
	}
	open := map[string]*run{} // "<type>/<code>|<datasource>"
	for _, a := range alerts {
		key := a.Entity.Type + "/" + a.Entity.Code + "|" + a.Datasource
		if strings.EqualFold(a.Level, "normal") {
			delete(open, key)
			continue
		}
		t := time.Unix(a.Time, 0).UTC()
		if r, ok := open[key]; ok {
			r.latest = a
			continue
		}
		open[key] = &run{start: t, latest: a}
	}

	byEntity := map[string]*iodaOutage{}
	for key, r := range open {
		ek := key[:strings.IndexByte(key, '|')]
		a := r.latest
		t := time.Unix(a.Time, 0).UTC()
		out, ok := byEntity[ek]
		if !ok {
			out = &iodaOutage{entity: a.Entity, started: r.start, level: a.Level,
				datasource: a.Datasource, condition: a.Condition,
				value: a.Value, history: a.HistoryValue, latest: t}
			byEntity[ek] = out
		}
		out.datasources = append(out.datasources, a.Datasource)
		if r.start.Before(out.started) {
			// The earliest-starting datasource is the one that saw it first.
			out.started, out.datasource = r.start, a.Datasource
			out.condition, out.value, out.history = a.Condition, a.Value, a.HistoryValue
		}
		if t.After(out.latest) {
			out.latest = t
		}
		if iodaLevelRank(a.Level) > iodaLevelRank(out.level) {
			out.level = a.Level
		}
	}

	outs := make([]iodaOutage, 0, len(byEntity))
	for _, out := range byEntity {
		sort.Strings(out.datasources)
		outs = append(outs, *out)
	}
	return outs
}

func iodaLevelRank(level string) int {
	switch strings.ToLower(level) {
	case "critical":
		return 2
	case "warning":
		return 1
	}
	return 0
}

func (o *IODA) alerts(ctx context.Context, entityType string, from, until time.Time) ([]iodaAlert, error) {
	var resp iodaResponse[iodaAlert]
	err := cachedJSON("ioda_outages", "ioda-alerts-"+entityType+".json", iodaCacheTTL, func() ([]byte, error) {
		return o.get(ctx, "alerts", entityType, from, until)
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("api: %v", resp.Error)
	}
	return resp.Data, nil
}

func (o *IODA) summary(ctx context.Context, entityType string, from, until time.Time) ([]iodaSummary, error) {
	var resp iodaResponse[iodaSummary]
	err := cachedJSON("ioda_outages", "ioda-summary-"+entityType+".json", iodaCacheTTL, func() ([]byte, error) {
		return o.get(ctx, "summary", entityType, from, until)
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("api: %v", resp.Error)
	}
	return resp.Data, nil
}

func (o *IODA) get(ctx context.Context, path, entityType string, from, until time.Time) ([]byte, error) {
	q := url.Values{}
	q.Set("from", strconv.FormatInt(from.Unix(), 10))
	q.Set("until", strconv.FormatInt(until.Unix(), 10))
	q.Set("entityType", entityType)
	q.Set("limit", iodaLimit)
	return getBody(ctx, o.client, iodaBase+path+"?"+q.Encode(), nil)
}

// iodaLink is the dashboard page for an entity, opened on the same window.
func iodaLink(e iodaEntity, from, until time.Time) string {
	return fmt.Sprintf("%s%s/%s?from=%d&until=%d", iodaDashboard, e.Type, url.PathEscape(e.Code), from.Unix(), until.Unix())
}
