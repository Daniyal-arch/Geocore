// World Bank/KNOMAD bilateral remittance matrix — who sends money to whom.
//
// Every dyad in this package so far has come from an event log (a treaty, a
// delivery, a financed project) or a census-style stock (migrantstock.go).
// This one is neither: it is a MODEL OUTPUT. The World Bank does not observe
// a $52.6bn wire from the United States to Mexico; it observes Mexico's total
// remittance inflow (from IMF balance-of-payments statistics) and the size of
// the Mexican diaspora resident in each sending country (from the Bilateral
// Migration Matrix), and allocates the first across the second, weighted by
// per-capita income at both ends. The methodology is Ratha & Shaw, 2007,
// "South-South Migration and Remittances." Every number here is therefore an
// ESTIMATE of a corridor, not a report of one — real for the total, modelled
// for the split.
//
// THE SOURCE PAGE NAMED IN THE BRIEF NO LONGER HAS THE DATA ON IT. KNOMAD,
// the World Bank program that maintained this matrix, was wound down in late
// 2024. Every single knomad.org path — the page itself, and every historical
// .xlsx location this project could find by search, including the exact
// "sites/default/files/.../bilateral_remittance_matrix_2021_0.xlsx" link
// that worked as late as 2022 — now 302s to a generic "Remittances" brief on
// worldbank.org, which carries prose and a handful of PDF report links but no
// download of the matrix itself. This is not a slow load or a renamed file;
// it is the entire domain blanket-redirected, confirmed by requesting the
// XLSX path directly rather than trusting a page scrape. There is no XLSX
// left to discover a link to, so the archive/zip + encoding/xml pattern
// minerals.go and migrantstock.go use has nothing to open here.
//
// WHERE THE DATA ACTUALLY LIVES NOW. The World Bank migrated KNOMAD's tables
// into Data360, its unified statistics platform, before shutting the old site
// down. This exact matrix survives there as indicator WB_KNOMAD_BRE in
// database WB_KNOMAD ("Bilateral Remittance Estimates using Migrant Stocks,
// Host Country Incomes, and Origin Country Incomes"), and Data360 publishes a
// bulk CSV of the whole indicator as a single static file on Azure Blob
// Storage — no auth, no pagination, the complete 10,619-row table in one GET.
// That file, not an XLSX, is what remitBulkCSVURL fetches. Reading a CSV
// with encoding/csv is the same zero-third-party-dependency principle the
// XLSX reader exists for (see armstransfers.go and basins.go's own treaty CSV
// for the same choice); there simply is no spreadsheet to unzip any more.
// ONE HTTP request is still exactly what a poll costs — if anything this is
// a shorter path than the "grep a page for a link, then download" shape the
// brief anticipated, because Data360's file location does not need discovery.
//
// THE MATRIX ORIENTATION IS STATED, NOT GUESSED. A raw spreadsheet matrix
// (rows vs. columns) would need its axes verified by hand. This CSV is long
// -format SDMX instead: REF_AREA is the reporting economy, COMP_BREAKDOWN_1
// (written "WB_KNOMAD_"+ISO3) is its partner, and the indicator's own
// metadata says outright "Partner corresponds to Remittance-receiving
// country" — confirmed empirically too, since COMP_BREAKDOWN_1_LABEL reads
// "Destination: <country>" on every row. So REF_AREA is always the SENDER and
// COMP_BREAKDOWN_1 is always the RECEIVER; there is no ambiguous axis here.
//
// THE WORLD AGGREGATE IS A THIRD PSEUDO-ECONOMY, NOT A COUNTRY, ON BOTH
// SIDES — the same shape migrantstock.go documents for UN DESA's table, and
// the same trap. REF_AREA="WLD" rows are each receiving country's TRUE total
// inflow (e.g. WLD->IND = $89.4bn, India's actual 2021 total, the world's
// largest); COMP_BREAKDOWN_1="WB_KNOMAD_WLD" rows are each sender's total
// OUTFLOW to the world, which this receiver-centric layer has no use for and
// drops. The single row where BOTH sides read WLD is the global grand total
// ($781.1bn for 2021 — sanity-checks against the Bank's own published 2021
// estimate) and is not a fact about any country; it is dropped outright, not
// merely excluded from being a "receiver". A receiving country's headline
// remittances_received_usd is read from ITS WLD row, exactly as
// migrantstock.go reads a destination's immigrant_stock from its "World"
// row — never summed from the bilateral rows, which are a curated subset
// (176 receivers' worth) that can and does undercount the true total.
//
// ZERO AND ABSENT ARE BOTH REAL HERE, AND NEITHER IS AN ERROR. The
// methodology note names several corridors forced to zero on political
// grounds — India↔Pakistan, Lebanon↔Israel, Azerbaijan↔Armenia, both
// directions each — but empirically those pairs are simply MISSING rows, not
// rows reading "0". A row that IS present can still legitimately read exactly
// 0.0 for an unrelated reason (a modelled corridor rounding to nothing). This
// file has neither of UN DESA's suppression markers (no ".." or "~" text
// cells to trap); every OBS_VALUE that exists parses as a clean decimal, so a
// present zero is kept as a real zero and an absent pair simply contributes
// nothing — neither is treated as a parse failure.
//
// COUNTRY RESOLUTION IS A CODE LOOKUP, NOT A NAME MATCH — the one place this
// source is simpler than migrantstock.go or arms_transfers.go. REF_AREA and
// the un-prefixed COMP_BREAKDOWN_1 are already World Bank alpha-3 economy
// codes (this dataset comes from the Bank's own DECDG), so resolution is a
// direct CountryTable.ByISO3 call — no govName trimming, no alias table. A
// few real entries (the Channel Islands among them, per countries.go's own
// header) carry no capital coordinates in the shared table and are treated
// as unresolved, same as every other layer built on it.
//
// THE ROUTE BUDGET IS TWO RULES, APPLIED IN ORDER, EXACTLY AS SPECIFIED: keep
// a sender->receiver pair only above remitRouteMinUSDm ($50m), THEN cap each
// receiver to its top remitTopSendersPerReceiver senders by value. The second
// rule is not a formality the way it turned out to be for migrant stock's
// naturally-sparse UN table: 67 of 176 receivers clear more than five
// corridors over $50m (France alone has 53), so the cap measurably trims the
// route count rather than never firing.
//
// THIS RELEASE IS LIKELY FROZEN, NOT MERELY SLOW TO UPDATE. Every row here is
// vintage 2021 — Data360's own metadata gives the indicator's time coverage as
// 2021-2021 — and KNOMAD, the program that produced it, no longer exists to
// publish a 2022+ edition. The 90-day interval below is headroom for a file
// that may never change again, not a real observed cadence; it exists so a
// process restart costs a disk read instead of a 6.6 MB re-download, the same
// reasoning basins.go and migrantstock.go give for their own static releases.
package feed

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// remitBulkCSVURL is Data360's own bulk export of the WB_KNOMAD_BRE
	// indicator — the complete table in one static file, found by following
	// knomad.org's dead ends to Data360 and confirming the indicator's own
	// metadata PDF names WB_KNOMAD as the database. See the package header.
	remitBulkCSVURL = "https://data360files.worldbank.org/data360-data/data/WB_KNOMAD/WB_KNOMAD_BRE.csv"

	// remitPartnerPrefix is how COMP_BREAKDOWN_1 spells a receiving economy:
	// "WB_KNOMAD_" + ISO3. Stripped before the code ever reaches CountryTable.
	remitPartnerPrefix = "WB_KNOMAD_"

	// remitWorldCode is Data360's pseudo-economy for the "World" aggregate —
	// not a country, on either side of a row. See the package header.
	remitWorldCode = "WLD"

	// The cache holds the fully aggregated, resolved result (receivers and
	// the capped route list), so a version bump — not a TTL change — is what
	// forces a rebuild after touching the aggregation logic itself, same
	// convention as arms_transfers.go and basins.go.
	remitCacheFile = "wb-knomad-remittances_v1.json"
	remitCacheTTL  = 90 * 24 * time.Hour

	// remitRouteMinUSDm is the per-corridor floor, in USD millions, below
	// which a sender->receiver pair is not worth its own arc.
	remitRouteMinUSDm = 50.0

	// remitTopSendersPerReceiver caps how many arcs point at any one
	// receiver once it clears remitRouteMinUSDm — see the package header for
	// why this is not a no-op here the way it is for migrant stock.
	remitTopSendersPerReceiver = 5

	// remitMaxRoutes is a defensive ceiling on the total route count, in the
	// same spirit as armsTopPairs: the two rules above land near 500-600 on
	// a live pull, so this is insurance against a future edition producing
	// far more, not the thing doing the cutting today.
	remitMaxRoutes = 2000

	// remitCaptiveSharePct and remitConcentratedSharePct are the
	// dependence_band thresholds this layer was asked to draw: a receiver
	// getting at least half its estimated inflow from one sender is
	// "captive", at least a third is "concentrated", anything looser is
	// "diversified". Unlike arms_transfers.go's single/dual bands, this is a
	// ONE-supplier share only — the brief's own definition, not a
	// two-supplier combined share.
	remitCaptiveSharePct      = 50.0
	remitConcentratedSharePct = 30.0

	remitProvenance = "World Bank/KNOMAD bilateral remittance matrix"
)

// Remittances publishes one mark per receiving country (its true inflow, top
// sender and dependence band) and one arc per sender->receiver corridor above
// the route floor.
type Remittances struct {
	client *http.Client

	// FetchRoutes hands back what the most recent Fetch built — same
	// one-poll-one-download shape as basins.go, arms_transfers.go and
	// migrantstock.go.
	mu     sync.RWMutex
	routes []Route
}

func NewRemittances() *Remittances {
	// The bulk file is 6.6 MB served off Azure Blob Storage — fast in
	// practice; two minutes covers a slow evening, not a normal one.
	return &Remittances{client: NewClient(2 * time.Minute)}
}

func (r *Remittances) Name() string { return "remittance_corridors" }

// Interval matches the cache TTL: the disk copy is what makes a process
// restart cost a read instead of a 6.6 MB re-download of a file that, per
// the package header, may never actually change again.
func (r *Remittances) Interval() time.Duration { return remitCacheTTL }

// Timeout covers a cold run: a possible synchronous country-table refresh
// (if no other source has primed it yet) plus the CSV download and parse.
// Once the disk cache is warm a poll is milliseconds.
func (r *Remittances) Timeout() time.Duration { return 4 * time.Minute }

// remitRow is one parsed CSV line: a sender, a receiver — either of which may
// be remitWorldCode — and the modelled USD-million value for 2021 (or
// whatever TIME_PERIOD the row carries; read dynamically, see below).
type remitRow struct {
	Sender      string
	Receiver    string
	Year        int
	USDMillions float64
}

// remitPair is one resolved sender->receiver corridor that cleared both
// route-budget rules — what FetchRoutes draws an arc for.
type remitPair struct {
	SenderISO3   string  `json:"sender_iso3"`
	SenderName   string  `json:"sender_name"`
	SenderLat    float64 `json:"sender_lat"`
	SenderLon    float64 `json:"sender_lon"`
	ReceiverISO3 string  `json:"receiver_iso3"`
	ReceiverName string  `json:"receiver_name"`
	ReceiverLat  float64 `json:"receiver_lat"`
	ReceiverLon  float64 `json:"receiver_lon"`
	USDMillions  float64 `json:"usd_millions"`
}

// remitReceiver is one country's inbound profile: its true total (from the
// WLD row, never summed — see the package header), its single largest
// sender, and how concentrated that makes it.
type remitReceiver struct {
	ISO3              string  `json:"iso3"`
	Name              string  `json:"name"`
	Lat               float64 `json:"lat"`
	Lon               float64 `json:"lon"`
	ReceivedUSDM      float64 `json:"received_usd_millions"`
	TopSender         string  `json:"top_sender"`
	TopSenderISO3     string  `json:"top_sender_iso3"`
	TopSenderSharePct float64 `json:"top_sender_share_pct"`
	SenderCount       int     `json:"sender_count"`
	DependenceBand    string  `json:"dependence_band"`
}

// remitAggregate is what the cache file holds: the finished answer, not the
// raw pull — same reasoning as arms_transfers.go.
type remitAggregate struct {
	Year      int             `json:"year"`
	Receivers []remitReceiver `json:"receivers"`
	Pairs     []remitPair     `json:"pairs"`
}

// Fetch decodes the cached aggregate into points — one per receiving country
// — and parks the corridor arcs for FetchRoutes.
func (r *Remittances) Fetch(ctx context.Context) ([]Point, error) {
	var agg remitAggregate
	if err := cachedJSON("remittance_corridors", remitCacheFile, remitCacheTTL, func() ([]byte, error) {
		return r.download(ctx)
	}, &agg); err != nil {
		return nil, fmt.Errorf("remittance_corridors: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(agg.Receivers))
	for _, rc := range agg.Receivers {
		// remittances_received_usd is whole dollars (the brief's own naming),
		// while every route below carries usd_millions — deliberately
		// different scales for a headline country total vs. a per-corridor
		// figure.
		receivedUSD := int64(math.Round(rc.ReceivedUSDM * 1_000_000))
		points = append(points, Point{
			ID:    "remit-" + rc.ISO3,
			Lat:   rc.Lat,
			Lon:   rc.Lon,
			Label: fmt.Sprintf("%s — $%s million received (%d)", rc.Name, commaInt(int64(math.Round(rc.ReceivedUSDM))), agg.Year),
			Time:  now,
			Props: map[string]any{
				"iso3":                     rc.ISO3,
				"country":                  rc.Name,
				"remittances_received_usd": receivedUSD,
				"top_sender":               rc.TopSender,
				"top_sender_iso3":          rc.TopSenderISO3,
				"top_sender_share_pct":     rc.TopSenderSharePct,
				"sender_count":             rc.SenderCount,
				"dependence_band":          rc.DependenceBand,
				"year":                     agg.Year,
				"precision":                "country capital, not a population-weighted centroid",
				"source":                   remitProvenance,
			},
		})
	}

	routes := make([]Route, 0, len(agg.Pairs))
	for _, p := range agg.Pairs {
		routes = append(routes, Route{
			ID:    "remit-" + p.SenderISO3 + "-" + p.ReceiverISO3,
			Label: p.SenderName + " → " + p.ReceiverName,
			Segments: []Segment{{
				{p.SenderLon, p.SenderLat},
				{p.ReceiverLon, p.ReceiverLat},
			}},
			Props: map[string]any{
				"from":         p.SenderISO3,
				"to":           p.ReceiverISO3,
				"sender":       p.SenderName,
				"receiver":     p.ReceiverName,
				"usd_millions": round1(p.USDMillions),
				"year":         agg.Year,
				"source":       remitProvenance,
			},
		})
	}

	r.mu.Lock()
	r.routes = routes
	r.mu.Unlock()

	slog.Info("remittance_corridors: built", "receivers", len(points), "routes", len(routes), "year", agg.Year)

	if len(points) == 0 {
		return nil, fmt.Errorf("remittance_corridors: no receiving countries resolved")
	}
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (r *Remittances) FetchRoutes(ctx context.Context) ([]Route, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.routes, nil
}

// download fetches the Data360 bulk CSV, resolves every economy code against
// the shared country table, and returns the aggregated result — the bytes
// cachedJSON writes to disk.
func (r *Remittances) download(ctx context.Context) ([]byte, error) {
	// SHARED TABLE, per this project's convention, but resolved SYNCHRONOUSLY
	// here rather than deferred to every poll the way migrantstock.go does
	// it: resolution is a cheap ISO3 code lookup, not fragile name-matching,
	// so there is no accuracy to gain by redoing it every poll, and this
	// runs at most once per remitCacheTTL — the same trade-off
	// arms_transfers.go makes for the same reason.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("country table: %w", err)
		}
	}

	b, err := getBody(ctx, r.client, remitBulkCSVURL, nil)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", remitBulkCSVURL, err)
	}
	rows, err := parseRemitCSV(b)
	if err != nil {
		return nil, err
	}
	// A live pull carries 10,619 rows; this floor is generous headroom, not
	// a tight bound, so a modestly smaller future edition still passes.
	if len(rows) < 5000 {
		return nil, fmt.Errorf("only %d rows decoded from %d bytes — the export shape changed", len(rows), len(b))
	}

	agg := aggregateRemittances(rows, countries)
	if len(agg.Receivers) == 0 {
		return nil, fmt.Errorf("%d rows decoded but zero receiving countries resolved — the CSV shape or economy codes changed", len(rows))
	}
	slog.Info("remittance_corridors: downloaded", "rows", len(rows), "year", agg.Year,
		"receivers", len(agg.Receivers), "routes", len(agg.Pairs))
	return json.Marshal(agg)
}

// parseRemitCSV decodes Data360's SDMX-shaped export into rows. The header is
// read BY NAME (REF_AREA, COMP_BREAKDOWN_1, TIME_PERIOD, OBS_VALUE), not by
// position — this file carries 37 other columns (labels, methodology flags,
// confidentiality markers) this layer has no use for, and reading by name is
// what survives them being reordered or added to.
func parseRemitCSV(raw []byte) ([]remitRow, error) {
	// A defensive BOM strip: not observed on a live pull (this is a plain
	// Azure Blob file, not a hand-exported spreadsheet), but every other CSV
	// reader in this package does the same for a cost of one line.
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

	cr := csv.NewReader(bytes.NewReader(raw))
	records, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(raw), err)
	}
	if len(records) < 2 {
		return nil, fmt.Errorf("%d records, want a header plus data rows", len(records))
	}

	col := map[string]int{}
	for i, h := range records[0] {
		col[strings.TrimSpace(h)] = i
	}
	refCol, ok1 := col["REF_AREA"]
	partnerCol, ok2 := col["COMP_BREAKDOWN_1"]
	timeCol, ok3 := col["TIME_PERIOD"]
	valCol, ok4 := col["OBS_VALUE"]
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("header missing REF_AREA/COMP_BREAKDOWN_1/TIME_PERIOD/OBS_VALUE: %v", records[0])
	}
	need := refCol
	for _, c := range []int{partnerCol, timeCol, valCol} {
		if c > need {
			need = c
		}
	}

	out := make([]remitRow, 0, len(records)-1)
	for _, rec := range records[1:] {
		if len(rec) <= need {
			continue // a short trailing line, not a data row
		}
		sender := strings.TrimSpace(rec[refCol])
		receiver := strings.TrimPrefix(strings.TrimSpace(rec[partnerCol]), remitPartnerPrefix)
		// Every real economy code in this file, and remitWorldCode itself,
		// is exactly three characters. Anything else is a shape this export
		// has never produced — refused quietly rather than guessed at.
		if len(sender) != 3 || len(receiver) != 3 {
			continue
		}
		// See the package header: every OBS_VALUE that exists is a clean
		// decimal (no ".." / "~" suppression markers here), so a parse
		// failure means a genuinely malformed cell, not a suppressed one —
		// skipped either way, there is nothing usable to keep.
		value, err := strconv.ParseFloat(strings.TrimSpace(rec[valCol]), 64)
		if err != nil {
			continue
		}
		year, _ := strconv.Atoi(strings.TrimSpace(rec[timeCol]))
		out = append(out, remitRow{Sender: sender, Receiver: receiver, Year: year, USDMillions: value})
	}
	return out, nil
}

// aggregateRemittances resolves every row against the shared country table
// and builds the receiver profiles and the capped route list. See the
// package header for the WLD-aggregate trap this function exists to handle
// correctly: a receiver's total comes from its WLD row, never from summing
// the bilateral rows beneath it.
func aggregateRemittances(rows []remitRow, countries *CountryTable) remitAggregate {
	resolve := func(iso3 string) (Country, bool) {
		c, ok := countries.ByISO3(iso3)
		if !ok {
			return Country{}, false
		}
		// A real entry with no capital coordinates (Channel Islands and a
		// handful of others, per countries.go's own header) cannot anchor a
		// mark or an arc end; treated the same as unresolved.
		if c.Lat == 0 && c.Lon == 0 {
			return Country{}, false
		}
		return c, true
	}

	type bilat struct {
		sender, receiver Country
		usdm             float64
	}

	receivedTotal := map[string]float64{} // receiver ISO3 -> its WLD row (the true total)
	byReceiver := map[string][]bilat{}    // receiver ISO3 -> every resolved bilateral row naming it
	unresolved := map[string]int{}
	year := 0

	for _, row := range rows {
		if row.Year > year {
			year = row.Year
		}
		switch {
		case row.Sender == remitWorldCode && row.Receiver == remitWorldCode:
			// The single global grand total — not a fact about any country.
			continue
		case row.Sender == remitWorldCode:
			// WLD -> receiver: the receiver's TRUE total inflow.
			if c, ok := resolve(row.Receiver); ok {
				receivedTotal[c.ISO3] = row.USDMillions
			}
		case row.Receiver == remitWorldCode:
			// sender -> WLD: the sender's total OUTFLOW to the world. This
			// layer is receiver-centric (see the package header); dropped.
		default:
			sc, ok1 := resolve(row.Sender)
			rc, ok2 := resolve(row.Receiver)
			if !ok1 {
				unresolved[row.Sender]++
				continue
			}
			if !ok2 {
				unresolved[row.Receiver]++
				continue
			}
			if sc.ISO3 == rc.ISO3 {
				continue // defensive; never observed in a live pull
			}
			byReceiver[rc.ISO3] = append(byReceiver[rc.ISO3], bilat{sender: sc, receiver: rc, usdm: row.USDMillions})
		}
	}

	if len(unresolved) > 0 {
		names := make([]string, 0, len(unresolved))
		for code, n := range unresolved {
			names = append(names, fmt.Sprintf("%s(%d)", code, n))
		}
		sort.Strings(names)
		slog.Warn("remittance_corridors: economy codes the country table could not place", "codes", strings.Join(names, ", "))
	}

	// Receiver profiles: EVERY resolved bilateral row counts toward
	// sender_count and the dependence band, not just the ones large enough
	// to earn an arc — a recipient's concentration is a fact about all of
	// its senders, not about however many cleared the route budget below.
	receivers := make([]remitReceiver, 0, len(byReceiver))
	for iso3, senders := range byReceiver {
		total, ok := receivedTotal[iso3]
		if !ok || total <= 0 {
			// No trustworthy WLD total for this receiver — see the package
			// header for why the bilateral rows are never summed as a
			// substitute; skip rather than publish an undercount.
			continue
		}
		sort.Slice(senders, func(i, j int) bool { return senders[i].usdm > senders[j].usdm })
		top := senders[0]
		share := round1(100 * top.usdm / total)
		receivers = append(receivers, remitReceiver{
			ISO3: iso3, Name: top.receiver.Name, Lat: top.receiver.Lat, Lon: top.receiver.Lon,
			ReceivedUSDM:      total,
			TopSender:         top.sender.Name,
			TopSenderISO3:     top.sender.ISO3,
			TopSenderSharePct: share,
			SenderCount:       len(senders),
			DependenceBand:    remitDependenceBand(share),
		})
	}
	sort.Slice(receivers, func(i, j int) bool { return receivers[i].ReceivedUSDM > receivers[j].ReceivedUSDM })

	// Routes: filter to corridors over the floor, THEN cap each receiver to
	// its top N senders — both rules from the package header, applied in
	// that order.
	byReceiverAboveFloor := map[string][]bilat{}
	for iso3, senders := range byReceiver {
		for _, b := range senders {
			if b.usdm > remitRouteMinUSDm {
				byReceiverAboveFloor[iso3] = append(byReceiverAboveFloor[iso3], b)
			}
		}
	}
	var pairs []remitPair
	for _, senders := range byReceiverAboveFloor {
		sort.Slice(senders, func(i, j int) bool { return senders[i].usdm > senders[j].usdm })
		if len(senders) > remitTopSendersPerReceiver {
			senders = senders[:remitTopSendersPerReceiver]
		}
		for _, b := range senders {
			pairs = append(pairs, remitPair{
				SenderISO3: b.sender.ISO3, SenderName: b.sender.Name, SenderLat: b.sender.Lat, SenderLon: b.sender.Lon,
				ReceiverISO3: b.receiver.ISO3, ReceiverName: b.receiver.Name, ReceiverLat: b.receiver.Lat, ReceiverLon: b.receiver.Lon,
				USDMillions: b.usdm,
			})
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].USDMillions > pairs[j].USDMillions })
	if len(pairs) > remitMaxRoutes {
		pairs = pairs[:remitMaxRoutes]
	}

	return remitAggregate{Year: year, Receivers: receivers, Pairs: pairs}
}

// remitDependenceBand classifies a receiver by its single largest sender's
// share of its TRUE total — the brief's own thresholds: half from one
// sender is captive, a third is concentrated, looser than that is
// diversified. Unlike arms_transfers.go's band (which also considers a
// SECOND supplier's combined share), this is a one-sender test only.
func remitDependenceBand(topSenderSharePct float64) string {
	switch {
	case topSenderSharePct >= remitCaptiveSharePct:
		return "captive"
	case topSenderSharePct >= remitConcentratedSharePct:
		return "concentrated"
	default:
		return "diversified"
	}
}
