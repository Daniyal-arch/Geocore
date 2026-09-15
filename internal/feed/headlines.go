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
	// CNN's world feed still answers 200, and its newest item is from April
	// 2023. Not listed: a dead feed that looks alive is worse than a 404.
	{"UN News", "https://news.un.org/feed/subscribe/en/news/all/rss.xml"},
	{"ReliefWeb", "https://reliefweb.int/updates/rss.xml"},
}

const (
	headlinesKeep   = 40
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
	gauges := make([]Gauge, 0, headlinesKeep)
	for _, it := range items {
		if perSource[it.source] >= headlinesKeep/len(headlineFeeds)+2 {
			continue
		}
		perSource[it.source]++
		gauges = append(gauges, Gauge{
			// The gauge set sorts by id ascending and a strip reads newest
			// first, so the id carries the time inverted.
			ID:    fmt.Sprintf("hl-%010d-%s", 9_999_999_999-it.at.Unix(), slug(it.source)),
			Label: cleanTitle(it.Title),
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
	s = strings.TrimSpace(wsRun.ReplaceAllString(s, " "))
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
