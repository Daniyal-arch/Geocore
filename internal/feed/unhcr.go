package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// UNHCR — people displaced, by the country hosting them, year by year.
//
// Refugees, asylum seekers and the internally displaced, as UNHCR counts
// them, per country of asylum. Annual figures, so the layer is context rather
// than alarm: it tells you that Sudan's internally displaced tripled between
// 2022 and 2024, which is the number behind a great many of the other layers'
// events. Country-level by nature; the mark goes on the country and says so.
//
// Keyless. One request per year, five years, cached for a day.
const unhcrURL = "https://api.unhcr.org/population/v1/population/?coa_all=true&limit=1000&year=%d"

const (
	unhcrYears = 5
	// Below this a country is hosting people but is not a displacement
	// situation; drawing all 180 makes the layer a world map of dots.
	unhcrMinDisplaced = 50_000
)

type UNHCR struct {
	client *http.Client
	geo    *geocoder
}

func NewUNHCR() *UNHCR {
	return &UNHCR{
		client: NewClient(60 * time.Second),
		geo:    newGeocoder("radar-countries.json"),
	}
}

func (u *UNHCR) Name() string { return "displacement" }

// Hourly, although the data is annual: the API result is cached for twenty
// hours, so a re-poll costs nothing upstream — what it buys is a second pass
// at geocoding whatever a network blip left unplaced, within the hour rather
// than tomorrow.
func (u *UNHCR) Interval() time.Duration { return 1 * time.Hour }

// The first run geocodes ~90 countries at one request a second; after that
// the table is on disk and a poll takes seconds.
func (u *UNHCR) Timeout() time.Duration { return 6 * time.Minute }

// unhcrName turns UNHCR's statistical labels into names a gazetteer knows.
// "Syrian Arab Rep.", "Iran (Islamic Rep. of)", "Serbia and Kosovo:
// S/RES/1244 (1999)" are precise as classifications and useless as queries.
func unhcrName(s string) string {
	if i := strings.Index(s, ":"); i > 0 {
		s = s[:i]
	}
	if i := strings.Index(s, " ("); i > 0 {
		s = s[:i]
	}
	s = strings.NewReplacer(
		"Dem. Rep.", "Democratic Republic", "Rep.", "Republic", "Dem.", "Democratic",
		"Fed.", "Federation", "United Republic of Tanzania", "Tanzania",
		"Syrian Arab Republic", "Syria", "Lao People's Democratic Republic", "Laos",
		"Serbia and Kosovo", "Serbia", "China, Hong Kong SAR", "Hong Kong",
		"Russian Federation", "Russia", "Republic of Moldova", "Moldova",
	).Replace(s)
	return strings.TrimSpace(s)
}

const (
	unhcrCacheFile = "unhcr-population.json"
	unhcrCacheTTL  = 20 * time.Hour
)

// UNHCR serialises counts inconsistently — refugees as a number, the rest as
// strings ("0", "3199710") — so every count field is read through json.Number.
type unhcrRow struct {
	Year      int         `json:"year"`
	Name      string      `json:"coa_name"`
	ISO       string      `json:"coa_iso"`
	Refugees  json.Number `json:"refugees"`
	Asylum    json.Number `json:"asylum_seekers"`
	IDPs      json.Number `json:"idps"`
	Stateless json.Number `json:"stateless"`
}

type unhcrRecord struct {
	ISO      string             `json:"iso"`
	Name     string             `json:"name"`
	Refugees int64              `json:"refugees"`
	Asylum   int64              `json:"asylum"`
	IDPs     int64              `json:"idps"`
	Year     int                `json:"year"`
	Series   map[string]float64 `json:"series"` // year -> total displaced
}

func (u *UNHCR) Fetch(ctx context.Context) ([]Point, error) {
	var records []unhcrRecord
	if err := cachedJSON("displacement", unhcrCacheFile, unhcrCacheTTL, func() ([]byte, error) {
		recs, err := u.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("displacement: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		total, latest := latestOf(r.Series)
		if latest == "" || total < unhcrMinDisplaced {
			continue
		}
		name := unhcrName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := u.geo.lookup(id)
		if !ok {
			loc, ok = u.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("displacement: country could not be placed", "country", r.Name)
			continue
		}
		points = append(points, Point{
			ID:    "unhcr-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %s displaced", r.Name, humanCount(int64(total))),
			Time:  now,
			Props: map[string]any{
				"displaced_total": int64(total),
				"refugees":        r.Refugees,
				"asylum_seekers":  r.Asylum,
				"idps":            r.IDPs,
				"year":            latest,
				"country":         r.Name,
				"series":          r.Series,
				"series_unit":     "people displaced (hosted)",
				"precision":       "country",
			},
		})
	}
	u.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("displacement: no countries above %d in %d records", unhcrMinDisplaced, len(records))
	}
	return points, nil
}

func (u *UNHCR) collect(ctx context.Context) ([]unhcrRecord, error) {
	latest := time.Now().UTC().Year()
	byISO := map[string]*unhcrRecord{}
	got := 0

	for y := latest; y > latest-unhcrYears-1 && got < unhcrYears; y-- {
		rows, err := u.year(ctx, y)
		if err != nil {
			slog.Warn("displacement: year unavailable", "year", y, "err", err)
			continue
		}
		if len(rows) == 0 {
			continue // the current year is published mid-way through the next
		}
		got++
		for _, row := range rows {
			if row.ISO == "" || row.ISO == "-" {
				continue
			}
			ref, asy, idp := num(row.Refugees), num(row.Asylum), num(row.IDPs)
			total := ref + asy + idp
			rec := byISO[row.ISO]
			if rec == nil {
				rec = &unhcrRecord{ISO: row.ISO, Name: row.Name, Series: map[string]float64{}}
				byISO[row.ISO] = rec
			}
			rec.Series[strconv.Itoa(row.Year)] = float64(total)
			if row.Year > rec.Year {
				rec.Year, rec.Refugees, rec.Asylum, rec.IDPs = row.Year, ref, asy, idp
			}
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("no years answered")
	}
	out := make([]unhcrRecord, 0, len(byISO))
	for _, r := range byISO {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

func (u *UNHCR) year(ctx context.Context, y int) ([]unhcrRow, error) {
	b, err := getBody(ctx, u.client, fmt.Sprintf(unhcrURL, y), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []unhcrRow `json:"items"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	return out.Items, nil
}

func num(n json.Number) int64 {
	v, _ := n.Int64()
	return v
}

func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1f M", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%d k", n/1000)
	}
	return strconv.FormatInt(n, 10)
}
