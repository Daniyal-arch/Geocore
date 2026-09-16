package feed

import (
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tsunami messages — the two warning centres, verbatim.
//
// WHY THIS IS ITS OWN LAYER AND NOT A FIELD ON THE EARTHQUAKE ONE
// A magnitude tells you how hard the seafloor moved; it does not tell you
// whether a wave is coming, and the answer is not a function of magnitude
// alone — depth, mechanism and bathymetry decide it. The warning centres make
// that call, and their call is the thing worth showing: an M7.5 with no
// tsunami threat and an M7.1 with a Pacific-wide warning look identical on a
// seismic layer and could not be more different.
//
// Two centres cover the world. The National Tsunami Warning Center (PAAQ)
// covers the US, Canada and the Atlantic; the Pacific Tsunami Warning Center
// (PHEB) covers the Pacific and Caribbean. Both publish Atom, keyless.
//
// EVERY MESSAGE IS PUBLISHED, INCLUDING "NO THREAT". An information statement
// saying no tsunami is expected is the most common message these centres send
// and is exactly what a reader wants after feeling a large quake. The level is
// on the point, so "information" and "warning" are never confused.
var tsunamiFeeds = []struct{ centre, name, url string }{
	{"NTWC", "National Tsunami Warning Center", "https://www.tsunami.gov/events/xml/PAAQAtom.xml"},
	{"PTWC", "Pacific Tsunami Warning Center", "https://www.tsunami.gov/events/xml/PHEBAtom.xml"},
}

// EACH CENTRE'S FEED HOLDS EXACTLY ONE MESSAGE — its most recent — and leaves
// it up until the next one, which can be weeks. So the layer is not "tsunami
// messages in the last N hours"; it is "what each centre last said", and the
// message's own timestamp is what tells a reader whether it is live.
//
// The cutoff below is a sanity bound, not a recency filter: past it the centre
// has said nothing for half a year and the mark would be furniture.
const tsunamiMaxAge = 180 * 24 * time.Hour

// Anything issued inside this window is treated as an active situation.
const tsunamiCurrentWindow = 24 * time.Hour

type Tsunami struct {
	client *http.Client
}

func NewTsunami() *Tsunami { return &Tsunami{client: NewClient(45 * time.Second)} }

func (t *Tsunami) Name() string { return "tsunami" }

// When one of these fires, minutes matter.
func (t *Tsunami) Interval() time.Duration { return 2 * time.Minute }

type tsunamiLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

type tsunamiAtom struct {
	Entries []struct {
		Title   string `xml:"title"`
		Updated string `xml:"updated"`
		ID      string `xml:"id"`
		// W3C BASIC GEO, NOT GEORSS. Both centres carry <geo:lat>/<geo:long>
		// and neither sends <georss:point> — reading only georss, as the
		// obvious guess does, silently yields an empty layer forever.
		Lat  string        `xml:"http://www.w3.org/2003/01/geo/wgs84_pos# lat"`
		Lon  string        `xml:"http://www.w3.org/2003/01/geo/wgs84_pos# long"`
		Geo  string        `xml:"http://www.georss.org/georss point"`
		Link []tsunamiLink `xml:"link"`
		// The summary is type="xhtml": a <div> of bolded field labels. Taken
		// as raw inner XML so the labels survive to be read below.
		Summary struct {
			Inner string `xml:",innerxml"`
		} `xml:"summary"`
	} `xml:"entry"`
}

var (
	// "<strong>Category:</strong> Information"
	tsunamiCategory = regexp.MustCompile(`(?is)Category:\s*</strong>\s*([^<]+)`)
	tsunamiMagRe    = regexp.MustCompile(`(?is)Magnitude:\s*</strong>\s*([\d.]+)`)
	tsunamiRegionRe = regexp.MustCompile(`(?is)Affected Region:\s*</strong>\s*([^<]+)`)
	tsunamiNoteRe   = regexp.MustCompile(`(?is)<b>Note:</b>\s*(.*?)<(?:strong|br)`)
	tsunamiTag      = regexp.MustCompile(`<[^>]*>`)
)

func (t *Tsunami) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu     sync.Mutex
		points []Point
		wg     sync.WaitGroup
		failed int
	)
	cutoff := time.Now().Add(-tsunamiMaxAge)

	for _, f := range tsunamiFeeds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := getBody(ctx, t.client, f.url, nil)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				slog.Warn("tsunami: centre unavailable", "centre", f.centre, "err", err)
				return
			}
			var doc tsunamiAtom
			if err := xml.Unmarshal(b, &doc); err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				slog.Warn("tsunami: centre unparseable", "centre", f.centre, "err", err)
				return
			}
			for _, e := range doc.Entries {
				lat, lon, ok := tsunamiPlace(e.Lat, e.Lon, e.Geo)
				if !ok {
					continue
				}
				at, _ := time.Parse(time.RFC3339, strings.TrimSpace(e.Updated))
				if at.IsZero() || at.Before(cutoff) {
					continue
				}
				// THE LEVEL COMES FROM THE CATEGORY FIELD, NOT THE PROSE.
				// Every one of these messages ends with a glossary sentence
				// reading "a tsunami warning, advisory, or watch has been
				// issued for another section of the ocean" — so searching the
				// summary for the word "warning" reports every routine
				// no-danger statement as a tsunami warning.
				level := tsunamiLevel(pick(tsunamiCategory, e.Summary.Inner))
				region := pick(tsunamiRegionRe, e.Summary.Inner)
				if region == "" {
					region = squash(e.Title)
				}
				props := map[string]any{
					"level":  level,
					"centre": f.centre,
					"office": f.name,
					"region": region,
					// The epicentre the message names, not the wave's reach:
					// a warning covers coastlines, this is where the quake was.
					"precision": "epicentre named in the message",
					"current":   time.Since(at) < tsunamiCurrentWindow,
				}
				if m := pick(tsunamiMagRe, e.Summary.Inner); m != "" {
					if v, err := strconv.ParseFloat(m, 64); err == nil {
						props["magnitude"] = v
					}
				}
				if n := stripTags(pick(tsunamiNoteRe, e.Summary.Inner)); n != "" {
					props["note"] = n
				}
				if href := tsunamiBulletin(e.Link); href != "" {
					props["link"] = href
				}
				mu.Lock()
				points = append(points, Point{
					ID:    "tsunami-" + f.centre + "-" + strings.TrimSpace(e.ID),
					Lat:   lat,
					Lon:   lon,
					Label: tsunamiLabel(level, region),
					Time:  at.UTC(),
					Props: props,
				})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if failed == len(tsunamiFeeds) {
		return nil, fmt.Errorf("tsunami: both centres unavailable")
	}
	return points, nil
}

// tsunamiPlace reads W3C basic geo, falling back to GeoRSS if a centre ever
// starts sending it.
func tsunamiPlace(latS, lonS, georss string) (lat, lon float64, ok bool) {
	a, e1 := strconv.ParseFloat(strings.TrimSpace(latS), 64)
	b, e2 := strconv.ParseFloat(strings.TrimSpace(lonS), 64)
	if e1 == nil && e2 == nil {
		return a, b, true
	}
	if f := strings.Fields(strings.TrimSpace(georss)); len(f) == 2 {
		a, e1 = strconv.ParseFloat(f[0], 64)
		b, e2 = strconv.ParseFloat(f[1], 64)
		if e1 == nil && e2 == nil {
			return a, b, true
		}
	}
	return 0, 0, false
}

// tsunamiBulletin prefers the plain-text bulletin over the CAP XML, which is
// listed first and is not something a reader wants opened.
func tsunamiBulletin(links []tsunamiLink) string {
	for _, l := range links {
		if strings.EqualFold(l.Rel, "alternate") {
			return strings.TrimSpace(l.Href)
		}
	}
	if len(links) > 0 {
		return strings.TrimSpace(links[0].Href)
	}
	return ""
}

// tsunamiLevel normalises the centres' fixed vocabulary. The distinction is
// the whole point: a warning means evacuate, a statement usually means there
// is nothing to do.
func tsunamiLevel(category string) string {
	l := strings.ToLower(category)
	switch {
	case strings.Contains(l, "warning"):
		return "warning"
	case strings.Contains(l, "advisory"):
		return "advisory"
	case strings.Contains(l, "watch"):
		return "watch"
	case strings.Contains(l, "cancel"):
		return "cancellation"
	case strings.Contains(l, "threat"):
		return "threat"
	}
	return "information"
}

func tsunamiLabel(level, region string) string {
	head := map[string]string{
		"warning":      "Tsunami WARNING",
		"advisory":     "Tsunami advisory",
		"watch":        "Tsunami watch",
		"cancellation": "Tsunami cancellation",
		"threat":       "Tsunami threat message",
	}[level]
	if head == "" {
		head = "Tsunami information statement"
	}
	if region == "" {
		return head
	}
	return head + " — " + region
}

func pick(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return squash(html.UnescapeString(m[1]))
}

func stripTags(s string) string { return squash(tsunamiTag.ReplaceAllString(s, " ")) }

var wsAll = regexp.MustCompile(`\s+`)

func squash(s string) string { return strings.TrimSpace(wsAll.ReplaceAllString(s, " ")) }
