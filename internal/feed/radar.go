package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Cloudflare Radar — internet outages and traffic anomalies, by country.
//
// WHY THIS IS A DECISION LAYER
// Cloudflare sees a share of all web traffic from every country, so when a
// government orders the network off for an exam, a submarine cable is cut, or
// a grid fails, the drop is visible within minutes and Radar publishes it —
// annotated with a cause. Paired with the cable and datacenter layers, this
// is the one that says something HAPPENED to the infrastructure the others
// only locate.
//
// Two endpoints feed one layer:
//
//   - Outage annotations: curated by Cloudflare, with a cause
//     (GOVERNMENT_DIRECTED, POWER_OUTAGE, CABLE_CUT, NATURAL_DISASTER...),
//     a scope (NATIONWIDE or REGIONAL), dates and a description.
//   - Traffic anomalies: detected automatically, near real time, by country
//     or by network, marked VERIFIED once a human has looked.
//
// Both are keyed by COUNTRY, not coordinates. The mark goes on the country
// and says so — precision "country" — the same rule Meteoalarm follows for
// regions. An outage annotation is a national- or regional-scale event; the
// centroid is where one mark for it belongs.
//
// Needs a token with the "Read Cloudflare Radar data" permission. Free.
const radarBase = "https://api.cloudflare.com/client/v4/radar/"

const (
	radarOutageWindow  = "30d"
	radarAnomalyWindow = "7d"
	// Countries whose traffic curve is fetched per poll. Each is one request;
	// the outage list rarely names more than a dozen countries at once.
	radarSeriesMax = 20
)

type Radar struct {
	client *http.Client
	token  string
	geo    *geocoder
}

// NewRadar returns nil without a token, and Registry.Add ignores a nil source.
// The return type is Source, not *Radar — a nil *Radar arrives at Add as a
// NON-nil interface holding a nil pointer and panics on the first call.
func NewRadar(token string) Source {
	if token == "" {
		return nil
	}
	return &Radar{
		client: NewClient(60 * time.Second),
		token:  token,
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (r *Radar) Name() string { return "internet_outages" }

// Radar's own anomaly detection runs on a few minutes' lag; fifteen is prompt
// for a layer that is read, not alarmed on.
func (r *Radar) Interval() time.Duration { return 15 * time.Minute }

func (r *Radar) Timeout() time.Duration { return 3 * time.Minute }

type radarOutage struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	StartDate   string   `json:"startDate"`
	EndDate     string   `json:"endDate"`
	Locations   []string `json:"locations"`
	LinkedURL   string   `json:"linkedUrl"`
	Details     []struct {
		Code string `json:"code"`
		Name string `json:"name"`
	} `json:"locationsDetails"`
	Outage struct {
		Cause string `json:"outageCause"`
		Type  string `json:"outageType"`
	} `json:"outage"`
}

type radarAnomaly struct {
	UUID      string `json:"uuid"`
	Type      string `json:"type"` // LOCATION or AS
	Status    string `json:"status"`
	StartDate string `json:"startDate"`
	EndDate   string `json:"endDate"`
	Location  *struct {
		Code string `json:"code"`
		Name string `json:"name"`
	} `json:"locationDetails"`
	ASN *struct {
		ASN      string `json:"asn"`
		Name     string `json:"name"`
		Location struct {
			Code string `json:"code"`
			Name string `json:"name"`
		} `json:"location"`
	} `json:"asnDetails"`
}

// event is either kind, flattened to what one country's mark needs.
type event struct {
	kind     string // outage cause, or "TRAFFIC_ANOMALY"
	scope    string // NATIONWIDE, REGIONAL, or the network name for an AS anomaly
	desc     string
	start    time.Time
	end      time.Time // zero while ongoing
	verified bool
	link     string
}

func (r *Radar) Fetch(ctx context.Context) ([]Point, error) {
	outages, err := r.outages(ctx)
	if err != nil {
		return nil, fmt.Errorf("radar: outages: %w", err)
	}
	anomalies, aerr := r.anomalies(ctx)
	if aerr != nil {
		// The curated list is the layer; anomalies enrich it. Degrade, and say so.
		slog.Warn("radar: anomalies unavailable, outages only", "err", aerr)
	}

	// Everything by country.
	byCC := map[string][]event{}
	names := map[string]string{}

	for _, o := range outages {
		ev := event{
			kind: o.Outage.Cause, scope: o.Outage.Type, desc: o.Description,
			start: radarTime(o.StartDate), end: radarTime(o.EndDate), link: o.LinkedURL,
			verified: true,
		}
		if ev.kind == "" {
			ev.kind = "OUTAGE"
		}
		for _, d := range o.Details {
			names[d.Code] = d.Name
		}
		for _, cc := range o.Locations {
			byCC[cc] = append(byCC[cc], ev)
		}
	}
	for _, a := range anomalies {
		cc, name, scope := "", "", "country-wide"
		switch {
		case a.Location != nil:
			cc, name = a.Location.Code, a.Location.Name
		case a.ASN != nil:
			cc, name = a.ASN.Location.Code, a.ASN.Location.Name
			scope = fmt.Sprintf("AS%s %s", a.ASN.ASN, a.ASN.Name)
		}
		if cc == "" {
			continue
		}
		names[cc] = name
		byCC[cc] = append(byCC[cc], event{
			kind: "TRAFFIC_ANOMALY", scope: scope,
			desc:  "Traffic drop detected by Cloudflare Radar",
			start: radarTime(a.StartDate), end: radarTime(a.EndDate),
			verified: strings.EqualFold(a.Status, "VERIFIED"),
		})
	}

	ccs := make([]string, 0, len(byCC))
	for cc := range byCC {
		ccs = append(ccs, cc)
	}
	sort.Strings(ccs)

	now := time.Now().UTC()
	points := make([]Point, 0, len(ccs))
	seriesFetched := 0

	for _, cc := range ccs {
		evs := byCC[cc]
		// Most recent first; the mark describes the latest thing.
		sort.Slice(evs, func(i, j int) bool { return evs[i].start.After(evs[j].start) })
		top := evs[0]

		name := names[cc]
		if name == "" {
			name = cc
		}
		loc, ok := r.geo.lookup("country:" + cc)
		if !ok {
			loc, ok = r.geo.resolve(ctx, "country:"+cc, name, strings.ToLower(cc))
		}
		if !ok {
			slog.Warn("radar: country could not be placed", "code", cc, "name", name)
			continue
		}

		ongoing, outagesN, anomaliesN, verifiedN := 0, 0, 0, 0
		for _, e := range evs {
			if e.end.IsZero() {
				ongoing++
			}
			if e.kind == "TRAFFIC_ANOMALY" {
				anomaliesN++
				if e.verified {
					verifiedN++
				}
			} else {
				outagesN++
			}
		}

		props := map[string]any{
			"cause":        top.kind,
			"scope":        top.scope,
			"description":  top.desc,
			"started":      top.start.Format(time.RFC3339),
			"country":      name,
			"country_code": cc,
			"events_30d":   len(evs),
			"outages":      outagesN,
			"anomalies":    anomaliesN,
			"ongoing":      ongoing,
			// Where the mark is: the country, because that is what Radar
			// knows. A REGIONAL outage is somewhere in this country.
			"precision": "country",
		}
		if !top.end.IsZero() {
			props["ended"] = top.end.Format(time.RFC3339)
		}
		if verifiedN > 0 {
			props["verified_anomalies"] = verifiedN
		}
		if top.link != "" {
			props["link"] = top.link
		}

		// THE TRAFFIC CURVE. Seven daily values relative to the week's peak,
		// so a shutdown reads as a dip you can see rather than a word.
		if seriesFetched < radarSeriesMax {
			seriesFetched++
			if series, err := r.traffic(ctx, cc); err == nil && len(series) > 0 {
				props["series"] = series
				props["series_unit"] = "traffic vs 7-day peak"
			} else if err != nil {
				// Not fatal for the mark, but never silent: a schema change
				// here looked like "no series" until it was logged.
				slog.Warn("radar: traffic series unavailable", "country", cc, "err", err)
			}
		}

		label := fmt.Sprintf("%s — %s", name, radarCauseName(top.kind))
		if len(evs) > 1 {
			label = fmt.Sprintf("%s — %s (%d events)", name, radarCauseName(top.kind), len(evs))
		}

		points = append(points, Point{
			ID:    "radar-" + cc,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: label,
			Time:  top.start,
			Props: props,
		})
	}
	r.geo.save()

	if len(points) == 0 {
		// A quiet month is possible and not an error; but distinguish it from
		// a parse failure by reporting what arrived.
		slog.Info("radar: no outages or anomalies in window", "outages", len(outages), "anomalies", len(anomalies))
		return []Point{}, nil
	}
	_ = now
	return points, nil
}

func (r *Radar) outages(ctx context.Context) ([]radarOutage, error) {
	q := url.Values{}
	q.Set("limit", "100")
	q.Set("dateRange", radarOutageWindow)
	q.Set("format", "json")
	var out struct {
		Result struct {
			Annotations []radarOutage `json:"annotations"`
		} `json:"result"`
	}
	if err := r.get(ctx, "annotations/outages", q, &out); err != nil {
		return nil, err
	}
	return out.Result.Annotations, nil
}

func (r *Radar) anomalies(ctx context.Context) ([]radarAnomaly, error) {
	q := url.Values{}
	q.Set("limit", "100")
	q.Set("dateRange", radarAnomalyWindow)
	q.Set("format", "json")
	var out struct {
		Result struct {
			Anomalies []radarAnomaly `json:"trafficAnomalies"`
		} `json:"result"`
	}
	if err := r.get(ctx, "traffic_anomalies", q, &out); err != nil {
		return nil, err
	}
	return out.Result.Anomalies, nil
}

// traffic returns a country's daily traffic for the last week, each day as a
// fraction of the week's peak (Radar's MIN0_MAX normalisation).
func (r *Radar) traffic(ctx context.Context, cc string) (map[string]float64, error) {
	q := url.Values{}
	q.Set("location", cc)
	q.Set("dateRange", "7d")
	q.Set("aggInterval", "1d")
	q.Set("format", "json")
	var out struct {
		Result struct {
			Serie struct {
				Timestamps []string `json:"timestamps"`
				// STRINGS. "0.870766", quoted — Radar serialises its series
				// values as JSON strings, and a []float64 fails to decode with
				// an error that was, at first, swallowed into "no series".
				// json.Number accepts a quoted numeric literal.
				Values []json.Number `json:"values"`
			} `json:"serie_0"`
		} `json:"result"`
	}
	if err := r.get(ctx, "netflows/timeseries", q, &out); err != nil {
		return nil, err
	}
	s := out.Result.Serie
	series := make(map[string]float64, len(s.Timestamps))
	for i, ts := range s.Timestamps {
		if i >= len(s.Values) || len(ts) < 10 {
			continue
		}
		v, err := s.Values[i].Float64()
		if err != nil {
			continue
		}
		// Two decimals: the number is a fraction of a peak, not a count.
		series[ts[:10]] = float64(int(v*100+0.5)) / 100
	}
	return series, nil
}

// get performs an authenticated Radar call and unwraps Cloudflare's envelope.
func (r *Radar) get(ctx context.Context, path string, q url.Values, v any) error {
	b, err := getBody(ctx, r.client, radarBase+path+"?"+q.Encode(),
		map[string]string{"Authorization": "Bearer " + r.token})
	if err != nil {
		return Redact(err, r.token)
	}
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if !env.Success {
		msg := "unspecified"
		if len(env.Errors) > 0 {
			msg = env.Errors[0].Message
		}
		return fmt.Errorf("api: %s", msg)
	}
	return json.Unmarshal(b, v)
}

func radarTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// radarCauseName turns GOVERNMENT_DIRECTED into "government-directed shutdown".
func radarCauseName(cause string) string {
	switch cause {
	case "GOVERNMENT_DIRECTED":
		return "government-directed shutdown"
	case "POWER_OUTAGE":
		return "power outage"
	case "CABLE_CUT":
		return "cable cut"
	case "NATURAL_DISASTER":
		return "natural disaster"
	case "NETWORK_PROBLEM":
		return "network problem"
	case "TRAFFIC_ANOMALY":
		return "traffic drop"
	}
	return strings.ToLower(strings.ReplaceAll(cause, "_", " "))
}
