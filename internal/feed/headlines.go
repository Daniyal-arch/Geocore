package feed

import (
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Headlines — what the world's desks are leading with, right now.
//
// A headline has no coordinates and gets none: this is a strip, not a layer
// of marks, published as gauges with a unit of "headline" so the client draws
// title, source and age instead of a value and bars. It sits under the News
// heading beside the GDELT layer, which is the same news turned into places
// by a machine — the strip is the human-written version, for reading rather
// than plotting.
//
// The feeds are the ones that answer. Reuters' public RSS is gone, Al Jazeera
// resets the connection, AP sits behind Cloudflare. ReliefWeb's API refuses
// unregistered clients, but its RSS does not, which is how the humanitarian
// desk gets in.
var headlineFeeds = []struct{ name, url string }{
	{"BBC World", "https://feeds.bbci.co.uk/news/world/rss.xml"},
	{"Guardian World", "https://www.theguardian.com/world/rss"},
	{"France 24", "https://www.france24.com/en/rss"},
	{"DW", "https://rss.dw.com/rdf/rss-en-world"},
	{"UN News", "https://news.un.org/feed/subscribe/en/news/all/rss.xml"},
	{"ReliefWeb", "https://reliefweb.int/updates/rss.xml"},
	// THE DESKS WITHOUT A USABLE FEED OF THEIR OWN, through Google News.
	// Reuters retired its public RSS; AP's hub feed answers 403 to anything
	// but a browser; Al Jazeera's CDN resets the connection from here whatever
	// the agent says; CNN's feed still answers 200 with a newest item from
	// April 2023. Google News indexes all four within minutes and serves a
	// keyless RSS of "headline - source" per site, with a redirect link. Not
	// the desk's own wire, but the desk's headlines.
	{"Reuters", googleNews("site:reuters.com")},
	{"AP", googleNews("site:apnews.com/article")}, // /article: the stories, not the section pages
	{"Al Jazeera", googleNews("site:aljazeera.com/news")},
	{"CNN", googleNews("site:cnn.com/2026")}, // dated paths: the stories, not the section hubs
}

func googleNews(q string) string {
	return "https://news.google.com/rss/search?q=" + strings.ReplaceAll(q, " ", "+") +
		"+when:1d&hl=en-US&gl=US&ceid=US:en"
}

const (
	headlinesKeep   = 60
	headlinesMaxAge = 24 * time.Hour
)

type Headlines struct {
	gaugeSet
	client *http.Client
}

func NewHeadlines() *Headlines { return &Headlines{client: NewClient(30 * time.Second)} }

func (h *Headlines) Name() string { return "headlines" }

// Desks update by the minute; ten is prompt without fetching seven feeds a
// hundred times an hour.
func (h *Headlines) Interval() time.Duration { return 10 * time.Minute }

func (h *Headlines) Timeout() time.Duration { return 2 * time.Minute }

// rssItem is the intersection of RSS 2.0 and RDF: title, link, a date under
// one of two names. Everything else is ignored.
type rssItem struct {
	Title   string `xml:"title"`
	Link    string `xml:"link"`
	PubDate string `xml:"pubDate"`
	DCDate  string `xml:"date"` // dc:date, in RDF feeds
}

type rssDoc struct {
	// RSS 2.0 nests items in <channel>; RDF puts them at the top level.
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	Items []rssItem `xml:"item"`
}

func (h *Headlines) Fetch(ctx context.Context) ([]Point, error) {
	type item struct {
		rssItem
		source string
		at     time.Time
	}
	var (
		mu    sync.Mutex
		items []item
		wg    sync.WaitGroup
		bad   int
	)
	for _, f := range headlineFeeds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := getBody(ctx, h.client, f.url, nil)
			if err != nil {
				mu.Lock()
				bad++
				mu.Unlock()
				// A desk dropping out should be visible: the strip silently
				// losing ReliefWeb is the humanitarian desk going dark.
				slog.Warn("headlines: feed failed", "feed", f.name, "err", err)
				return
			}
			var doc rssDoc
			if err := xml.Unmarshal(b, &doc); err != nil {
				mu.Lock()
				bad++
				mu.Unlock()
				slog.Warn("headlines: feed unparseable", "feed", f.name, "err", err)
				return
			}
			all := append(doc.Channel.Items, doc.Items...)
			mu.Lock()
			for _, it := range all {
				at := rssTime(it.PubDate)
				if at.IsZero() {
					at = rssTime(it.DCDate)
				}
				if it.Title == "" || at.IsZero() || time.Since(at) > headlinesMaxAge {
					continue
				}
				items = append(items, item{it, f.name, at})
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(items) == 0 {
		return nil, fmt.Errorf("headlines: nothing from %d feeds (%d failed)", len(headlineFeeds), bad)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.After(items[j].at) })

	// Round-robin across desks so one prolific feed does not fill the strip.
	perSource := map[string]int{}
	seenTitle := map[string]bool{}
	gauges := make([]Gauge, 0, headlinesKeep)
	for _, it := range items {
		if perSource[it.source] >= headlinesKeep/len(headlineFeeds)+2 {
			continue
		}
		// A live blog re-indexed every hour is one headline, not eight; and a
		// two-word title is a section hub ("Immigration"), not a story.
		title := cleanTitle(it.Title)
		if seenTitle[title] || len(strings.Fields(title)) < 4 {
			continue
		}
		seenTitle[title] = true
		perSource[it.source]++
		gauges = append(gauges, Gauge{
			// The gauge set sorts by id ascending and a strip reads newest
			// first, so the id carries the time inverted.
			ID:    fmt.Sprintf("hl-%010d-%s", 9_999_999_999-it.at.Unix(), slug(it.source)),
			Label: title,
			Unit:  "headline",
			Note:  it.source,
			Link:  strings.TrimSpace(it.Link),
			At:    it.at,
		})
		if len(gauges) >= headlinesKeep {
			break
		}
	}
	h.publish(gauges)
	return []Point{}, nil
}

var wsRun = regexp.MustCompile(`\s+`)

func cleanTitle(s string) string {
	// Google News pads its " - Source" suffix with non-breaking spaces, which
	// RE2's \s does not match and a plain " - " does not find.
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.TrimSpace(wsRun.ReplaceAllString(s, " "))
	// Google News appends " - Source", and some desks' own page titles already
	// end the same way ("Iran war live - Al Jazeera - Al Jazeera"), so this
	// runs twice. The desk is already named in the row.
	for n := 0; n < 2; n++ {
		if i := strings.LastIndex(s, " - "); i > 8 && len(s)-i < 40 {
			s = s[:i]
		}
	}
	if len(s) > 140 {
		s = s[:140] + "…"
	}
	return s
}

func slug(s string) string {
	return strings.ToLower(strings.NewReplacer(" ", "-", ".", "").Replace(s))
}

// rssTime tries the date formats feeds actually use.
func rssTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 MST", "2006-01-02T15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
