package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// AISStream — live vessel positions from the global AIS network.
//
// THIS SOURCE IS PUSHED, NOT POLLED, AND THAT IS THE INTERESTING PART.
// Every other feed answers a question when asked. AIS is a firehose: a socket
// that stays open and delivers position reports as ships transmit them, several
// hundred per minute. There is nothing to poll.
//
// Rather than bend the poller into supporting streams, the stream is adapted to
// the poller's contract. A background goroutine owns the socket and keeps a map
// of the latest position per vessel; Fetch simply returns a snapshot of that
// map. From the poller's point of view this is an ordinary source that happens
// to answer instantly, and NOTHING in the polling machinery changed.
//
// The socket is started through the optional Starter interface, so it gets the
// process-lifetime context rather than a 30-second poll deadline.
//
// NEEDS A FREE KEY: https://aisstream.io
const aisStreamURL = "wss://stream.aisstream.io/v0/stream"

const (
	// A vessel unheard from for this long is dropped. AIS transmits every few
	// seconds under way and every few minutes at anchor, so twenty minutes of
	// silence means out of receiver range, not stationary.
	vesselTTL = 20 * time.Minute

	// Hard ceiling on tracked vessels. The global feed can carry tens of
	// thousands, and an unbounded map is a slow memory leak that only shows up
	// after hours of uptime. When full, the least recently heard are dropped.
	maxVessels = 9000

	// AIS "not available" sentinels. These are REAL VALUES in the stream, not
	// errors, and treating them as data is how ships end up pointing in
	// impossible directions at impossible speeds.
	aisHeadingUnavailable = 511   // degrees
	aisCourseUnavailable  = 360.0 // degrees
	aisSpeedUnavailable   = 102.3 // knots
)

type vessel struct {
	mmsi     uint32
	name     string
	lat, lon float64
	cog      float64 // course over ground, degrees; -1 when unavailable
	heading  int     // true heading, degrees; -1 when unavailable
	sog      float64 // speed over ground, knots; -1 when unavailable
	navStat  int
	seen     time.Time

	// From ShipStaticData, a DIFFERENT AIS message on a different cadence.
	// Positions arrive every few seconds; static data every six minutes. A
	// vessel therefore has a position long before it has a type, and these
	// fields stay zero until its first static broadcast is heard.
	shipType    int
	callSign    string
	destination string
	lengthM     int
	// THE IMO NUMBER, which AIS has been sending all along and this file threw
	// away. Unlike the MMSI — which is reassigned when a ship changes flag, and
	// changing flag is exactly what an evading vessel does — the IMO is issued
	// once and stays with the hull for its life. That permanence is what makes
	// it the key the sanctions index can be trusted against.
	imo int
}

type Vessels struct {
	key string
	log *slog.Logger

	// THE SANCTIONS INDEX, consulted as points are built.
	//
	// It lives here rather than being its own layer because a designation has
	// no position: it is a fact about a hull, and the only place it can be
	// drawn is on the hull's own mark. See sanctions.go.
	sanctions *SanctionsList
	// Guards the loader: one attempt in flight at a time, and a floor on how
	// often a failed attempt is retried. See loadSanctions.
	sanctionsMu   sync.Mutex
	sanctionsBusy bool
	sanctionsTry  time.Time

	mu      sync.RWMutex
	ships   map[uint32]*vessel
	lastErr error
	frames  uint64
}

// NewVessels returns nil without a key — see the note on Registry.Add about why
// the return type is Source and not *Vessels.
func NewVessels(key string, log *slog.Logger) Source {
	if key == "" {
		return nil
	}
	return &Vessels{
		key:       key,
		log:       log.With("source", "ais_vessels"),
		ships:     make(map[uint32]*vessel, 4096),
		sanctions: NewSanctionsList(),
	}
}

func (v *Vessels) Name() string { return "ais_vessels" }

// How often the poller takes a SNAPSHOT — not how often data arrives. Positions
// update continuously in the background; this is just the shutter speed.
func (v *Vessels) Interval() time.Duration { return 15 * time.Second }

// Start satisfies the optional Starter interface. Runs until ctx is cancelled.
func (v *Vessels) Start(ctx context.Context) {
	go v.run(ctx)
}

// run keeps a socket open for the life of the process.
//
// Reconnects with capped exponential backoff. A stream that drops at 3 a.m. and
// never comes back is the characteristic failure of long-lived socket code, and
// the whole layer would silently empty out twenty minutes later as the TTL
// expired every vessel.
func (v *Vessels) run(ctx context.Context) {
	backoff := time.Second

	for ctx.Err() == nil {
		err := v.stream(ctx)
		if ctx.Err() != nil {
			return
		}

		v.mu.Lock()
		v.lastErr = err
		v.mu.Unlock()
		v.log.Warn("ais stream dropped, reconnecting", "err", err, "in", backoff)

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 2*time.Minute {
			backoff *= 2
		}
	}
}

type aisFrame struct {
	MessageType string `json:"MessageType"`
	Message     struct {
		PositionReport struct {
			UserID             uint32  `json:"UserID"`
			Latitude           float64 `json:"Latitude"`
			Longitude          float64 `json:"Longitude"`
			Cog                float64 `json:"Cog"`
			Sog                float64 `json:"Sog"`
			TrueHeading        int     `json:"TrueHeading"`
			NavigationalStatus int     `json:"NavigationalStatus"`
			Valid              bool    `json:"Valid"`
		} `json:"PositionReport"`
		ShipStaticData struct {
			UserID      uint32 `json:"UserID"`
			Name        string `json:"Name"`
			CallSign    string `json:"CallSign"`
			Destination string `json:"Destination"`
			ImoNumber   int    `json:"ImoNumber"`
			Type        int    `json:"Type"`
			Dimension   struct {
				A int `json:"A"`
				B int `json:"B"`
				C int `json:"C"`
				D int `json:"D"`
			} `json:"Dimension"`
			Valid bool `json:"Valid"`
		} `json:"ShipStaticData"`
	} `json:"Message"`
	MetaData struct {
		MMSI     uint32 `json:"MMSI"`
		ShipName string `json:"ShipName"`
		TimeUTC  string `json:"time_utc"`
	} `json:"MetaData"`
	Error string `json:"error"`
}

func (v *Vessels) stream(ctx context.Context) error {
	// No timeout on this context: the whole point is that it stays open.
	c, _, err := websocket.Dial(ctx, aisStreamURL, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer c.CloseNow()

	// Frames are small, but an unbounded read limit on a public socket is a
	// denial-of-service invitation.
	c.SetReadLimit(1 << 20)

	sub := map[string]any{
		"APIKey": v.key,
		// Whole world. AISStream requires at least one bounding box.
		"BoundingBoxes": [][][]float64{{{-90, -180}, {90, 180}}},
		// BOTH message types. Position tells you where a ship is; static data
		// tells you WHAT IT IS — type, call sign, destination, hull dimensions —
		// and they are separate AIS messages on very different cadences.
		"FilterMessageTypes": []string{"PositionReport", "ShipStaticData"},
	}
	payload, err := json.Marshal(sub)
	if err != nil {
		return fmt.Errorf("marshal subscription: %w", err)
	}

	writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = c.Write(writeCtx, websocket.MessageText, payload)
	cancel()
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	v.log.Info("ais stream connected")

	lastSweep := time.Now()

	for {
		// A read deadline, not a total deadline. A healthy global feed delivers
		// several frames a second; a minute of silence means the socket is dead
		// in a way that will never surface as an error on its own.
		readCtx, cancelRead := context.WithTimeout(ctx, 60*time.Second)
		_, data, err := c.Read(readCtx)
		cancelRead()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		var f aisFrame
		if err := json.Unmarshal(data, &f); err != nil {
			continue // one bad frame is not worth dropping the connection
		}
		if f.Error != "" {
			return fmt.Errorf("server: %s", f.Error)
		}
		// STATIC DATA MERGES INTO AN EXISTING VESSEL, it does not create one.
		// A ship whose type we know but whose position we have never heard
		// cannot be drawn, and inventing a position for it is worse than
		// omitting it.
		if f.MessageType == "ShipStaticData" {
			sd := f.Message.ShipStaticData
			mmsi := sd.UserID
			if mmsi == 0 {
				mmsi = f.MetaData.MMSI
			}
			if mmsi == 0 || !sd.Valid {
				continue
			}
			v.mu.Lock()
			if existing, ok := v.ships[mmsi]; ok {
				existing.shipType = sd.Type
				existing.imo = sd.ImoNumber
				existing.callSign = strings.TrimSpace(sd.CallSign)
				existing.destination = strings.TrimSpace(sd.Destination)
				// Dimension A+B is bow-to-stern: the overall length in metres.
				existing.lengthM = sd.Dimension.A + sd.Dimension.B
				if existing.name == "" {
					existing.name = strings.TrimSpace(sd.Name)
				}
			}
			v.mu.Unlock()
			continue
		}

		// The first frame back is a SubscriptionConfirmation, not a position.
		if f.MessageType != "PositionReport" {
			continue
		}

		p := f.Message.PositionReport
		if !p.Valid {
			continue
		}
		// Out-of-range coordinates are AIS's own "unavailable" encoding.
		if p.Latitude < -90 || p.Latitude > 90 || p.Longitude < -180 || p.Longitude > 180 {
			continue
		}

		mmsi := p.UserID
		if mmsi == 0 {
			mmsi = f.MetaData.MMSI
		}
		if mmsi == 0 {
			continue
		}

		sh := &vessel{
			mmsi: mmsi,
			// Ship names arrive padded to a fixed AIS field width:
			// "M V WILLIAM INGLIS  ". Untrimmed they render with trailing gaps
			// and compare unequal to themselves.
			name:    strings.TrimSpace(f.MetaData.ShipName),
			lat:     p.Latitude,
			lon:     p.Longitude,
			cog:     -1,
			heading: -1,
			sog:     -1,
			navStat: p.NavigationalStatus,
			seen:    aisTime(f.MetaData.TimeUTC),
		}
		if p.Cog < aisCourseUnavailable {
			sh.cog = p.Cog
		}
		if p.TrueHeading != aisHeadingUnavailable && p.TrueHeading >= 0 && p.TrueHeading < 360 {
			sh.heading = p.TrueHeading
		}
		if p.Sog < aisSpeedUnavailable {
			sh.sog = p.Sog
		}

		v.mu.Lock()
		// CARRY THE STATIC FIELDS FORWARD. A position report arrives every few
		// seconds and carries none of them; replacing the record wholesale would
		// erase the ship's type moments after learning it, and it would only
		// come back on the next six-minute static broadcast.
		if prev, ok := v.ships[mmsi]; ok {
			sh.shipType = prev.shipType
			sh.callSign = prev.callSign
			sh.destination = prev.destination
			sh.lengthM = prev.lengthM
			if sh.name == "" {
				sh.name = prev.name
			}
		}
		v.ships[mmsi] = sh
		v.frames++
		if time.Since(lastSweep) > time.Minute {
			v.evictLocked()
			lastSweep = time.Now()
		}
		v.mu.Unlock()
	}
}

// evictLocked drops stale vessels, then the oldest if still over the ceiling.
// Caller holds the write lock.
func (v *Vessels) evictLocked() {
	cutoff := time.Now().Add(-vesselTTL)
	for k, s := range v.ships {
		if s.seen.Before(cutoff) {
			delete(v.ships, k)
		}
	}
	if len(v.ships) <= maxVessels {
		return
	}

	type kv struct {
		k uint32
		t time.Time
	}
	all := make([]kv, 0, len(v.ships))
	for k, s := range v.ships {
		all = append(all, kv{k, s.seen})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for _, e := range all[:len(all)-maxVessels] {
		delete(v.ships, e.k)
	}
}

// aisTime parses AISStream's timestamp.
//
// NOT RFC 3339. It arrives as "2026-09-06 10:49:46.92407454 +0000 UTC" — Go's
// own time.String() format, echoed by their server. time.RFC3339 rejects it, and
// falling back to "now" for every vessel would make the TTL sweep meaningless
// because nothing would ever look stale.
func aisTime(s string) time.Time {
	if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Now().UTC()
}

// How long to wait before trying the sanctions list again after a failure.
//
// Long enough not to hammer a 22 MB download, short enough that a process
// which started during a network blip is not crippled for the rest of its
// life.
const sanctionsRetryAfter = 10 * time.Minute

// loadSanctions brings the index up, in the background, and KEEPS TRYING.
//
// This was a sync.Once, and that was wrong in a way that only showed on the
// real server: the first attempt timed out reading the body, the Once was
// spent, and every vessel drew unflagged for the rest of the process — a
// permanent loss of the feature caused by one transient failure. A Once is for
// work that cannot fail. This can, so it retries.
//
// Never blocks Fetch, which is documented as performing no I/O.
func (v *Vessels) loadSanctions() {
	v.sanctionsMu.Lock()
	if v.sanctions == nil || v.sanctions.Loaded() || v.sanctionsBusy ||
		time.Since(v.sanctionsTry) < sanctionsRetryAfter {
		v.sanctionsMu.Unlock()
		return
	}
	v.sanctionsBusy = true
	v.sanctionsTry = time.Now()
	v.sanctionsMu.Unlock()

	go func() {
		defer func() {
			v.sanctionsMu.Lock()
			v.sanctionsBusy = false
			v.sanctionsMu.Unlock()
		}()
		if err := v.sanctions.Refresh(context.Background()); err != nil {
			v.log.Warn("sanctions list unavailable; vessels draw unflagged until the next try",
				"err", err, "retry_in", sanctionsRetryAfter)
			return
		}
		total, withIMO := v.sanctions.Count()
		v.log.Info("sanctions list loaded", "vessels", total, "with_imo", withIMO)
	}()
}

// Fetch returns a snapshot of the current fleet. It performs no I/O.
func (v *Vessels) Fetch(ctx context.Context) ([]Point, error) {
	// THE SANCTIONS LIST LOADS ONCE, IN THE BACKGROUND, AND NEVER BLOCKS THIS.
	//
	// Fetch is called every fifteen seconds and is documented as performing no
	// I/O — it is a snapshot of memory the stream is filling. The OFAC file is
	// twenty-two megabytes decompressed and takes half a minute on a cold
	// start, so loading it inline would stall the vessel layer for its first
	// poll and break that promise.
	//
	// Started in a goroutine instead, with its own lifetime: until it lands,
	// Match simply finds nothing and vessels draw unannotated, which is the
	// right failure — an unflagged ship is a missing annotation, whereas a
	// blocked layer is a missing layer. The list is cached for twenty hours,
	// so this is slow exactly once.
	v.loadSanctions()

	v.mu.RLock()
	defer v.mu.RUnlock()

	if len(v.ships) == 0 {
		if v.lastErr != nil {
			return nil, fmt.Errorf("vessels: stream down: %w", v.lastErr)
		}
		// Connected but nothing has arrived yet — genuinely empty, not broken.
		return []Point{}, nil
	}

	cutoff := time.Now().Add(-vesselTTL)
	points := make([]Point, 0, len(v.ships))

	for _, s := range v.ships {
		if s.seen.Before(cutoff) {
			continue
		}

		props := map[string]any{
			"mmsi": s.mmsi,
		}
		if s.sog >= 0 {
			props["speed_kt"] = s.sog
		}
		if s.cog >= 0 {
			props["course"] = s.cog
		}
		if s.heading >= 0 {
			props["heading"] = s.heading
		}
		if st, ok := aisNavStatus[s.navStat]; ok {
			props["status"] = st
		}
		if s.shipType > 0 {
			props["ship_type"] = aisShipCategory(s.shipType)
			props["ship_type_code"] = s.shipType
		}
		if s.callSign != "" {
			props["call_sign"] = s.callSign
		}
		if s.destination != "" {
			props["destination"] = s.destination
		}
		if s.lengthM > 0 {
			props["length_m"] = s.lengthM
		}
		if s.imo > 0 {
			props["imo"] = s.imo
		}

		name := s.name
		if name == "" {
			name = fmt.Sprintf("MMSI %d", s.mmsi)
		}

		// THE JOIN. Both halves were already public and neither is worth much
		// alone: a sanctions list is a spreadsheet, and an AIS feed is nine
		// thousand anonymous dots. Together they say which designated ships are
		// moving, and where.
		//
		// BY IMO NUMBER ONLY. Names were tried and the data settled it.
		//
		// The first version also matched on vessel name, on the reasoning that
		// OFAC records former names and renaming is how a designated ship
		// hides. Measured against a live stream of 6,738 vessels that produced
		// 135 "sanctioned" marks and not one of them was real:
		//
		//   - 69 of the 135 sat on names carried by MORE THAN ONE vessel at the
		//     same moment — eight live TRITONs, five MARIAs, four HYDRAs, four
		//     ATLASes. OFAC designated at most one of each, so most of those
		//     were provably the wrong hull.
		//   - Ship type corroborated ZERO of them and contradicted eleven: no
		//     name match was a tanker where OFAC listed a tanker.
		//
		// Ships are named from a small pool of myth and astronomy, so a name
		// collision is the normal case rather than the exception. An IMO number
		// is unique and is welded to the hull for life, which is exactly why it
		// is the only key this claim rests on.
		//
		// The name index is still built and still tested — it is what would let
		// a future version corroborate a rename against flag and tonnage — but
		// nothing is published on its evidence alone. Zero honest marks beat
		// 135 false ones.
		if hit, exact := v.sanctions.Match(s.imo, s.name); hit != nil && exact {
			props["sanctioned"] = true
			// Always true now that only IMO matches are published. Kept so the
			// client never has to assume how the match was made.
			props["sanctioned_exact"] = exact
			props["sanction_basis"] = "IMO number broadcast by the vessel matches an OFAC designation"
			props["sanction_programs"] = hit.Programs
			props["sanction_match"] = map[string]any{
				"name": hit.Name,
				"imo":  hit.IMO,
				"flag": hit.Flag,
				"type": hit.Type,
			}
			if hit.Owner != "" {
				props["sanction_owner"] = hit.Owner
			}
			// Former names are the evasion: a designated ship is re-registered
			// under a new one. Showing them is how a reader sees that the
			// vessel calling itself X today was Y when it was listed.
			if len(hit.AKA) > 0 {
				props["sanction_aka"] = hit.AKA
			}
			name = "⚠ " + name
		}

		points = append(points, Point{
			ID:    fmt.Sprintf("ais-%d", s.mmsi),
			Lat:   s.lat,
			Lon:   s.lon,
			Label: name,
			Time:  s.seen,
			Props: props,
		})
	}

	return points, nil
}

// aisNavStatus maps the navigational status code to words. Only the codes that
// mean something to a reader are listed; the rest are omitted rather than shown
// as a bare number.
var aisNavStatus = map[int]string{
	0: "under way (engine)",
	1: "at anchor",
	2: "not under command",
	3: "restricted manoeuvrability",
	4: "constrained by draught",
	5: "moored",
	6: "aground",
	7: "fishing",
	8: "under way (sailing)",
}

// aisShipCategory folds the AIS ship-type code into something a person reads.
//
// The codes are BANDED, not enumerated: 70-79 are all cargo variants, 80-89 all
// tankers, differing only in what hazardous cargo they declare. Rendering the
// raw number would show "71" where "cargo" is the whole of the useful content,
// and there are ninety-nine of them.
func aisShipCategory(code int) string {
	switch {
	case code == 30:
		return "fishing"
	case code == 31 || code == 32 || code == 52:
		return "tug"
	case code == 35:
		return "military"
	case code == 55:
		return "law enforcement"
	case code == 51:
		return "search and rescue"
	case code == 36 || code == 37:
		return "pleasure"
	case code >= 40 && code <= 49:
		return "high-speed craft"
	case code == 50 || code == 53:
		return "port service"
	case code >= 60 && code <= 69:
		return "passenger"
	case code >= 70 && code <= 79:
		return "cargo"
	case code >= 80 && code <= 89:
		return "tanker"
	}
	return "other"
}
