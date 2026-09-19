package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The US Consolidated Screening List — eleven export-control and sanctions
// lists from Treasury, Commerce and State, merged by the International Trade
// Administration and served keyless as one file.
//
// THIS SOURCE DRAWS NOTHING, for the same reason sanctions.go draws nothing: a
// designation is a fact about a thing, not a place. It is an INDEX, a sibling
// of SanctionsList, and its value appears on layers that already exist — a
// ship on AIS or an aircraft on ADS-B is looked up here and, if listed, says
// so and says WHO listed it.
//
// WHY A SECOND INDEX WHEN THE OFAC ONE ALREADY WORKS
// OFAC's SDN list is one of the eleven. The other ten — the Commerce Entity
// List, the Denied Persons List, State's ITAR debarments and nonproliferation
// sanctions, Treasury's sectoral and Chinese-military lists — are different
// legal instruments with different consequences, and none of them is in the
// SDN file. A company on the Entity List is not "sanctioned" in the OFAC sense
// and saying so would be wrong; it is subject to a licence requirement, which
// is a different claim. So every record here carries the list that made it,
// and a match is never published as a bare "sanctioned".
//
// WHAT THE DATA ACTUALLY CONTAINS, MEASURED, because the shape decides what
// can honestly be matched (26,152 entries on 2026-09-18):
//
//   - Every VESSEL (1,540) and every AIRCRAFT (342) comes from the SDN list.
//     The other ten lists name companies and people only, and six of them do
//     not even fill the type field. The vessel IMO coverage is therefore
//     IDENTICAL to sanctions.go's (1,525 of 1,540), not a superset of it: the
//     gain of this file is breadth across lists, not more ships.
//   - 572 non-vessel ENTITIES also carry an id reading "IMO nnnnnnn". Those
//     are IMO COMPANY numbers — the registry assigns them to shipowners and
//     managers from a separate seven-digit space — and indexing them as hulls
//     would put a designated owner's number onto whatever ship happens to
//     share the digits. Only type=Vessel entries feed the IMO index.
//   - 806 vessels carry an MMSI. AIS broadcasts the MMSI in EVERY position
//     report, while the IMO arrives only in the static message a ship may
//     not send during the window we watch — so MMSI reaches ships the IMO
//     never will. It is a weaker key, though: an MMSI encodes the flag state
//     and changes when the ship reflags, which designated ships do. It is
//     exposed separately so the caller can label the two differently.
//
// AIRCRAFT: WHAT IS MATCHABLE AND WHAT IS NOT
// ADS-B gives us the 24-bit ICAO address (broadcast by the aircraft) and,
// from the feeder's registry lookup, a registration. The CSL carries a Mode S
// code for EIGHT aircraft and a current tail number for 334 of 342 — OFAC
// NAMES its aircraft by registration ("EP-GOL"), with a separate tail-number
// id on 156 of them. The nine named "MSN nnn" instead are airframes whose
// current registration OFAC does not know: one carries a tail-number id, the
// other eight carry only a PREVIOUS tail number and cannot be matched. So the
// practical key is the registration, and the hex is a bonus for the eight.
//
// Neither is welded to the airframe the way an IMO is welded to a hull: both
// the registration and the hex are reassigned when an aircraft changes state
// of registry, and a surrendered tail number can go to a new airframe years
// later. A registration collision is nonetheless a different animal from a
// ship-name collision — at any one moment a registration is unique within its
// state's registry, and ADS-B feeders derive it from the hex the aircraft is
// actually broadcasting — so it is a defensible key where a vessel name was
// not. "Previous Aircraft Tail Number" entries are kept as aliases and NOT
// indexed, for exactly the reason former ship names were dropped from the
// vessel join: a previous identity is the one most likely to belong to
// someone else by now.
//
// NAMES ARE NEVER A KEY HERE. See the "BY IMO NUMBER ONLY" note in
// vessels.go for the measurement that settled it.
const cslURL = "https://data.trade.gov/downloadable_consolidated_screening_list/v1/consolidated.json"

const (
	screeningCacheFile = "us-csl.json"
	// The ITA re-imports its sources hourly, but the lists themselves change
	// on business days. Twenty hours matches sanctions.go, and matters more
	// here: the endpoint has been seen to accept a connection and then send
	// NOTHING for nine minutes straight. A day-long TTL means that hang can
	// cost at most one client timeout per day, and the stale-cache rule in
	// cachedJSON serves yesterday's list in the meantime.
	screeningCacheTTL = 20 * time.Hour
)

// ScreenedEntity is one listed party, flattened to what a match needs to say.
//
// SourceList is the short code of the list that designated it (SDN, EL, DPL,
// DTC, SSI, UVL, ISN, PLC, MEU, CMIC, NS-MBS, CAP) and Source the full name.
// A caller publishing a match MUST surface one of them — that is the whole
// difference between "sanctioned" and "subject to a licence requirement".
type ScreenedEntity struct {
	Name       string   `json:"name"`
	Type       string   `json:"type,omitempty"` // Entity, Individual, Vessel, Aircraft; empty on the BIS and State lists
	SourceList string   `json:"source_list"`
	Source     string   `json:"source"`
	Programs   []string `json:"programs,omitempty"`
	Country    string   `json:"country,omitempty"`
	Remarks    string   `json:"remarks,omitempty"`
	// Aliases holds alt_names plus, for aircraft, previous tail numbers.
	// Recorded for the reader, never used as a key.
	Aliases      []string `json:"aliases,omitempty"`
	EntityNumber string   `json:"entity_number,omitempty"`

	// Vessel fields.
	IMO        int    `json:"imo,omitempty"`
	MMSI       uint32 `json:"mmsi,omitempty"`
	CallSign   string `json:"call_sign,omitempty"`
	Flag       string `json:"flag,omitempty"`
	VesselType string `json:"vessel_type,omitempty"`
	Owner      string `json:"owner,omitempty"`

	// Aircraft fields. Registration is the tail number as OFAC wrote it;
	// ICAOHex is the Mode S transponder code, upper-case, present on very few.
	Registration string `json:"registration,omitempty"`
	ICAOHex      string `json:"icao_hex,omitempty"`
	Model        string `json:"model,omitempty"`
	Operator     string `json:"operator,omitempty"`
	MSN          string `json:"msn,omitempty"`
}

// ScreeningList is the index itself: safe to share, refreshed on its own clock.
type ScreeningList struct {
	client *http.Client

	mu       sync.RWMutex
	entities []ScreenedEntity
	byIMO    map[int]*ScreenedEntity
	byMMSI   map[uint32]*ScreenedEntity
	byReg    map[string]*ScreenedEntity
	byHex    map[string]*ScreenedEntity
	perList  map[string]int
	loadedAt time.Time
}

func NewScreeningList() *ScreeningList {
	return &ScreeningList{
		// Ten minutes, as sanctions.go: the body is 34 MB decompressed, and
		// the timeout has to hold while every other poller is also starting.
		// When the endpoint hangs this is also the most one Refresh can cost.
		client: NewClient(10 * time.Minute),
		byIMO:  map[int]*ScreenedEntity{},
		byMMSI: map[uint32]*ScreenedEntity{},
		byReg:  map[string]*ScreenedEntity{},
		byHex:  map[string]*ScreenedEntity{},
	}
}

// -- the ITA JSON ------------------------------------------------------------
//
// {"results":[...], "total":N, "sources_used":[...]} — one flat array, every
// list's records in one shape, with the list-specific detail pushed into a
// free-form ids[] array of {type, number} pairs. The id TYPES are prose
// ("Vessel Registration Identification", "Aircraft Tail Number", "Aircraft
// Mode S Transponder Code") and the numbers are free text, so each one is
// extracted rather than trusted.

type cslDoc struct {
	Results []cslEntry `json:"results"`
	Total   int        `json:"total"`
}

type cslEntry struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Source       string   `json:"source"`
	Programs     []string `json:"programs"`
	Country      string   `json:"country"`
	Remarks      string   `json:"remarks"`
	AltNames     []string `json:"alt_names"`
	EntityNumber string   `json:"entity_number"`
	Addresses    []struct {
		Country string `json:"country"`
	} `json:"addresses"`
	Nationalities []string `json:"nationalities"`
	CallSign      string   `json:"call_sign"`
	VesselFlag    string   `json:"vessel_flag"`
	VesselType    string   `json:"vessel_type"`
	VesselOwner   string   `json:"vessel_owner"`
	IDs           []struct {
		Type   string `json:"type"`
		Number string `json:"number"`
	} `json:"ids"`
}

// The list's short code sits in parentheses in its long name: "Specially
// Designated Nationals (SDN) - Treasury Department". Two of them carry a
// trailing word — "(NS-MBS List)" — which the capture stops before.
var listCode = regexp.MustCompile(`\(([A-Z][A-Z-]*)`)

func shortListCode(source string) string {
	if m := listCode.FindStringSubmatch(source); m != nil {
		return m[1]
	}
	return source
}

// validIMO applies the check digit: the first six digits weighted 7..2, summed,
// must end in the seventh. It is what lets a bare "8606173" in the registration
// field be accepted as an IMO where "15411" or "RS 150443" is not.
func validIMO(n int) bool {
	if n < 1000000 || n > 9999999 {
		return false
	}
	sum, x := 0, n/10
	for w := 2; w <= 7; w++ {
		sum += (x % 10) * w
		x /= 10
	}
	return sum%10 == n%10
}

var bareDigits = regexp.MustCompile(`^[0-9]{7}$`)

// Refresh reloads the list if the cached copy has aged out.
func (s *ScreeningList) Refresh(ctx context.Context) error {
	var entities []ScreenedEntity

	err := cachedJSON("screening", screeningCacheFile, screeningCacheTTL, func() ([]byte, error) {
		b, err := getBody(ctx, s.client, cslURL, nil)
		if err != nil {
			return nil, fmt.Errorf("csl: %w", err)
		}
		var doc cslDoc
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("csl: parse: %w", err)
		}
		out := make([]ScreenedEntity, 0, len(doc.Results))
		for _, e := range doc.Results {
			out = append(out, reduceCSL(e))
		}
		if len(out) < 1000 {
			// Same rule as sanctions.go: a parse that finds almost nothing
			// means the schema moved, and caching it would hide that for a
			// day. The file has carried 20,000+ entries for years.
			return nil, fmt.Errorf("csl: parsed %d entities from a document claiming %d", len(out), doc.Total)
		}
		return json.Marshal(out)
	}, &entities)
	if err != nil {
		return err
	}

	byIMO := make(map[int]*ScreenedEntity, 1600)
	byMMSI := make(map[uint32]*ScreenedEntity, 900)
	byReg := make(map[string]*ScreenedEntity, 400)
	byHex := make(map[string]*ScreenedEntity, 16)
	perList := make(map[string]int, 12)
	for i := range entities {
		e := &entities[i]
		perList[e.SourceList]++
		if e.IMO != 0 {
			byIMO[e.IMO] = e
		}
		if e.MMSI != 0 {
			byMMSI[e.MMSI] = e
		}
		if k := normAircraftReg(e.Registration); k != "" {
			byReg[k] = e
		}
		if e.ICAOHex != "" {
			byHex[e.ICAOHex] = e
		}
	}

	s.mu.Lock()
	s.entities = entities
	s.byIMO = byIMO
	s.byMMSI = byMMSI
	s.byReg = byReg
	s.byHex = byHex
	s.perList = perList
	s.loadedAt = time.Now()
	s.mu.Unlock()
	return nil
}

// reduceCSL flattens one raw record into what the index keeps.
func reduceCSL(e cslEntry) ScreenedEntity {
	out := ScreenedEntity{
		Name:         squash(e.Name),
		Type:         squash(e.Type),
		SourceList:   shortListCode(e.Source),
		Source:       squash(e.Source),
		Programs:     e.Programs,
		Remarks:      squash(e.Remarks),
		EntityNumber: squash(e.EntityNumber),
		CallSign:     squash(e.CallSign),
		Flag:         squash(e.VesselFlag),
		VesselType:   squash(e.VesselType),
		Owner:        squash(e.VesselOwner),
	}
	for _, a := range e.AltNames {
		if n := squash(a); n != "" {
			out.Aliases = append(out.Aliases, n)
		}
	}

	// Country is filled on 161 records; the rest say it through the flag, an
	// address or a nationality, in that order of directness. Whatever is
	// found is passed through as written — the field mixes ISO codes with
	// prose like "people's republic of china (prc)", and normalising that is
	// a separate job.
	out.Country = squash(e.Country)
	if out.Country == "" {
		out.Country = out.Flag
	}
	if out.Country == "" {
		for _, a := range e.Addresses {
			if c := squash(a.Country); c != "" {
				out.Country = c
				break
			}
		}
	}
	if out.Country == "" && len(e.Nationalities) > 0 {
		out.Country = squash(e.Nationalities[0])
	}

	isVessel := strings.EqualFold(out.Type, "Vessel")
	isAircraft := strings.EqualFold(out.Type, "Aircraft")

	for _, id := range e.IDs {
		num := squash(id.Number)
		if num == "" {
			continue
		}
		switch id.Type {
		case "Vessel Registration Identification":
			// Only a VESSEL's registration is a hull number — see the company
			// number trap in the header. The prefixed form is taken as OFAC
			// wrote it; a bare seven digits is taken only if the check digit
			// agrees, because the same field also holds "15411" and
			// "RS 150443", which are something else.
			if !isVessel || out.IMO != 0 {
				continue
			}
			if m := imoInText.FindStringSubmatch(num); m != nil {
				out.IMO, _ = strconv.Atoi(m[1])
			} else if bareDigits.MatchString(num) {
				if n, _ := strconv.Atoi(num); validIMO(n) {
					out.IMO = n
				}
			}
		case "MMSI":
			if isVessel && out.MMSI == 0 {
				if n, err := strconv.ParseUint(num, 10, 32); err == nil && n >= 100000000 && n <= 999999999 {
					out.MMSI = uint32(n)
				}
			}
		case "Aircraft Tail Number":
			if isAircraft && out.Registration == "" {
				out.Registration = num
			}
		case "Previous Aircraft Tail Number":
			if isAircraft {
				out.Aliases = append(out.Aliases, num)
			}
		case "Aircraft Mode S Transponder Code":
			if isAircraft && out.ICAOHex == "" {
				if h := normICAOHex(num); h != "" {
					out.ICAOHex = h
				}
			}
		case "Aircraft Model":
			if isAircraft && out.Model == "" {
				out.Model = num
			}
		case "Aircraft Operator":
			if isAircraft && out.Operator == "" {
				out.Operator = num
			}
		case "Aircraft Manufacturer's Serial Number (MSN)":
			if isAircraft && out.MSN == "" {
				out.MSN = num
			}
		}
	}

	// OFAC names an aircraft by its registration. Where the tail-number id is
	// absent the name is the only place the registration exists, and it is
	// taken UNLESS the name is a serial ("MSN 391"): those either carried a
	// tail-number id, handled above, or have no current registration at all.
	if isAircraft && out.Registration == "" && !strings.HasPrefix(strings.ToUpper(out.Name), "MSN ") {
		out.Registration = out.Name
	}
	return out
}

// MatchIMO finds a designated vessel by hull number. IMO is the only vessel
// key trusted to publish a match — see vessels.go. Nil when not listed.
func (s *ScreeningList) MatchIMO(imo int) *ScreenedEntity {
	if imo == 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byIMO[imo]
}

// MatchMMSI finds a designated vessel by the identity AIS actually broadcasts
// in every position report. It is weaker than an IMO match — the MMSI changes
// when a ship reflags, which is routine for this population — so a caller
// should label it as such rather than as the IMO claim. Nil when not listed.
func (s *ScreeningList) MatchMMSI(mmsi uint32) *ScreenedEntity {
	if mmsi == 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byMMSI[mmsi]
}

// MatchAircraft finds a designated aircraft by ICAO hex first, then by
// registration, and reports which key matched: "icao_hex", "registration",
// or "" with a nil entity. Either argument may be empty.
//
// The hex is what the aircraft itself transmits; the registration is what the
// feeder looked up from that hex. Both are the aircraft's CURRENT identity
// rather than a permanent one, which is why the basis is returned — a caller
// should publish it beside the match so a reader can weigh it.
func (s *ScreeningList) MatchAircraft(reg, icaoHex string) (*ScreenedEntity, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if h := normICAOHex(icaoHex); h != "" {
		if e, ok := s.byHex[h]; ok {
			return e, "icao_hex"
		}
	}
	if k := normAircraftReg(reg); k != "" {
		if e, ok := s.byReg[k]; ok {
			return e, "registration"
		}
	}
	return nil, ""
}

// Loaded reports whether the index has anything in it yet.
func (s *ScreeningList) Loaded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entities) > 0
}

// Count returns entities per source list, keyed by short code, and the total.
func (s *ScreeningList) Count() (perList map[string]int, total int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	perList = make(map[string]int, len(s.perList))
	for k, v := range s.perList {
		perList[k] = v
		total += v
	}
	return perList, total
}

// Coverage returns how many entities carry each matchable key — the figures
// that say what the index can actually do, as opposed to how big it is.
func (s *ScreeningList) Coverage() (vesselsIMO, vesselsMMSI, aircraftReg, aircraftHex int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byIMO), len(s.byMMSI), len(s.byReg), len(s.byHex)
}

// normAircraftReg makes "EP-GOL", "EPGOL" and "ep-gol " compare equal.
// Registrations are hyphenated by convention but not by every feeder.
var regNoise = regexp.MustCompile(`[^A-Z0-9]+`)

func normAircraftReg(s string) string {
	up := regNoise.ReplaceAllString(strings.ToUpper(strings.TrimSpace(s)), "")
	// Two characters is a country prefix with nothing after it.
	if len(up) < 3 {
		return ""
	}
	return up
}

// normICAOHex accepts exactly six hex digits, upper-cased. ADS-B feeders
// prefix a non-ICAO (TIS-B or synthetic) address with "~"; that is not an
// aircraft identity and must not be looked up.
var hex6 = regexp.MustCompile(`^[0-9A-F]{6}$`)

func normICAOHex(s string) string {
	up := strings.ToUpper(strings.TrimSpace(s))
	if !hex6.MatchString(up) {
		return ""
	}
	return up
}

// ONE SCREENING LIST FOR THE PROCESS, loaded once and consulted by three layers.
//
// Vessels, military aircraft and civil aircraft all join against the same
// 34 MB download, and each pulling its own copy would triple the cost of a
// list that changes once a day. The same shape as the shared geocoder: a
// package-level instance, and a loader that retries rather than a Once that
// spends itself on the first transient failure — the sanctions join learned
// that the hard way when one timed-out read disabled the feature for the life
// of the process.
var (
	sharedScreening     *ScreeningList
	sharedScreeningOnce sync.Once
	sharedScreeningMu   sync.Mutex
	sharedScreeningBusy bool
	sharedScreeningTry  time.Time
)

// Retry floor after a failed load. Long enough not to hammer a slow endpoint
// that has previously hung outright, short enough that a process started
// during a blip is not crippled for the rest of its life.
const screeningRetryAfter = 10 * time.Minute

// SharedScreening returns the process-wide list, kicking off a background load
// if one is not already running or recently failed. It NEVER blocks: a caller
// that finds nothing loaded simply matches nothing and draws unannotated,
// which is the right failure — a missing annotation, not a missing layer.
func SharedScreening(log *slog.Logger) *ScreeningList {
	sharedScreeningOnce.Do(func() { sharedScreening = NewScreeningList() })
	s := sharedScreening

	sharedScreeningMu.Lock()
	if s.Loaded() || sharedScreeningBusy || time.Since(sharedScreeningTry) < screeningRetryAfter {
		sharedScreeningMu.Unlock()
		return s
	}
	sharedScreeningBusy = true
	sharedScreeningTry = time.Now()
	sharedScreeningMu.Unlock()

	go func() {
		defer func() {
			sharedScreeningMu.Lock()
			sharedScreeningBusy = false
			sharedScreeningMu.Unlock()
		}()
		if err := s.Refresh(context.Background()); err != nil {
			if log != nil {
				log.Warn("screening list unavailable; vessels and aircraft draw unflagged until the next try",
					"err", err, "retry_in", screeningRetryAfter)
			}
			return
		}
		if log != nil {
			per, total := s.Count()
			vIMO, vMMSI, aReg, aHex := s.Coverage()
			log.Info("screening list loaded", "entities", total, "lists", len(per),
				"vessels_imo", vIMO, "vessels_mmsi", vMMSI, "aircraft_reg", aReg, "aircraft_hex", aHex)
		}
	}()
	return s
}

// screeningProps is what a matched mark publishes, identically across the
// vessel and aircraft layers, so a reader learns one vocabulary.
//
// EVERY MATCH SAYS WHICH LIST AND ON WHAT BASIS. "Subject to a licence
// requirement" on the BIS Entity List is not "sanctioned", and a match on a
// re-assignable identifier is not a match on a permanent one — an IMO is
// welded to the hull, an MMSI changes on reflagging, a registration changes
// on re-registration. The basis is published so the reader can weigh it.
func screeningProps(e *ScreenedEntity, basis string) map[string]any {
	out := map[string]any{
		"screened":        true,
		"screening_list":  e.SourceList,
		"screening_name":  e.Source,
		"screening_basis": basis,
		"screened_as":     e.Name,
	}
	if len(e.Programs) > 0 {
		out["screening_programs"] = e.Programs
	}
	if e.Country != "" {
		out["screening_country"] = e.Country
	}
	if e.Owner != "" {
		out["screening_owner"] = e.Owner
	}
	if e.Operator != "" {
		out["screening_operator"] = e.Operator
	}
	if len(e.Aliases) > 0 {
		out["screening_aliases"] = e.Aliases
	}
	if e.Remarks != "" {
		out["screening_remarks"] = e.Remarks
	}
	return out
}
