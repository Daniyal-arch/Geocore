package feed

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NOAA SPC storm reports — tornadoes, wind and hail, as they are reported.
//
// The US weather-alert layer shows what forecasters EXPECT; this shows what
// people actually saw and phoned in. A tornado report with a damage
// description — "large panels of a 70 foot wall at a Boeing plant were ripped
// off" — is ground truth, and it is the layer that tells you whether a warned
// storm did anything.
//
// US only, and the layer says so. Keyless.
//
// THE FILE IS THREE CSVs IN ONE, and that is the trap. today.csv contains a
// tornado section, a wind section and a hail section, each with its OWN header
// row, concatenated — so a naive reader takes the first header, hits the
// second one as data, and either errors or produces a report at latitude
// "Lat". The section is identified by its header's second column: F_Scale,
// Speed or Size.
const spcTodayURL = "https://www.spc.noaa.gov/climo/reports/today.csv"

type StormReports struct {
	client *http.Client
}

func NewStormReports() *StormReports {
	return &StormReports{client: NewClient(45 * time.Second)}
}

func (s *StormReports) Name() string { return "storm_reports" }

// SPC appends through the day; reports arrive within minutes of a call.
func (s *StormReports) Interval() time.Duration { return 10 * time.Minute }

func (s *StormReports) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, s.client, spcTodayURL, nil)
	if err != nil {
		return nil, fmt.Errorf("storm reports: %w", err)
	}

	r := csv.NewReader(strings.NewReader(string(b)))
	r.FieldsPerRecord = -1 // sections differ in width
	r.LazyQuotes = true    // comments carry unbalanced quotes

	kind := ""          // which section we are in
	var measure string  // the name of that section's second column
	points := []Point{} // an empty day is normal and not an error
	day := convectiveDay(time.Now().UTC())

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue // one bad row must not lose the file
		}
		if len(rec) < 7 {
			continue
		}
		// A HEADER ROW STARTS A NEW SECTION. Three of them in one file.
		if strings.EqualFold(strings.TrimSpace(rec[0]), "time") {
			measure = strings.TrimSpace(rec[1])
			switch strings.ToLower(measure) {
			case "f_scale":
				kind = "tornado"
			case "speed":
				kind = "wind"
			case "size":
				kind = "hail"
			default:
				kind = strings.ToLower(measure)
			}
			continue
		}
		if kind == "" {
			continue
		}

		lat, e1 := strconv.ParseFloat(strings.TrimSpace(rec[5]), 64)
		lon, e2 := strconv.ParseFloat(strings.TrimSpace(rec[6]), 64)
		if e1 != nil || e2 != nil || lat == 0 && lon == 0 {
			continue
		}

		hhmm := strings.TrimSpace(rec[0])
		value := strings.TrimSpace(rec[1])
		place := strings.TrimSpace(rec[2])
		county := strings.TrimSpace(rec[3])
		state := strings.TrimSpace(rec[4])
		comment := ""
		if len(rec) > 7 {
			comment = strings.TrimSpace(rec[7])
		}

		props := map[string]any{
			"kind":    kind,
			"state":   state,
			"county":  county,
			"nearest": place,
			// A phoned-in report is located to the nearest town, not surveyed.
			"precision": "reported location, nearest town",
		}
		if comment != "" {
			// The reporter's own words, and the most informative field here.
			props["comment"] = comment
		}
		label := upperFirst(kind)
		switch kind {
		case "wind":
			if mph, err := strconv.Atoi(value); err == nil {
				props["speed_mph"] = mph
				label = fmt.Sprintf("Wind %d mph", mph)
			} else {
				label = "Wind damage"
			}
		case "hail":
			// SPC reports hail in HUNDREDTHS OF AN INCH: "175" is 1.75 inches,
			// not 175 of anything. Published as inches, which is how every US
			// forecast discusses it.
			if h, err := strconv.ParseFloat(value, 64); err == nil {
				in := h / 100
				props["hail_in"] = in
				label = fmt.Sprintf("Hail %.2f in", in)
			} else {
				label = "Hail"
			}
		case "tornado":
			if value != "" && !strings.EqualFold(value, "unk") {
				props["f_scale"] = value
				label = "Tornado " + value
			} else {
				label = "Tornado"
			}
		}
		if place != "" {
			label += " — " + place + ", " + state
		}

		points = append(points, Point{
			ID:    fmt.Sprintf("spc-%s-%s-%.4f-%.4f", kind, hhmm, lat, lon),
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Time:  spcTime(day, hhmm),
			Props: props,
		})
	}
	return points, nil
}

// convectiveDay returns the date on which the current SPC reporting day began.
//
// THE FILE HAS NO DATES IN IT — every row carries a bare HHMM — so the date
// has to be reconstructed, and the naive reconstruction is wrong for a third
// of the file. SPC counts a convective day from 12Z to 12Z, because a
// thunderstorm outbreak runs through the evening and past local midnight and
// splitting it across two files would cut it in half. So today.csv routinely
// ends with rows reading 0006, 0215, 0222 — those are TOMORROW'S calendar
// date, and stamping them with today's puts a storm that has already happened
// 24 hours in the future.
func convectiveDay(now time.Time) time.Time {
	d := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)
	if now.Before(d) {
		d = d.AddDate(0, 0, -1)
	}
	return d
}

// spcTime places an HHMM inside the convective day that starts at day (12Z).
// Anything before 12Z belongs to the following calendar date.
func spcTime(day time.Time, hhmm string) time.Time {
	for len(hhmm) < 4 {
		hhmm = "0" + hhmm
	}
	hm, err := time.Parse("1504", hhmm)
	if err != nil {
		return time.Now().UTC()
	}
	t := time.Date(day.Year(), day.Month(), day.Day(), hm.Hour(), hm.Minute(), 0, 0, time.UTC)
	if hm.Hour() < 12 {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
