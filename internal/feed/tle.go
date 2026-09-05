package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Fallback TLE source, used when CelesTrak refuses or is unreachable.
//
// WHY A SECOND SOURCE EXISTS
// CelesTrak answers a repeat request with 403 "GP data has not updated since
// your last successful download", and will throttle an IP that polls too
// eagerly — which is exactly what happened here during development. Their policy
// is reasonable, but a single-source satellite layer goes dark for hours through
// no fault of the running code.
//
// This mirror serves the same underlying elements in classic two-line format,
// so resilience costs one small parser.
const tleAPIBase = "https://tle.ivanstanojevic.me/api/tle/"

// Page sizes to try, largest first.
//
// The API rejects an over-large page-size with HTTP 400 rather than clamping it,
// and publishes no documented maximum — 200 was refused, 20 and 3 were accepted.
// Rather than guess one number and have the layer fail silently, walk down until
// one is accepted. The empty string means "send no page-size at all", which
// falls back to whatever the server's own default is and is guaranteed to work.
var tlePageSizes = []string{"100", "50", "20", ""}

type tleAPIResponse struct {
	Member []struct {
		SatelliteID int    `json:"satelliteId"`
		Name        string `json:"name"`
		Line1       string `json:"line1"`
		Line2       string `json:"line2"`
	} `json:"member"`
}

// fetchTLEFallback pulls elements from the mirror and converts them into the
// same tleElement shape the CelesTrak path produces, so nothing downstream
// needs to know which source won.
func fetchTLEFallback(ctx context.Context, c *http.Client) ([]tleElement, error) {
	var lastErr error

	for _, size := range tlePageSizes {
		url := tleAPIBase
		if size != "" {
			url += "?page-size=" + size
		}

		els, err := fetchTLEPage(ctx, c, url)
		if err != nil {
			lastErr = err
			continue // try a smaller page
		}
		if len(els) > 0 {
			return els, nil
		}
		lastErr = fmt.Errorf("tle-fallback: page-size=%q returned 0 usable elements", size)
	}
	return nil, fmt.Errorf("tle-fallback: all page sizes failed, last: %w", lastErr)
}

func fetchTLEPage(ctx context.Context, c *http.Client, url string) ([]tleElement, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("tle-fallback: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tle-fallback: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tle-fallback: status %d for %s", resp.StatusCode, url)
	}

	var out tleAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("tle-fallback: decode: %w", err)
	}

	els := make([]tleElement, 0, len(out.Member))
	for _, m := range out.Member {
		if e, ok := parseTLE(m.Name, m.SatelliteID, m.Line1, m.Line2); ok {
			els = append(els, e)
		}
	}
	return els, nil
}

// parseTLE decodes the two-line element format.
//
// TLE IS COLUMN-POSITIONAL, NOT WHITESPACE-DELIMITED. Splitting on spaces works
// for most lines and then silently corrupts the ones where a value is wide
// enough to touch its neighbour — a negative sign or a three-digit angle is
// enough. The indices below come from the format specification and are the only
// correct way to read it.
//
// Line 1:  19-32  epoch, YYDDD.dddddddd (2-digit year, day-of-year + fraction)
// Line 2:  09-16  inclination         (degrees)
//          18-25  right ascension     (degrees)
//          27-33  eccentricity        (leading "0." is IMPLIED and omitted)
//          35-42  argument of perigee (degrees)
//          44-51  mean anomaly        (degrees)
//          53-63  mean motion         (revolutions per day)
func parseTLE(name string, id int, l1, l2 string) (tleElement, bool) {
	var e tleElement
	if len(l1) < 33 || len(l2) < 63 {
		return e, false
	}

	fld := func(s string, from, to int) (float64, bool) {
		if to > len(s) {
			return 0, false
		}
		return parseFloat(strings.TrimSpace(s[from:to]))
	}

	inc, ok1 := fld(l2, 8, 16)
	raan, ok2 := fld(l2, 17, 25)
	argp, ok3 := fld(l2, 34, 42)
	ma, ok4 := fld(l2, 43, 51)
	mm, ok5 := fld(l2, 52, 63)
	if !(ok1 && ok2 && ok3 && ok4 && ok5) || mm <= 0 {
		return e, false
	}

	// Eccentricity omits its leading "0." — "0005015" means 0.0005015.
	ecc, err := strconv.ParseFloat("0."+strings.TrimSpace(l2[26:33]), 64)
	if err != nil {
		return e, false
	}

	// Epoch year: 57-99 means 19xx, 00-56 means 20xx, per the format's own
	// convention. Day-of-year is 1-based with a fractional part.
	epochRaw := strings.TrimSpace(l1[18:32])
	if len(epochRaw) < 3 {
		return e, false
	}
	yy, err := strconv.Atoi(epochRaw[:2])
	if err != nil {
		return e, false
	}
	year := 2000 + yy
	if yy >= 57 {
		year = 1900 + yy
	}
	doy, err := strconv.ParseFloat(epochRaw[2:], 64)
	if err != nil {
		return e, false
	}
	epoch := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).
		Add(time.Duration((doy - 1) * float64(24*time.Hour)))

	return tleElement{
		Name:       name,
		ID:         strconv.Itoa(id),
		NoradID:    id,
		Epoch:      epoch.Format("2006-01-02T15:04:05.999999"),
		MeanMotion: mm,
		Ecc:        ecc,
		Inc:        inc,
		RAAN:       raan,
		ArgP:       argp,
		MeanAnom:   ma,
	}, true
}
