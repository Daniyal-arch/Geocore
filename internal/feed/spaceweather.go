package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Space weather — the storm that is everywhere and therefore nowhere.
//
// WHY THIS IS A GAUGE SOURCE AND NOT A LAYER
// A geomagnetic storm has no coordinates. Kp is ONE number for the whole
// planet, derived from a ring of thirteen magnetometers and deliberately
// averaged until the place drops out of it; an SWPC alert is addressed to
// everybody at once. The rule in this repo is that a coordinate is never
// invented, so none of this becomes a mark. It becomes GAUGES, read on the
// desk beside the map — see gauges.go, and markets.go for the same shape.
//
// The map expression of the same storm already exists next door: aurora.go
// serves OVATION, the 65,160-cell probability grid that IS the geomagnetic
// storm as a picture. This file is the other half — the scalar the whole
// field is quoted by, plus the sentence SWPC writes when it matters. Between
// them a reader gets "where you could see it" and "how bad it is".
//
// WHAT THE NUMBER MEANS — the mapping that turns a number into a meaning.
// Kp runs 0 to 9 in thirds, and the NOAA G-scale starts where Kp reaches 5:
//
//	Kp 0-2  quiet
//	Kp 3    unsettled
//	Kp 4    active            (not a storm; SWPC still issues K04 warnings)
//	Kp 5  = G1 minor          weak grid fluctuations, aurora to Michigan/Maine
//	Kp 6  = G2 moderate       high-latitude voltage alarms, HF fading
//	Kp 7  = G3 strong         surface charging on satellites, GPS degraded
//	Kp 8  = G4 severe         grid voltage control problems, aurora to mid-lats
//	Kp 9  = G5 extreme        transformer damage, HF blackout for a day or more
//
// Everything below Kp 5 is weather; Kp 5 and above is the thing power
// operators, HF users and satellite controllers are paid to watch.
//
// Keyless. All four endpoints verified live against services.swpc.noaa.gov.
const (
	// The observed planetary K-index, three-hourly, about a week of record.
	swpcKpURL = "https://services.swpc.noaa.gov/products/noaa-planetary-k-index.json"
	// Every alert, warning, watch and summary SWPC has issued lately —
	// roughly a month of them, ~47 KB.
	swpcAlertsURL = "https://services.swpc.noaa.gov/products/alerts.json"
	// Two single-sample "summary" products: the current solar wind speed and
	// the current interplanetary field. These are the CAUSE of the number
	// above, measured at L1 about an hour upstream of us, which is why they
	// are worth carrying even though neither comes with a history.
	swpcWindSpeedURL = "https://services.swpc.noaa.gov/products/summary/solar-wind-speed.json"
	swpcMagFieldURL  = "https://services.swpc.noaa.gov/products/summary/solar-wind-mag-field.json"

	swpcScalesDoc = "https://www.swpc.noaa.gov/noaa-scales-explanation"
	swpcAlertsDoc = "https://www.swpc.noaa.gov/products/alerts-watches-and-warnings"
)

// Gauge ids. Fixed constants because gaugeSet.publish SORTS BY ID, so the
// numeric prefix is the reading order on the desk rather than decoration: the
// number first, then what caused it, then what it means in words.
const (
	kpGaugeID        = "sw-1-kp"
	windSpeedGaugeID = "sw-2-wind-speed"
	bzGaugeID        = "sw-3-bz"
	conditionGaugeID = "sw-4-condition"
	alertGaugePrefix = "sw-5-alert-"
)

// kpSeriesPeriods is how much of the record becomes the sparkline: sixteen
// three-hour synoptic periods, so forty-eight hours. A day is too short to
// show a storm building, and the full week of record is fifty-six bars in a
// strip four hundred pixels wide.
const kpSeriesPeriods = 16

// An alert older than this is history rather than news. alerts.json carries
// about a month, and during a quiet sun the most recent storm-grade message
// can be three weeks old — presenting that as the current situation is a lie
// of omission, so it ages out and the condition line speaks instead.
const swAlertWindow = 7 * 24 * time.Hour

// How many recent storm-grade messages to show. One is the minimum that makes
// the desk useful; three is what makes a storm legible, because SWPC issues a
// watch, then a warning, then an alert for the same event and the sequence IS
// the story.
const swAlertsShown = 3

type SpaceWeather struct {
	gaugeSet
	client *http.Client
}

func NewSpaceWeather() *SpaceWeather {
	return &SpaceWeather{client: NewClient(45 * time.Second)}
}

func (s *SpaceWeather) Name() string { return "space_weather" }

// Five minutes, matching aurora.go against the same provider.
//
// The pieces move at different rates and five minutes is the honest floor for
// the fastest of them. Kp is only recomputed every three hours, so polling it
// faster buys nothing — but an ALERT is issued the minute a threshold is
// crossed, and "G4 severe geomagnetic storm" arriving half an hour late is
// worthless to anyone who would act on it. The solar wind summaries update
// every minute. Four small requests every five minutes is a rounding error
// against a 47 KB alerts file, and SWPC publishes these openly for exactly
// this use.
func (s *SpaceWeather) Interval() time.Duration { return 5 * time.Minute }

// Four requests in parallel, but SWPC has been slow under load and the
// poller's default thirty seconds leaves no headroom at all.
func (s *SpaceWeather) Timeout() time.Duration { return 90 * time.Second }

// Fetch publishes gauges and returns AN EMPTY POINT SLICE AND NO ERROR.
//
// Empty is the correct answer here, not a failure: there is nowhere on a globe
// to put a planetary index. The work happens in the goroutines below and
// leaves through Elements(). The client knows this layer publishes no points
// (symbols.ts marks it gauges: true), so its permanently-zero store never
// trips the silent-failure badge.
func (s *SpaceWeather) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu     sync.Mutex
		gauges []Gauge
		failed []string
		wg     sync.WaitGroup
	)
	add := func(g ...Gauge) {
		mu.Lock()
		gauges = append(gauges, g...)
		mu.Unlock()
	}
	fail := func(what string, err error) {
		mu.Lock()
		failed = append(failed, what)
		mu.Unlock()
		// Debug, not warn: one endpoint going quiet must not make noise while
		// the other three still answer. The aggregate is warned below.
		slog.Debug("space weather: part failed", "part", what, "err", err)
	}

	// Kp, and the plain-words condition derived from it.
	wg.Add(1)
	go func() {
		defer wg.Done()
		b, err := getBody(ctx, s.client, swpcKpURL, nil)
		if err != nil {
			fail("kp", err)
			return
		}
		samples, err := parseKpProduct(b)
		if err != nil {
			fail("kp", err)
			return
		}
		add(kpGauges(samples)...)
	}()

	// The alerts, filtered to the ones that name a NOAA scale.
	wg.Add(1)
	go func() {
		defer wg.Done()
		b, err := getBody(ctx, s.client, swpcAlertsURL, nil)
		if err != nil {
			fail("alerts", err)
			return
		}
		gs, err := alertGauges(b, time.Now().UTC())
		if err != nil {
			fail("alerts", err)
			return
		}
		add(gs...)
	}()

	// Solar wind speed at L1.
	wg.Add(1)
	go func() {
		defer wg.Done()
		v, at, err := s.summaryValue(ctx, swpcWindSpeedURL, "proton_speed")
		if err != nil {
			fail("wind speed", err)
			return
		}
		add(Gauge{
			ID: windSpeedGaugeID, Label: "Solar wind speed", Value: round2(v), Unit: "km/s",
			Note: "Measured at L1, about an hour upstream. Background is 300-400; " +
				"a coronal hole stream runs 600-800.",
			Link: swpcScalesDoc, At: at,
		})
	}()

	// The north-south component of the interplanetary field.
	wg.Add(1)
	go func() {
		defer wg.Done()
		v, at, err := s.summaryValue(ctx, swpcMagFieldURL, "bz_gsm")
		if err != nil {
			fail("mag field", err)
			return
		}
		// Bz, not Bt. Bt is how strong the field is; Bz is whether it points
		// SOUTH, and only a southward field reconnects with Earth's own and
		// lets energy in. A 20 nT field pointing north does nothing at all.
		// Negative is southward, so this is the one gauge where down is bad.
		add(Gauge{
			ID: bzGaugeID, Label: "Solar wind Bz (GSM)", Value: round2(v), Unit: "nT",
			Note: "Negative is southward, which is what lets a storm in. " +
				"Sustained below -10 nT is storm territory.",
			Link: swpcScalesDoc, At: at,
		})
	}()

	wg.Wait()

	if len(gauges) == 0 {
		return nil, fmt.Errorf("space weather: every endpoint failed (%s)", strings.Join(failed, ", "))
	}
	if len(failed) > 0 {
		slog.Warn("space weather: some gauges unavailable",
			"failed", strings.Join(failed, ", "), "published", len(gauges))
	}
	s.publish(gauges)
	return []Point{}, nil
}

/* ------------------------------------------------------------------- Kp */

// kpSample is one three-hour synoptic period: when, and how disturbed.
type kpSample struct {
	at time.Time
	kp float64
}

// parseKpProduct reads the planetary K-index product IN EITHER OF THE TWO
// SHAPES SWPC SERVES IT IN, because it has served both and switches without
// notice.
//
// THE TRAP, and this codebase has been bitten by it before — see the
// three-headers-in-one-file comment in stormreports.go. The /products/
// endpoints are historically CSV-IN-JSON: an array of arrays whose FIRST ROW
// IS THE COLUMN HEADER and whose every value is a STRING, numbers included:
//
//	[["time_tag","Kp","a_running","station_count"],
//	 ["2026-09-17 00:00:00.000","3.00","15","8"], ...]
//
// Read naively — iterate from index 0, ParseFloat the second cell — the header
// becomes an observation, and you publish a Kp of zero at a time called
// "time_tag". That is a plausible-looking quiet reading on the day of a storm.
//
// As verified on 2026-09-17 this particular endpoint now answers with OBJECTS
// instead, typed, with Kp as a real number:
//
//	[{"time_tag":"2026-09-17T00:00:00","Kp":3.00,"a_running":15,"station_count":8}, ...]
//
// Both are handled and neither is assumed: the shape is decided from the first
// element's first byte. The table branch finds its columns BY NAME out of the
// header rather than by position, because column order is not a promise
// either, and every value goes through the same string path so that "3.00" and
// 3.00 parse identically. Samples outside 0-9 are dropped, which is a second
// net under the header row — though "Kp" never parses as a number anyway.
func parseKpProduct(b []byte) ([]kpSample, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("kp: empty product")
	}
	switch firstJSONByte(rows[0]) {
	case '[':
		return parseKpTable(rows)
	case '{':
		return parseKpObjects(rows)
	default:
		return nil, fmt.Errorf("kp: unrecognised row shape: %.40s", rows[0])
	}
}

// parseKpTable handles the CSV-in-JSON shape, header row and all.
func parseKpTable(rows []json.RawMessage) ([]kpSample, error) {
	var header []string
	if err := json.Unmarshal(rows[0], &header); err != nil {
		return nil, fmt.Errorf("kp: header row: %w", err)
	}
	timeCol, kpCol := -1, -1
	for i, h := range header {
		switch kpFieldName(h) {
		case "time_tag":
			timeCol = i
		case "kp":
			kpCol = i
		}
	}
	if timeCol < 0 || kpCol < 0 {
		return nil, fmt.Errorf("kp: header names no time_tag/Kp column: %v", header)
	}
	out := make([]kpSample, 0, len(rows))
	for _, r := range rows[1:] { // FROM ONE. Row zero is the header.
		var cells []json.RawMessage
		if err := json.Unmarshal(r, &cells); err != nil {
			continue
		}
		if timeCol >= len(cells) || kpCol >= len(cells) {
			continue
		}
		if s, ok := kpSampleOf(jsonScalar(cells[timeCol]), jsonScalar(cells[kpCol])); ok {
			out = append(out, s)
		}
	}
	return sortedKp(out)
}

// parseKpObjects handles the object shape. Every row is read, because here
// there is no header to skip — which is the whole reason the two branches
// cannot be collapsed into one.
func parseKpObjects(rows []json.RawMessage) ([]kpSample, error) {
	out := make([]kpSample, 0, len(rows))
	for _, r := range rows {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(r, &obj); err != nil {
			continue
		}
		var timeTag, kp string
		// By name, case-folded: this endpoint spells the field "Kp" and the
		// forecast endpoint beside it spells the same field "kp".
		for k, v := range obj {
			switch kpFieldName(k) {
			case "time_tag":
				timeTag = jsonScalar(v)
			case "kp":
				kp = jsonScalar(v)
			}
		}
		if s, ok := kpSampleOf(timeTag, kp); ok {
			out = append(out, s)
		}
	}
	return sortedKp(out)
}

// kpFieldName folds the handful of spellings SWPC uses onto one name each.
func kpFieldName(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "time_tag", "time-tag", "time":
		return "time_tag"
	case "kp", "kp_index", "k_index", "estimated_kp":
		return "kp"
	}
	return ""
}

// kpSampleOf validates one row. Anything unparseable is DROPPED rather than
// zeroed: a Kp of 0.00 is a real and meaningful reading, so a parse failure
// must never be allowed to look like one.
func kpSampleOf(timeTag, kp string) (kpSample, bool) {
	at, ok := parseSWPCTime(timeTag)
	if !ok {
		return kpSample{}, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(kp), 64)
	if err != nil || v < 0 || v > 9 {
		return kpSample{}, false
	}
	return kpSample{at: at, kp: v}, true
}

func sortedKp(s []kpSample) ([]kpSample, error) {
	if len(s) == 0 {
		return nil, fmt.Errorf("kp: no usable observations")
	}
	sort.Slice(s, func(i, j int) bool { return s[i].at.Before(s[j].at) })
	return s, nil
}

// kpGauges turns the record into the number and the meaning.
func kpGauges(samples []kpSample) []Gauge {
	latest := samples[len(samples)-1]

	// THE TIME-SERIES CONTRACT (gauges.go): a period-keyed map plus a unit is
	// what earns bars and period controls in the client. Keys are sorted as
	// STRINGS there and in changePct, so the format has to sort
	// chronologically on its own — "09-17 06Z" does, which is why the month
	// leads. It breaks across a new year, exactly as markets.go's "01-02"
	// does, and over a forty-eight hour window that is one evening a year.
	series := make(map[string]float64, kpSeriesPeriods)
	from := len(samples) - kpSeriesPeriods
	if from < 0 {
		from = 0
	}
	for _, s := range samples[from:] {
		series[s.at.Format("01-02 15Z")] = s.kp
	}

	level, word := kpStormLevel(latest.kp)
	note := fmt.Sprintf("NOAA %s. G1 (minor storm) begins at Kp 5; G5 (extreme) is Kp 9.",
		scaleLabel("G", level, word))

	return []Gauge{{
		ID:    kpGaugeID,
		Label: "Planetary K-index",
		Value: round2(latest.kp),
		Unit:  "Kp",
		// Percent change on Kp is the desk's convention and is kept for
		// consistency, but read it as a DIRECTION, not a magnitude: Kp is a
		// quasi-logarithmic index in thirds, so 1.67 to 3.00 prints as "+80%"
		// while meaning "one step up, still quiet". The bars are the honest
		// picture; changePct only colours the arrow.
		Change: changePct(series),
		Series: series,
		Note:   note,
		Link:   swpcScalesDoc,
		// The observation's own time, not now: a synoptic period is up to
		// three hours old and pretending otherwise would be a small lie.
		At: latest.at,
	}, {
		// The words, so the desk says what the number means without anyone
		// having to remember the scale.
		ID: conditionGaugeID,
		// Unit "headline" is the existing client contract for a valueless,
		// text-first row — see headlines.go and gaugeStrip in main.ts. It
		// renders the label as a title with the note and an age beneath,
		// which is exactly the shape a condition line wants, and it needs no
		// frontend change to work.
		Label: conditionText(latest.kp, level, word),
		Unit:  "headline",
		Note:  "NOAA G-scale, from the latest three-hour planetary K-index",
		Link:  swpcScalesDoc,
		At:    latest.at,
	}}
}

// kpStormLevel maps Kp onto the NOAA G-scale. G1 begins at Kp 5 and each whole
// step of Kp is one G: 5=G1 minor, 6=G2 moderate, 7=G3 strong, 8=G4 severe,
// 9=G5 extreme. Below 5 there is no storm, only a described state.
//
// The floor matters: Kp arrives in thirds, and 4.67 is NOT a G1. SWPC counts
// the synoptic level, so anything short of a full 5.00 is still "active".
func kpStormLevel(kp float64) (int, string) {
	switch k := int(kp); {
	case k >= 9:
		return 5, "extreme"
	case k >= 8:
		return 4, "severe"
	case k >= 7:
		return 3, "strong"
	case k >= 6:
		return 2, "moderate"
	case k >= 5:
		return 1, "minor"
	case k >= 4:
		return 0, "active"
	case k >= 3:
		return 0, "unsettled"
	default:
		return 0, "quiet"
	}
}

func conditionText(kp float64, level int, word string) string {
	if level == 0 {
		return fmt.Sprintf("No geomagnetic storm — Kp %.2f, %s", kp, word)
	}
	return fmt.Sprintf("G%d %s geomagnetic storm — Kp %.2f", level, word, kp)
}

// scaleLabel writes "G2 (moderate)" or, below storm threshold, "G0".
func scaleLabel(kind string, level int, word string) string {
	if level == 0 {
		return kind + "0"
	}
	return fmt.Sprintf("%s%d (%s)", kind, level, word)
}

/* --------------------------------------------------------------- alerts */

// swAlertMsg is one message as alerts.json carries it. The interesting field
// is a plain-text blob, not structure: SWPC has published these to teleprinters
// since long before JSON existed and the envelope is the only modern part.
type swAlertMsg struct {
	ProductID string `json:"product_id"`
	Issued    string `json:"issue_datetime"`
	Message   string `json:"message"`
}

var (
	// The headline is the one line that says what happened, and it always
	// takes the form "<ACTION>: <what>", optionally with a modifier in front.
	// Everything around it is envelope (message code, serial number) and the
	// boilerplate impacts paragraph.
	swHeadlineRe = regexp.MustCompile(`(?m)^(?:(EXTENDED|CONTINUED|CANCEL|CANCELLED|CORRECTED)\s+)?(ALERT|WARNING|WATCH|SUMMARY):\s*(\S.*?)\s*$`)
	// "NOAA Scale: G1 - Minor". SWPC's own case varies inside one file
	// ("Noaa Scale:" appears too), hence the (?i).
	swScaleRe = regexp.MustCompile(`(?i)noaa\s+scale:\s*([GSR])(\d)`)
	// "Geomagnetic Storm Category G2 Predicted", "Radio Blackout Category R3".
	swCategoryRe = regexp.MustCompile(`(?i)(?:storm|blackout)\s+category\s+([GSR])(\d)`)
	// "Geomagnetic K-index of 5 expected". The commonest message of all, and
	// the only one where the scale has to be derived rather than read.
	swKindexRe = regexp.MustCompile(`(?i)K-index of (\d)`)
)

// alertGauges publishes the most recent storm-grade messages, newest first.
//
// WHAT COUNTS AS STORM-GRADE. About two thirds of alerts.json is housekeeping
// for specialists: electron flux above 1,000 pfu (twenty-two of the
// eighty-three messages in the sample checked), Type II and Type IV radio
// emissions, 10 cm radio bursts, and K-index-of-4 warnings that are explicitly
// BELOW storm threshold. None of that means anything to a reader of a globe. A
// message earns a row only if it names a NOAA scale level of 1 or better — G
// (geomagnetic), S (solar radiation) or R (radio blackout) — or a K-index of 5
// or more, which is a G1 by definition.
//
// A TRAP WORTH NAMING: a cancellation repeats the words of the thing it
// cancels. "CANCEL WATCH: Geomagnetic Storm Category G2 Predicted" scores as a
// G2 and, stripped of its first word, reads as an active storm warning. The
// label is therefore built from SWPC's OWN headline line INCLUDING the
// modifier, so a cancel always announces itself as one.
func alertGauges(b []byte, now time.Time) ([]Gauge, error) {
	var msgs []swAlertMsg
	if err := json.Unmarshal(b, &msgs); err != nil {
		return nil, fmt.Errorf("alerts: decode %d bytes: %w", len(b), err)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("alerts: empty product")
	}

	type scored struct {
		at    time.Time
		label string
		id    string
	}
	var keep []scored
	for _, m := range msgs {
		at, ok := parseSWPCTime(m.Issued)
		if !ok || now.Sub(at) > swAlertWindow || at.After(now.Add(time.Hour)) {
			continue
		}
		// Normalise the line endings first. The blob MIXES CRLF and bare LF
		// inside a single message — the body of a K-index warning uses LF
		// while its own envelope uses CRLF — so anything matching on line
		// boundaries has to see one convention.
		text := strings.ReplaceAll(m.Message, "\r\n", "\n")
		kind, level := alertScale(text)
		if level < 1 {
			continue
		}
		label := alertLabel(text, kind, level)
		if label == "" {
			continue
		}
		keep = append(keep, scored{at: at, label: label, id: m.ProductID})
	}
	if len(keep) == 0 {
		// Not an error. A quiet sun for a week is a real and common answer,
		// and the condition line still tells the reader where things stand.
		return nil, nil
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].at.After(keep[j].at) })
	if len(keep) > swAlertsShown {
		keep = keep[:swAlertsShown]
	}

	out := make([]Gauge, 0, len(keep))
	for _, k := range keep {
		out = append(out, Gauge{
			// The set is sorted by id ascending and a strip reads newest
			// first, so the time goes in INVERTED — the same trick
			// headlines.go uses for the same reason.
			ID:    fmt.Sprintf("%s%010d", alertGaugePrefix, 9_999_999_999-k.at.Unix()),
			Label: k.label,
			Unit:  "headline",
			Note:  "NOAA SWPC · " + k.id,
			Link:  swpcAlertsDoc,
			At:    k.at,
		})
	}
	return out, nil
}

// alertScale reads the NOAA scale a message carries, by the three routes SWPC
// uses; strongest wins. A level of 0 means the message names no scale, which is
// how the specialist traffic filters itself out.
func alertScale(text string) (string, int) {
	kind, level := "", 0
	take := func(k string, n int) {
		if n > level {
			kind, level = strings.ToUpper(k), n
		}
	}
	for _, re := range []*regexp.Regexp{swScaleRe, swCategoryRe} {
		if m := re.FindStringSubmatch(text); m != nil {
			if n, err := strconv.Atoi(m[2]); err == nil {
				take(m[1], n)
			}
		}
	}
	// Kp to G, the mapping again: Kp 5 is G1, so G = Kp - 4. A K-index of 4
	// yields 0 and is correctly dropped — SWPC issues warnings for it, but it
	// is below storm threshold and says so in its own impacts paragraph.
	if m := swKindexRe.FindStringSubmatch(text); m != nil {
		if kp, err := strconv.Atoi(m[1]); err == nil && kp >= 5 {
			take("G", kp-4)
		}
	}
	return kind, level
}

// alertLabel builds the row a reader sees: SWPC's own headline, sentence-cased
// so it does not shout, with the scale appended when the headline does not
// already name it.
func alertLabel(text, kind string, level int) string {
	m := swHeadlineRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	modifier, action, what := m[1], m[2], m[3]
	head := action
	if modifier != "" {
		head = modifier + " " + action
	}
	label := upperFirst(strings.ToLower(head)) + ": " + what

	// "WATCH: Geomagnetic Storm Category G2 Predicted" already says G2;
	// "ALERT: Geomagnetic K-index of 5" does not, and that is the one a reader
	// cannot translate in their head.
	tag := fmt.Sprintf("%s%d", kind, level)
	if !strings.Contains(strings.ToUpper(what), tag) {
		label += fmt.Sprintf(" — %s %s", tag, scaleWord(level))
	}
	return label
}

// scaleWord names a level in words. The adjectives are shared across G, S and
// R by design — NOAA built the three scales that way so that "severe" means
// the same degree of trouble whether it arrives as a magnetic storm, a proton
// flux or an HF blackout.
func scaleWord(level int) string {
	words := [...]string{"none", "minor", "moderate", "strong", "severe", "extreme"}
	if level >= 0 && level < len(words) {
		return words[level]
	}
	return "unknown"
}

/* -------------------------------------------------------------- helpers */

// summaryValue reads one field out of one of SWPC's single-sample summary
// products. They are one-element arrays of one object — a current reading with
// no history, which is why the gauges built from them carry no series and
// therefore no bars and no change.
func (s *SpaceWeather) summaryValue(ctx context.Context, url, field string) (float64, time.Time, error) {
	b, err := getBody(ctx, s.client, url, nil)
	if err != nil {
		return 0, time.Time{}, err
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(b, &rows); err != nil {
		return 0, time.Time{}, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(rows) == 0 {
		return 0, time.Time{}, fmt.Errorf("%s: empty product", field)
	}
	row := rows[0]
	raw, ok := row[field]
	if !ok {
		return 0, time.Time{}, fmt.Errorf("%s: field absent", field)
	}
	// Through the same string path as everything else here, because these
	// products have been seen serving quoted numbers too.
	v, err := strconv.ParseFloat(strings.TrimSpace(jsonScalar(raw)), 64)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("%s: %w", field, err)
	}
	at := time.Now().UTC()
	if t, ok := parseSWPCTime(jsonScalar(row["time_tag"])); ok {
		at = t
	}
	return v, at, nil
}

// swpcTimeLayouts are every stamp format seen across these endpoints. There is
// no single one: the products directory alone serves "2026-09-17T00:00:00"
// (object shape), "2026-09-17 00:00:00.000" (table shape) and
// "2026-09-17T11:45:00Z" (the summaries), and alerts.json uses a fourth.
//
// None of the zoneless forms names a zone because SWPC has only ever published
// UTC. time.Parse without a zone yields UTC, which is the right answer here by
// luck rather than by design — so it is stated rather than relied on quietly.
var swpcTimeLayouts = []string{
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.000",
	"2006-01-02 15:04:05",
	"2006 Jan 02 1504 MST",
}

func parseSWPCTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range swpcTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// jsonScalar renders a JSON scalar as the string it would have been in the CSV
// shape, so that "3.00" and 3.00 travel the same path from here on. A quoted
// string loses its quotes; anything else is handed over verbatim. null becomes
// the empty string, which every caller here already treats as unusable.
func jsonScalar(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if s[0] == '"' {
		var out string
		if err := json.Unmarshal(raw, &out); err == nil {
			return out
		}
	}
	return s
}

// firstJSONByte is the first byte that is not whitespace — how the Kp product's
// shape is decided without decoding it twice.
func firstJSONByte(raw json.RawMessage) byte {
	for _, c := range raw {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return c
		}
	}
	return 0
}
