// SIPRI Arms Transfers Database — who supplies whose military, and how much of
// it comes from one place.
//
// The Trade Register is SIPRI's line-by-line record of every international
// transfer of major conventional weapons it has been able to identify since
// 1950: exporter, importer, what moved, when it was ordered, when it was
// delivered, and the TIV (see TRAP below) of what actually arrived. This file
// pulls the last ten full calendar years of DELIVERIES, sums them per
// supplier→recipient pair, and draws two things from the result: an arc per
// pair (capital to capital) and a mark per recipient carrying how concentrated
// its supply is — one country able to cut it off is a different fact from ten
// countries sharing the order book.
//
// WHY THE TRADE REGISTER AND NOT A "TOTALS" ENDPOINT. The public site also
// exports one-axis totals (imports summed across every supplier, or exports
// summed across every recipient — see TRAP below) and region-level rollups.
// Neither carries both ends of a transfer in the same row, so neither can
// answer "who arms whom." The Trade Register does: SUPPLIER AND RECIPIENT ARE
// BOTH COLUMNS ON EVERY ROW, which is the one property this layer needs and
// the one the other two exports do not have.
//
// FINDING THE ENDPOINT AT ALL. armstransfers.sipri.org is a Svelte
// single-page app; the page itself is an empty <body> and a 611 KB minified
// bundle.js. Nothing resembling a REST path shows up by guessing — the only
// way in was fetching that bundle and grepping the minified source for the
// fetch() call sites. That surfaced the request the "Transfer register" tab's
// "DOWNLOAD AS CSV" button makes:
//
//	POST https://atbackend.sipri.org/api/p/trades/trade-register-csv/
//	Content-Type: application/json
//	{"filters":[
//	  {"field":"Delivery year","value1":"<start>","value2":"<end>", ...},
//	  {"field":"Order year","value1":0,"value2":"<end>", ...},
//	  {"field":"opendeals", ...}
//	],"logic":"AND"}
//
// "/api/p/..." is the anonymous prefix (Ya() in the bundle switches to
// "/api/v1/..." only once a login token exists); the public site never
// requires one and neither does this. No API key, no rate limit encountered
// in testing — SIPRI simply does not expect a request shaped any other way
// than a browser clicking its own export button, which is exactly what this
// is.
//
// THE URL THIS FILE WAS TOLD TO TRY FIRST, armstransfers.sipri.org/ArmsTransfer/TIV,
// DOES NOT EXIST. The app's own route table (read out of the same bundle)
// has "RegionalTIV", not "TIV" — and RegionalTIV's export sums by region, the
// same one-axis shape as the totals endpoint, not a supplier×recipient
// matrix. The Trade Register, reached from the "TransferData" starting point,
// is what actually carries both ends of a deal.
//
// THE RESPONSE IS JSON WRAPPING A FILE, NOT A FILE. Every export on this site
// answers `{"bytes": "<base64>"}` — the frontend calls atob() and hands the
// result to a Blob so the browser can save it as trade-register.csv. There is
// no way to get a raw CSV stream; the base64 decode is mandatory, not a
// convenience.
//
// THE CSV ROWS ARE CLEAN BUT THE FILE ISN'T. It opens with eight lines of
// disclaimer prose and a blank line before the real header; encoding/csv is
// told FieldsPerRecord = -1 so those short lines don't trip the "wrong
// column count" check, and the header is found by content ("Recipient" in
// column 0, "Supplier" in column 1) rather than by counting lines, so a
// future disclaimer edit doesn't silently misalign everything by one row.
// SIPRI's own export already turned every embedded comma in a free-text
// field into a semicolon before writing the file — of 5,500+ data rows in a
// full pull, not one carries a quoted field — so a plain split is safe, but
// csv.Reader is used anyway rather than trusting that forever.
//
// TRAP: TIV IS NOT A DOLLAR FIGURE. The trend-indicator value is SIPRI's own
// unit for comparing the VOLUME of arms transferred, built from the known
// production cost of each weapon's core components at a fixed baseline year,
// not from the price either government actually paid — a leased, gifted,
// war-reparation or heavily-discounted system gets the same TIV as one sold
// at full market price, because TIV prices the hardware, not the contract.
// SIPRI states this outright: TIV figures "do not represent the actual
// financial value" of a transfer. This file's own prop is still named
// tiv_musd, at this project's request, so the label reads like money — it
// is millions of SIPRI TIV, a unit that tracks dollars in rough magnitude
// and diverges from them by design on any individual deal.
//
// TRAP: A CSV '0' AND A BLANK CELL ARE DIFFERENT FACTS SIPRI'S FORMAT CANNOT
// KEEP APART ONCE PARSED. The source disclaimer: a literal "0" means
// deliveries of between 0 and 0.5 million TIV (real, just small); an empty
// cell means no deliveries were identified at all. Both decode to the Go
// float64 zero here. Summed across a ten-year window per pair the
// difference washes out almost everywhere; it is recorded here rather than
// silently assumed away.
//
// TRAP: "DELIVERED" TIV IS SLICED BY DELIVERY YEAR, NOT ORDER YEAR. A single
// contract signed in 2011 and delivered in stages through 2015-2019
// contributes only the portion whose "Year(s) of delivery" falls inside the
// window — which is the right number for "how much arrived here in the last
// decade," and the reason the request filters on "Delivery year", not
// "Year of order".
//
// TRAP: THE NAME CARRIES ITS OWN TYPE. SIPRI marks every non-state recipient
// — an armed faction, a breakaway authority — with a trailing "*" ("Houthi
// rebels (Yemen)*", "RSF (Sudan)*"), and every intergovernmental buyer —
// NATO, the EU, the AU, the UN, the OSCE — with "**". There is no separate
// type column; the asterisk on the name IS the schema, and dropping every
// name ending in one is the whole filter. "unknown recipient(s)" and
// "unknown supplier(s)" carry no asterisk and are matched on their own.
//
// TRAP: TAIWAN AND WESTERN SAHARA ARE REAL, NAMED SIPRI PARTIES THAT
// DISAPPEAR HERE ANYWAY. Both take real deliveries in this window — Taiwan
// is a substantial recipient — but the World Bank capitals table every
// relationship layer in this project resolves through does not carry either
// as a distinct economy, so CountryTable.Resolve fails on them exactly like
// it would on a typo. They are logged as unresolved, not asterisked, because
// SIPRI itself treats them as ordinary states; the gap is this project's
// country table, not the source.
//
// WHAT IS CACHED is the fully aggregated, resolved result — pairs and
// recipient rollups, in the shape Fetch already wants to serve — not the
// 700+ KB raw register. The parse and the ~1,400-way country resolution are
// the expensive part (same reasoning as basins.go); a restart inside the
// week-long TTL costs nothing.
package feed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// armsRegisterURL is the anonymous export endpoint found in bundle.js
	// (see the file header for how). "/api/p/" is the unauthenticated
	// prefix; SIPRI never asked this project for a key and the public site
	// serves this same request to every visitor's browser.
	armsRegisterURL = "https://atbackend.sipri.org/api/p/trades/trade-register-csv/"

	// The cache holds the AGGREGATED result, so a version bump here — not a
	// TTL change — is what forces a rebuild after a change to the
	// aggregation logic itself.
	armsCacheFile = "sipri-arms-transfers_v1.json"
	armsCacheTTL  = 7 * 24 * time.Hour

	// armsWindowYears is how many full calendar years the aggregation
	// covers, ending at last year — SIPRI's own frontend refuses to accept
	// the still-in-progress current year as an endpoint.
	armsWindowYears = 10

	// armsTopPairs caps how many supplier→recipient arcs are drawn. A full
	// ten-year pull runs to roughly 1,400 distinct pairs after non-state
	// actors are dropped, so this ceiling is rarely the thing doing the
	// cutting — it exists so a future window or source change that produced
	// far more pairs could not silently blow up the route count.
	armsTopPairs = 1500

	armsProvenance = "SIPRI Arms Transfers Database"
)

// ArmsTransfers publishes one arc per supplier→recipient pair and one mark
// per recipient, both from the SIPRI Trade Register.
type ArmsTransfers struct {
	client *http.Client

	// FetchRoutes reads what the most recent Fetch built — same pattern as
	// basins.go and the same reason: one poll produces both the points and
	// the lines, and the poller calls Fetch first.
	mu     sync.RWMutex
	routes []Route
}

func NewArmsTransfers() *ArmsTransfers {
	return &ArmsTransfers{client: NewClient(90 * time.Second)}
}

func (a *ArmsTransfers) Name() string { return "arms_transfers" }

// Interval matches the cache TTL, for the same reason as every other slow
// source in this package: the disk copy is what makes a weekly poll survive
// a restart without re-downloading and re-resolving ~1,400 country pairs.
func (a *ArmsTransfers) Interval() time.Duration { return armsCacheTTL }

// Timeout covers a cold run: the World Bank country table (if not already
// loaded by another source) plus a ~700 KB SIPRI export plus resolving every
// distinct name in it. Once the cache is warm a poll is milliseconds.
func (a *ArmsTransfers) Timeout() time.Duration { return 3 * time.Minute }

// armsAggregate is what the cache file holds: the finished answer, not the
// raw pull. See the package header for why.
type armsAggregate struct {
	StartYear  int             `json:"start_year"`
	EndYear    int             `json:"end_year"`
	Pairs      []armsPair      `json:"pairs"`
	Recipients []armsRecipient `json:"recipients"`
}

// armsPair is one supplier→recipient relationship, summed over the window.
type armsPair struct {
	SupplierISO3  string  `json:"supplier_iso3"`
	SupplierName  string  `json:"supplier_name"`
	SupplierLat   float64 `json:"supplier_lat"`
	SupplierLon   float64 `json:"supplier_lon"`
	RecipientISO3 string  `json:"recipient_iso3"`
	RecipientName string  `json:"recipient_name"`
	RecipientLat  float64 `json:"recipient_lat"`
	RecipientLon  float64 `json:"recipient_lon"`
	TIVMUSD       float64 `json:"tiv_musd"`
	ShareOfRecip  float64 `json:"share_of_recipient_imports"` // pct, 0-100
}

// armsSupplierShare is one line of a recipient's top-suppliers list.
type armsSupplierShare struct {
	Supplier string  `json:"supplier"`
	ISO3     string  `json:"iso3"`
	TIVMUSD  float64 `json:"tiv_musd"`
	Share    float64 `json:"share"` // pct of this recipient's total, 0-100
}

// armsRecipient is one country's import profile over the window.
type armsRecipient struct {
	ISO3           string              `json:"iso3"`
	Name           string              `json:"name"`
	Lat            float64             `json:"lat"`
	Lon            float64             `json:"lon"`
	TotalTIVMUSD   float64             `json:"total_tiv_musd"`
	SupplierCount  int                 `json:"supplier_count"`
	TopSuppliers   []armsSupplierShare `json:"top_suppliers"`
	DependenceBand string              `json:"dependence_band"`
}

// Fetch decodes the cached aggregate into points — one per recipient — and
// parks the pair arcs for FetchRoutes.
func (a *ArmsTransfers) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	var agg armsAggregate
	if err := cachedJSON("arms_transfers", armsCacheFile, armsCacheTTL, func() ([]byte, error) {
		return a.download(ctx)
	}, &agg); err != nil {
		return nil, fmt.Errorf("arms_transfers: %w", err)
	}

	years := fmt.Sprintf("%d-%d", agg.StartYear, agg.EndYear)

	points := make([]Point, 0, len(agg.Recipients))
	for _, r := range agg.Recipients {
		top := make([]map[string]any, 0, len(r.TopSuppliers))
		for _, s := range r.TopSuppliers {
			top = append(top, map[string]any{
				"supplier": s.Supplier,
				"iso3":     s.ISO3,
				"tiv_musd": round1(s.TIVMUSD),
				"share":    round1(s.Share),
			})
		}
		points = append(points, Point{
			ID:    "arms-recipient-" + r.ISO3,
			Lat:   r.Lat,
			Lon:   r.Lon,
			Label: r.Name,
			Time:  now,
			Props: map[string]any{
				"iso3":            r.ISO3,
				"recipient":       r.Name,
				"total_tiv_musd":  round1(r.TotalTIVMUSD),
				"supplier_count":  r.SupplierCount,
				"top_suppliers":   top,
				"dependence_band": r.DependenceBand,
				"years":           years,
				"source":          armsProvenance,
			},
		})
	}

	routes := make([]Route, 0, len(agg.Pairs))
	for _, p := range agg.Pairs {
		routes = append(routes, Route{
			ID:    "arms-" + p.SupplierISO3 + "-" + p.RecipientISO3,
			Label: p.SupplierName + " → " + p.RecipientName,
			Segments: []Segment{{
				{p.SupplierLon, p.SupplierLat},
				{p.RecipientLon, p.RecipientLat},
			}},
			Props: map[string]any{
				"from":                       p.SupplierISO3,
				"to":                         p.RecipientISO3,
				"supplier":                   p.SupplierName,
				"recipient":                  p.RecipientName,
				"tiv_musd":                   round1(p.TIVMUSD),
				"years":                      years,
				"share_of_recipient_imports": round1(p.ShareOfRecip),
				"source":                     armsProvenance,
			},
		})
	}

	a.mu.Lock()
	a.routes = routes
	a.mu.Unlock()

	slog.Info("arms_transfers: built", "recipients", len(points), "pairs", len(routes),
		"window", years)
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (a *ArmsTransfers) FetchRoutes(ctx context.Context) ([]Route, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.routes, nil
}

// download pulls the Trade Register for the last armsWindowYears full
// calendar years, resolves every party to the shared country table, and
// returns the aggregated result — the bytes cachedJSON will write to disk.
func (a *ArmsTransfers) download(ctx context.Context) ([]byte, error) {
	// SHARED TABLE, per this project's convention: a caller that arrives
	// before the background load finishes calls Refresh itself, once.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("country table: %w", err)
		}
	}

	endYear := time.Now().UTC().Year() - 1
	startYear := endYear - (armsWindowYears - 1)

	rows, err := a.fetchRegister(ctx, startYear, endYear)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("trade register: no data rows for %d-%d", startYear, endYear)
	}

	agg := aggregateArms(rows, countries, startYear, endYear)
	if len(agg.Pairs) == 0 {
		return nil, fmt.Errorf("trade register: %d rows decoded but zero pairs resolved — the CSV shape likely changed", len(rows))
	}
	return json.Marshal(agg)
}

// registerRow is one parsed line of the Trade Register — one weapon deal, not
// one country pair. aggregateArms sums these into pairs.
type registerRow struct {
	Recipient string
	Supplier  string
	TIVMUSD   float64 // "SIPRI TIV of delivered weapons" for this deal, within the requested window
}

// fetchRegister issues the POST the site's own "DOWNLOAD AS CSV" button
// makes on the Transfer register tab, and returns the parsed data rows.
//
// The filter shape (Delivery year + Order year + opendeals) is copied
// exactly from the minified handler in bundle.js — see the package header.
// Filtering on "Delivery year" rather than "Year of order" is what makes the
// TIV column mean "delivered inside this window," which is the number this
// file sums.
func (a *ArmsTransfers) fetchRegister(ctx context.Context, startYear, endYear int) ([]registerRow, error) {
	body, err := json.Marshal(map[string]any{
		"filters": []map[string]any{
			{"field": "Delivery year", "oldField": "", "condition": "contains",
				"value1": strconv.Itoa(startYear), "value2": strconv.Itoa(endYear), "listData": []string{}},
			{"field": "Order year", "oldField": "", "condition": "contains",
				"value1": 0, "value2": strconv.Itoa(endYear), "listData": []string{}},
			{"field": "opendeals", "oldField": "", "condition": "",
				"value1": "", "value2": "", "listData": []string{}},
		},
		"logic": "AND",
	})
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, armsRegisterURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trade register: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("trade register: status %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("trade register: read body: %w", err)
	}

	// EVERY EXPORT ON THIS SITE ANSWERS {"bytes": "<base64 csv>"}, not a raw
	// file — see the package header.
	var envelope struct {
		Bytes string `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("trade register: decode %d bytes: %w", len(raw), err)
	}
	if envelope.Bytes == "" {
		return nil, fmt.Errorf("trade register: empty payload in %d bytes", len(raw))
	}
	csvBytes, err := base64.StdEncoding.DecodeString(envelope.Bytes)
	if err != nil {
		return nil, fmt.Errorf("trade register: base64 decode: %w", err)
	}

	return parseRegisterCSV(csvBytes)
}

// parseRegisterCSV finds the real header amid the disclaimer prose and
// decodes every row after it. See the package header for why
// FieldsPerRecord is disabled and why the header is found by content.
func parseRegisterCSV(raw []byte) ([]registerRow, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(raw), err)
	}

	col := map[string]int{}
	headerAt := -1
	for i, rec := range records {
		if len(rec) >= 2 && strings.TrimSpace(rec[0]) == "Recipient" && strings.TrimSpace(rec[1]) == "Supplier" {
			for j, h := range rec {
				h = strings.TrimSpace(h)
				if h == "" {
					continue // the "uncertain data" marker columns share a blank header
				}
				if _, exists := col[h]; !exists {
					col[h] = j
				}
			}
			headerAt = i
			break
		}
	}
	if headerAt < 0 {
		return nil, fmt.Errorf("no header row found in %d records — the export shape changed", len(records))
	}
	recipientCol, ok1 := col["Recipient"]
	supplierCol, ok2 := col["Supplier"]
	tivCol, ok3 := col["SIPRI TIV of delivered weapons"]
	if !ok1 || !ok2 || !ok3 {
		return nil, fmt.Errorf("header missing Recipient/Supplier/TIV column: %v", col)
	}

	need := recipientCol
	if supplierCol > need {
		need = supplierCol
	}
	if tivCol > need {
		need = tivCol
	}

	out := make([]registerRow, 0, len(records)-headerAt-1)
	for _, rec := range records[headerAt+1:] {
		if len(rec) <= need {
			continue // a short trailing line, not a deal
		}
		recipient := strings.TrimSpace(rec[recipientCol])
		supplier := strings.TrimSpace(rec[supplierCol])
		if recipient == "" || supplier == "" {
			continue
		}
		// A blank cell means "no deliveries identified" (see TRAP in the
		// package header); it contributes zero rather than failing the row.
		tiv, _ := strconv.ParseFloat(strings.TrimSpace(rec[tivCol]), 64)
		out = append(out, registerRow{Recipient: recipient, Supplier: supplier, TIVMUSD: tiv})
	}
	return out, nil
}

// isNonStateParty reports whether a SIPRI party name is something other than
// a state this layer can place on a capital: an armed faction or breakaway
// authority ("*"), an intergovernmental body ("**"), or an unidentified
// counterpart. See the TRAP in the package header — the asterisk on the name
// is SIPRI's own type marker, not a convention invented here.
func isNonStateParty(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return true
	}
	if strings.HasSuffix(n, "*") { // catches both "*" and "**"
		return true
	}
	return strings.HasPrefix(strings.ToLower(n), "unknown ")
}

// aggregateArms sums registerRow deals into supplier→recipient pairs and
// per-recipient rollups, resolving every party through the shared country
// table. Rows naming a non-state party, or a party the table cannot resolve,
// are dropped and counted — see the package header for both.
func aggregateArms(rows []registerRow, countries *CountryTable, startYear, endYear int) armsAggregate {
	type pairTotal struct {
		supplier, recipient Country
		tiv                 float64
	}
	pairs := map[[2]string]*pairTotal{} // [supplierISO3, recipientISO3]
	recipientOf := map[string]Country{}

	droppedNonState := map[string]int{}
	droppedUnresolved := map[string]int{}

	for _, row := range rows {
		if isNonStateParty(row.Recipient) {
			droppedNonState[row.Recipient]++
			continue
		}
		if isNonStateParty(row.Supplier) {
			droppedNonState[row.Supplier]++
			continue
		}
		recip, ok := countries.Resolve(row.Recipient)
		if !ok {
			droppedUnresolved[row.Recipient]++
			continue
		}
		supp, ok := countries.Resolve(row.Supplier)
		if !ok {
			droppedUnresolved[row.Supplier]++
			continue
		}
		key := [2]string{supp.ISO3, recip.ISO3}
		pt := pairs[key]
		if pt == nil {
			pt = &pairTotal{supplier: supp, recipient: recip}
			pairs[key] = pt
		}
		pt.tiv += row.TIVMUSD
		recipientOf[recip.ISO3] = recip
	}

	if len(droppedNonState) > 0 || len(droppedUnresolved) > 0 {
		logDroppedParties(droppedNonState, droppedUnresolved)
	}

	// Recipient totals are computed over EVERY resolved pair, independent of
	// which pairs later make the top-armsTopPairs cut for arcs — a
	// recipient's total and its dependence band must reflect all of its
	// suppliers, not just the ones significant enough to draw a line for.
	//
	// Each pairTotal is already one distinct supplier for one recipient
	// (that is what the map key is), so grouping the pairTotals themselves —
	// rather than re-deriving supplier identity from a second map — is both
	// the simplest path to "this recipient's suppliers, ranked" and exactly
	// what SupplierCount below counts.
	byRecipient := map[string][]*pairTotal{}
	totalFor := map[string]float64{}
	for _, pt := range pairs {
		if pt.tiv <= 0 {
			continue
		}
		r := pt.recipient.ISO3
		byRecipient[r] = append(byRecipient[r], pt)
		totalFor[r] += pt.tiv
	}

	recipients := make([]armsRecipient, 0, len(recipientOf))
	for iso3, c := range recipientOf {
		total := totalFor[iso3]
		if total <= 0 {
			continue
		}
		suppliers := byRecipient[iso3]
		sort.Slice(suppliers, func(i, j int) bool { return suppliers[i].tiv > suppliers[j].tiv })

		top := make([]armsSupplierShare, 0, min(5, len(suppliers)))
		for i, pt := range suppliers {
			if i >= 5 {
				break
			}
			top = append(top, armsSupplierShare{
				Supplier: pt.supplier.Name,
				ISO3:     pt.supplier.ISO3,
				TIVMUSD:  pt.tiv,
				Share:    100 * pt.tiv / total,
			})
		}

		// Dependence band: single supplier at ≥70% of this recipient's
		// total, two suppliers together at ≥90%, otherwise diversified. The
		// single check is evaluated first so a recipient that clears 70% on
		// its top supplier alone is never relabelled "dual" just because a
		// second supplier also clears the combined bar.
		var top1, top2 float64
		if len(suppliers) > 0 {
			top1 = 100 * suppliers[0].tiv / total
		}
		top2 = top1
		if len(suppliers) > 1 {
			top2 += 100 * suppliers[1].tiv / total
		}
		band := "diversified"
		switch {
		case top1 >= 70:
			band = "single"
		case top2 >= 90:
			band = "dual"
		}

		recipients = append(recipients, armsRecipient{
			ISO3: iso3, Name: c.Name, Lat: c.Lat, Lon: c.Lon,
			TotalTIVMUSD: total, SupplierCount: len(suppliers),
			TopSuppliers: top, DependenceBand: band,
		})
	}
	sort.Slice(recipients, func(i, j int) bool { return recipients[i].TotalTIVMUSD > recipients[j].TotalTIVMUSD })

	allPairs := make([]armsPair, 0, len(pairs))
	for _, pt := range pairs {
		if pt.tiv <= 0 {
			continue
		}
		recipTotal := totalFor[pt.recipient.ISO3]
		var share float64
		if recipTotal > 0 {
			share = 100 * pt.tiv / recipTotal
		}
		allPairs = append(allPairs, armsPair{
			SupplierISO3: pt.supplier.ISO3, SupplierName: pt.supplier.Name,
			SupplierLat: pt.supplier.Lat, SupplierLon: pt.supplier.Lon,
			RecipientISO3: pt.recipient.ISO3, RecipientName: pt.recipient.Name,
			RecipientLat: pt.recipient.Lat, RecipientLon: pt.recipient.Lon,
			TIVMUSD: pt.tiv, ShareOfRecip: share,
		})
	}
	sort.Slice(allPairs, func(i, j int) bool { return allPairs[i].TIVMUSD > allPairs[j].TIVMUSD })
	if len(allPairs) > armsTopPairs {
		allPairs = allPairs[:armsTopPairs]
	}

	return armsAggregate{StartYear: startYear, EndYear: endYear, Pairs: allPairs, Recipients: recipients}
}

// logDroppedParties reports what aggregateArms filtered out, once per
// download rather than once per row: a party dropped a few hundred times
// (NATO across a decade of deals) would otherwise flood the log.
func logDroppedParties(nonState, unresolved map[string]int) {
	if len(nonState) > 0 {
		names := make([]string, 0, len(nonState))
		for n := range nonState {
			names = append(names, fmt.Sprintf("%s(%d)", n, nonState[n]))
		}
		sort.Strings(names)
		slog.Info("arms_transfers: dropped non-state/organisation parties", "parties", strings.Join(names, ", "))
	}
	if len(unresolved) > 0 {
		names := make([]string, 0, len(unresolved))
		for n := range unresolved {
			names = append(names, fmt.Sprintf("%s(%d)", n, unresolved[n]))
		}
		sort.Strings(names)
		slog.Warn("arms_transfers: dropped parties the country table could not resolve", "parties", strings.Join(names, ", "))
	}
}

// round1 (one decimal place, the CSV's own precision) is shared with
// fishingwatch.go — see that file for the definition.
