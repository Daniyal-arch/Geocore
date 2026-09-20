package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Jonathan McDowell's General Catalog of Artificial Space Objects (GCAT) — the
// one catalogue that says WHO owns every numbered object in orbit and which
// STATE it belongs to. CC-BY; attribution is carried in GCATAttribution and a
// caller that publishes a match should surface it.
//
// THIS SOURCE DRAWS NOTHING. It is an INDEX in the sense of screening.go: the
// satellite layer already draws 12,000 objects from TLEs, each with a NORAD
// number and a name and nothing else. Looked up here, that number becomes an
// owner ("SpaceX/Seattle"), a state ("US"), an object class (payload, rocket
// stage, debris, component), a status and a launch date.
//
// WHICH FILE, because the obvious one is wrong. GCAT publishes several
// catalogues under tsv/cat/. `psatcat.tsv` sounds like "the payload satcat"
// and is five megabytes; it is actually the payload SUPPLEMENT — keyed by JCAT
// id, with programme, orbital plane, UN registration and discipline columns,
// and NO Satcat (NORAD), Owner, State, Status or Bus column at all. The
// ownership columns live only in the main `satcat.tsv`: 19 MB, 70,000 rows,
// every object NORAD has ever numbered plus GCAT's own unnumbered analyst
// objects. That is the file this index reads, once a week.
//
// WHAT THE DATA ACTUALLY CONTAINS, MEASURED (2026-09-18 edition, 69,998 rows):
//
//   - 577 rows carry `NNA` in the Satcat column: objects GCAT catalogues that
//     NORAD never numbered. They cannot be looked up by NORAD id and are
//     dropped. Every remaining number is unique — no row is repeated.
//   - Type is a positional flag string ("PPTH-MU", "P      A", "R2") whose
//     FIRST letter is the class: P payload (27,852), D debris (27,908),
//     C component (7,922), R rocket stage (6,291), Z other (26). The rest are
//     attachment and orbit flags. Class is split out so a caller can colour
//     by it without knowing the grammar.
//   - Status is a short code: O in orbit (32,346), R reentered (33,245), OX
//     in orbit but unlisted by NORAD (1,147), L landed, DK docked, DSO deep
//     space orbit, N never reached orbit, AR attached and reentered, AO / ATT
//     / GRP attached to a parent in orbit, E error, and a handful more.
//     Reentered objects are KEPT: an index that answered "unknown" for a
//     decayed object would be indistinguishable from one that never heard of
//     it, and the TLE layer only asks about objects still tracked anyway.
//   - Owner is a code into orgs.tsv, and three things about it bite. It can
//     be a list ("NRO/CIA", "NRO/SAFSP"). It can carry a trailing "?" for an
//     uncertain attribution ("GSFC?", "TSSKBP?") which is not part of the
//     code. And Starlink's owner is `SPXS` — "SpaceX/Seattle", the Starlink
//     division — not `SPX`; a caller matching on the code for SpaceX would
//     miss every Starlink. Match on the state, or on the resolved name.
//   - State is always a code that orgs.tsv knows (zero misses measured).
//     Top ten: US 28,856, SU 16,148, CN 9,319, RU 9,183, F 1,495, J 933, UK
//     835, IN 775, NZ 184, I-ESA 174. Note SU and RU are distinct — the
//     Soviet Union is the state of everything launched before 1992 — and
//     intergovernmental owners (ESA, Intelsat, Arabsat) are "states" with an
//     `I-` prefix. Whoever aggregates by state has to decide whether to merge
//     SU into RU; this index does not, because GCAT does not.
//
// orgs.tsv (4,111 rows) maps a code to its names; its StateCode column is not
// needed because satcat carries State itself. Names come in four columns and
// most are empty: every
// country has an English name ("USA", "United States of America") but 90% of
// organisations carry only ShortName and Name, with `-` in the English
// columns. The resolved name therefore prefers ShortEName, then ShortName,
// then EName, then Name — "USA", "SpaceX/Seattle", "Khrunichev", "NASA JSC".
//
// TSV, NOT CSV. Names contain unbalanced double quotes and encoding/csv
// would refuse the file; fields are split on the tab and trimmed, because
// GCAT pads them to fixed widths ("S00001    ", "P      A    "). The first
// line is the header prefixed with "#"; a second "# Updated ..." line follows
// and any other "#" line is a comment. Columns are found BY NAME from that
// header, so a column added or moved upstream does not silently shift every
// field by one — which is exactly what happened when this file was first
// profiled with hard-coded indices.
const (
	gcatSatcatURL = "https://planet4589.org/space/gcat/tsv/cat/satcat.tsv"
	gcatOrgsURL   = "https://planet4589.org/space/gcat/tsv/tables/orgs.tsv"

	// GCATAttribution is the credit CC-BY asks for. Publish it with a match.
	GCATAttribution = "GCAT, Jonathan C. McDowell, planet4589.org/space/gcat (CC-BY)"
)

const (
	gcatCacheFile = "gcat.json"
	// GCAT is regenerated daily but ownership does not change from one day
	// to the next; a week is generous to a one-person server hosting a 19 MB
	// file, and a launch that happened yesterday resolves next week at the
	// latest. The cache holds the REDUCED index, not the raw file.
	gcatCacheTTL = 7 * 24 * time.Hour
)

// GCATEntry is one numbered object, flattened to what a satellite mark needs.
//
// Owner and State are GCAT codes and are what a caller should GROUP by; the
// names are for display. OwnerName resolves every component of a multi-owner
// code and joins them with " / ". Source is the row name for provenance.
type GCATEntry struct {
	NORAD      int    `json:"norad"`
	Name       string `json:"name"`
	Owner      string `json:"owner,omitempty"`      // code as written, "?" and lists included
	OwnerName  string `json:"owner_name,omitempty"` // resolved through orgs.tsv
	State      string `json:"state,omitempty"`      // code: US, SU, CN, I-ESA ...
	StateName  string `json:"state_name,omitempty"` // resolved: "USA", "ESA"
	Class      string `json:"class,omitempty"`      // P payload, R rocket stage, D debris, C component, Z other
	Type       string `json:"type,omitempty"`       // the full GCAT type/flag string
	Status     string `json:"status,omitempty"`     // O, R, OX, L, DK, DSO, N ...
	LaunchDate string `json:"launch_date,omitempty"`
	Bus        string `json:"bus,omitempty"`
	Source     string `json:"source"`
}

// GCATIndex is the index itself: safe to share, refreshed on its own clock.
type GCATIndex struct {
	client *http.Client

	mu       sync.RWMutex
	entries  []GCATEntry
	byNORAD  map[int]*GCATEntry
	orgs     map[string]gcatOrg
	perState map[string]int
	loadedAt time.Time
}

func NewGCATIndex() *GCATIndex {
	return &GCATIndex{
		// Five minutes: the catalogue is 19 MB from a single modest server
		// and the fetch has to survive every other poller starting at once.
		client:  NewClient(5 * time.Minute),
		byNORAD: map[int]*GCATEntry{},
		orgs:    map[string]gcatOrg{},
	}
}

// -- the cached document ------------------------------------------------------
//
// Entries carry codes only; names and the source tag are filled in from the
// org table at load. That keeps the cache well under half the size of one
// with names repeated on every row, and keeps StateName available for the
// codes that ByState hands back.

type gcatOrg struct {
	Name string `json:"n"`
}

type gcatDoc struct {
	Orgs map[string]gcatOrg `json:"orgs"`
	Sats []GCATEntry        `json:"sats"`
}

// gcatTable is a parsed TSV: the header's column positions and the rows.
type gcatTable struct {
	cols map[string]int
	rows [][]string
}

// parseGCATTSV splits a GCAT TSV into rows keyed by the "#"-prefixed header.
func parseGCATTSV(body string) (*gcatTable, error) {
	t := &gcatTable{cols: map[string]int{}}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if len(t.cols) == 0 {
				for i, name := range strings.Split(line[1:], "\t") {
					t.cols[strings.TrimSpace(name)] = i
				}
			}
			continue
		}
		t.rows = append(t.rows, strings.Split(line, "\t"))
	}
	if len(t.cols) == 0 {
		return nil, fmt.Errorf("no header line")
	}
	return t, nil
}

// field returns the trimmed cell, or "" when the row is short. GCAT writes
// "-" for an empty value, which is normalised away here.
func (t *gcatTable) field(row []string, col string) string {
	i, ok := t.cols[col]
	if !ok || i >= len(row) {
		return ""
	}
	s := squash(row[i])
	if s == "-" {
		return ""
	}
	return s
}

// need reports the first of the named columns missing from the header.
func (t *gcatTable) need(cols ...string) error {
	for _, c := range cols {
		if _, ok := t.cols[c]; !ok {
			return fmt.Errorf("column %q missing from header", c)
		}
	}
	return nil
}

// gcatDate turns "1998 Nov 20" into "1998-11-20". GCAT writes a "?" after an
// uncertain date and sometimes gives only a year or a year and month; those
// come back as "1970" and "1998-11". Anything else is returned as written.
func gcatDate(s string) string {
	s = squash(strings.ReplaceAll(s, "?", ""))
	if s == "" {
		return ""
	}
	for _, layout := range []struct{ in, out string }{
		{"2006 Jan 2", "2006-01-02"},
		{"2006 Jan", "2006-01"},
		{"2006", "2006"},
	} {
		if d, err := time.Parse(layout.in, s); err == nil {
			return d.Format(layout.out)
		}
	}
	return s
}

// reduceGCAT builds the cached document from the two raw files.
func reduceGCAT(satcat, orgs string) (*gcatDoc, error) {
	ot, err := parseGCATTSV(orgs)
	if err != nil {
		return nil, fmt.Errorf("orgs: %w", err)
	}
	if err := ot.need("Code", "ShortName", "Name", "ShortEName", "EName"); err != nil {
		return nil, fmt.Errorf("orgs: %w", err)
	}
	doc := &gcatDoc{Orgs: make(map[string]gcatOrg, len(ot.rows))}
	for _, r := range ot.rows {
		code := ot.field(r, "Code")
		if code == "" {
			continue
		}
		name := ""
		for _, c := range []string{"ShortEName", "ShortName", "EName", "Name"} {
			if name = ot.field(r, c); name != "" {
				break
			}
		}
		doc.Orgs[code] = gcatOrg{Name: name}
	}

	st, err := parseGCATTSV(satcat)
	if err != nil {
		return nil, fmt.Errorf("satcat: %w", err)
	}
	if err := st.need("Satcat", "Name", "Type", "Status", "LDate", "Owner", "State", "Bus"); err != nil {
		return nil, fmt.Errorf("satcat: %w", err)
	}
	doc.Sats = make([]GCATEntry, 0, len(st.rows))
	for _, r := range st.rows {
		// "NNA" and anything else non-numeric is an object NORAD never
		// numbered; nothing on the globe can ask for it.
		n, err := strconv.Atoi(st.field(r, "Satcat"))
		if err != nil || n <= 0 {
			continue
		}
		e := GCATEntry{
			NORAD:      n,
			Name:       st.field(r, "Name"),
			Owner:      st.field(r, "Owner"),
			State:      st.field(r, "State"),
			Type:       st.field(r, "Type"),
			Status:     st.field(r, "Status"),
			LaunchDate: gcatDate(st.field(r, "LDate")),
			Bus:        st.field(r, "Bus"),
		}
		if e.Type != "" {
			e.Class = e.Type[:1]
		}
		doc.Sats = append(doc.Sats, e)
	}
	return doc, nil
}

// Refresh reloads the index if the cached copy has aged out.
func (g *GCATIndex) Refresh(ctx context.Context) error {
	var doc gcatDoc

	err := cachedJSON("gcat", gcatCacheFile, gcatCacheTTL, func() ([]byte, error) {
		orgs, err := getBody(ctx, g.client, gcatOrgsURL, nil)
		if err != nil {
			return nil, fmt.Errorf("gcat orgs: %w", err)
		}
		sat, err := getBody(ctx, g.client, gcatSatcatURL, nil)
		if err != nil {
			return nil, fmt.Errorf("gcat satcat: %w", err)
		}
		d, err := reduceGCAT(string(sat), string(orgs))
		if err != nil {
			return nil, fmt.Errorf("gcat: parse: %w", err)
		}
		if len(d.Sats) < 40000 || len(d.Orgs) < 1000 {
			// Same rule as screening.go: a parse that finds a fraction of
			// what the file has carried for years means the schema moved,
			// and caching it would hide that for a week. Numbered objects
			// have exceeded 50,000 since 2022.
			return nil, fmt.Errorf("gcat: parsed %d objects and %d orgs from %d bytes", len(d.Sats), len(d.Orgs), len(sat))
		}
		return json.Marshal(d)
	}, &doc)
	if err != nil {
		return err
	}

	byNORAD := make(map[int]*GCATEntry, len(doc.Sats))
	perState := make(map[string]int, 128)
	for i := range doc.Sats {
		e := &doc.Sats[i]
		e.Source = "gcat"
		e.OwnerName = resolveGCATOwner(doc.Orgs, e.Owner)
		e.StateName = doc.Orgs[e.State].Name
		byNORAD[e.NORAD] = e
		perState[e.State]++
	}

	g.mu.Lock()
	g.entries = doc.Sats
	g.byNORAD = byNORAD
	g.orgs = doc.Orgs
	g.perState = perState
	g.loadedAt = time.Now()
	g.mu.Unlock()
	return nil
}

// resolveGCATOwner names every component of an owner code. "NRO/CIA" becomes
// "NRO / CIA"; "GSFC?" is looked up as GSFC and the doubt is kept on the
// name. A code orgs.tsv does not know is passed through as the code.
func resolveGCATOwner(orgs map[string]gcatOrg, owner string) string {
	if owner == "" {
		return ""
	}
	parts := strings.Split(owner, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		code, doubt := strings.CutSuffix(p, "?")
		name := code
		if o, ok := orgs[code]; ok && o.Name != "" {
			name = o.Name
		}
		if doubt {
			name += "?"
		}
		out = append(out, name)
	}
	return strings.Join(out, " / ")
}

// Lookup finds an object by NORAD catalogue number. Nil when GCAT has no row
// for it — which for a freshly launched object can mean "not yet", since the
// cache is a week old at worst.
func (g *GCATIndex) Lookup(norad int) *GCATEntry {
	if norad <= 0 {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.byNORAD[norad]
}

// StateName resolves a state code from ByState to its display name, or
// returns the code when it is unknown.
func (g *GCATIndex) StateName(code string) string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if o, ok := g.orgs[code]; ok && o.Name != "" {
		return o.Name
	}
	return code
}

// Loaded reports whether the index has anything in it yet.
func (g *GCATIndex) Loaded() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.entries) > 0
}

// Count returns the number of numbered objects in the index.
func (g *GCATIndex) Count() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.entries)
}

// ByState returns objects per state code, over every status — reentered
// objects included, so this is the historical total rather than what is in
// orbit now. Filter on Status == "O" for the latter.
func (g *GCATIndex) ByState() map[string]int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make(map[string]int, len(g.perState))
	for k, v := range g.perState {
		out[k] = v
	}
	return out
}

// ONE GCAT INDEX FOR THE PROCESS, the shape of SharedScreening: a
// package-level instance and a loader that retries rather than a Once that
// spends itself on the first transient failure. The satellite layer polls
// often and a 19 MB weekly download must not be paid per poller.
var (
	sharedGCAT     *GCATIndex
	sharedGCATOnce sync.Once
	sharedGCATMu   sync.Mutex
	sharedGCATBusy bool
	sharedGCATTry  time.Time
)

// Retry floor after a failed load. Long enough not to hammer a one-person
// server, short enough that a process started during a blip is not crippled
// for the rest of its life.
const gcatRetryAfter = 10 * time.Minute

// SharedGCAT returns the process-wide index, kicking off a background load
// if one is not already running or recently failed. It NEVER blocks: a caller
// that finds nothing loaded simply looks up nothing and draws unannotated,
// which is the right failure — a missing owner, not a missing satellite.
func SharedGCAT(log *slog.Logger) *GCATIndex {
	sharedGCATOnce.Do(func() { sharedGCAT = NewGCATIndex() })
	g := sharedGCAT

	sharedGCATMu.Lock()
	if g.Loaded() || sharedGCATBusy || time.Since(sharedGCATTry) < gcatRetryAfter {
		sharedGCATMu.Unlock()
		return g
	}
	sharedGCATBusy = true
	sharedGCATTry = time.Now()
	sharedGCATMu.Unlock()

	go func() {
		defer func() {
			sharedGCATMu.Lock()
			sharedGCATBusy = false
			sharedGCATMu.Unlock()
		}()
		if err := g.Refresh(context.Background()); err != nil {
			if log != nil {
				log.Warn("gcat catalogue unavailable; satellites draw without owner or state until the next try",
					"err", err, "retry_in", gcatRetryAfter)
			}
			return
		}
		if log != nil {
			log.Info("gcat catalogue loaded", "objects", g.Count(), "states", len(g.ByState()))
		}
	}()
	return g
}
