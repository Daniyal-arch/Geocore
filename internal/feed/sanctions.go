package feed

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sanctioned vessels — the OFAC list, indexed so the AIS layer can recognise one.
//
// THIS SOURCE DRAWS NOTHING. It has no coordinates and never will: a sanctions
// designation is a fact about a ship, not a place. What it produces is an
// INDEX, and the value appears on a layer that already exists — a vessel
// broadcasting its position over AIS is matched against this list and says so.
//
// WHY THAT JOIN IS WORTH THE TROUBLE
// Both halves are public and neither is interesting alone. A sanctions list is
// a spreadsheet; an AIS feed is nine thousand anonymous dots. Together they
// answer a question people pay for: which designated tankers are moving right
// now, and where. The shadow fleet moving Russian and Iranian crude is exactly
// this population, and it is visible in open data the whole time.
//
// RENAMING IS THE EVASION, WHICH IS WHY THE ALIASES MATTER
// A designated ship is routinely re-registered under a new name and flag. OFAC
// records the old names in akaList, so matching on the CURRENT name alone
// misses precisely the ships trying hardest not to be found. The IMO number
// does not change with a rename — it is welded to the hull for life — so it is
// the reliable key, and names are a fallback for entries OFAC has not given an
// IMO for.
//
// US DESIGNATIONS ONLY. The EU, UK and UN maintain separate lists;
// OpenSanctions consolidates ninety-five of them and is the upgrade path when
// this proves its worth. Saying "sanctioned" without saying by whom would be
// the kind of unattributed claim this project does not make, so every match
// carries the programme that designated it.
const ofacSDNURL = "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/SDN.XML"

const (
	sanctionsCacheFile = "ofac-vessels.json"
	// OFAC publishes changes on business days. A day is fresh enough, and the
	// file is seven megabytes — re-pulling it hourly would be rude.
	sanctionsCacheTTL = 20 * time.Hour
)

// SanctionedVessel is one designated ship, flattened to what a match needs.
type SanctionedVessel struct {
	Name     string   `json:"name"`
	IMO      int      `json:"imo,omitempty"`
	CallSign string   `json:"call_sign,omitempty"`
	Type     string   `json:"type,omitempty"`
	Flag     string   `json:"flag,omitempty"`
	Owner    string   `json:"owner,omitempty"`
	Programs []string `json:"programs,omitempty"`
	// AKA holds former and alternate names. See the rename note above.
	AKA []string `json:"aka,omitempty"`
}

// SanctionsList is the index itself: safe to share, refreshed on its own clock.
type SanctionsList struct {
	client *http.Client

	mu       sync.RWMutex
	byIMO    map[int]*SanctionedVessel
	byName   map[string]*SanctionedVessel
	loadedAt time.Time
	vessels  []SanctionedVessel
}

func NewSanctionsList() *SanctionsList {
	return &SanctionsList{
		// TEN MINUTES, FOR ONE REQUEST, DELIBERATELY.
		//
		// http.Client.Timeout covers the whole exchange INCLUDING the body
		// read, and this body is 22 MB. Two minutes was ample in isolation —
		// the first live test pulled it in 33 seconds — and failed on the real
		// server, which starts fifty-eight pollers at once and had read 86 KB
		// when the clock ran out. A timeout that only holds when nothing else
		// is happening is not a timeout, it is a race.
		client: NewClient(10 * time.Minute),
		byIMO:  map[int]*SanctionedVessel{},
		byName: map[string]*SanctionedVessel{},
	}
}

// -- the OFAC XML ------------------------------------------------------------
//
// Go's encoding/xml matches on LOCAL NAME when the struct tag carries no
// namespace, which is what saves us here: the document declares a default
// namespace of http://tempuri.org/sdnList.xsd and spelling that out in every
// tag would be noise.

type sdnList struct {
	Entries []sdnEntry `xml:"sdnEntry"`
}

type sdnEntry struct {
	UID      int      `xml:"uid"`
	LastName string   `xml:"lastName"`
	SDNType  string   `xml:"sdnType"`
	Programs []string `xml:"programList>program"`
	IDs      []struct {
		Type   string `xml:"idType"`
		Number string `xml:"idNumber"`
	} `xml:"idList>id"`
	AKAs []struct {
		LastName string `xml:"lastName"`
		Type     string `xml:"type"`
	} `xml:"akaList>aka"`
	Vessel struct {
		CallSign string `xml:"callSign"`
		Type     string `xml:"vesselType"`
		Flag     string `xml:"vesselFlag"`
		Owner    string `xml:"vesselOwner"`
	} `xml:"vesselInfo"`
}

// The IMO arrives as free text inside an id number: "IMO 7406784". It is not
// always alone in the field, so it is extracted rather than trimmed.
var imoInText = regexp.MustCompile(`(?i)\bIMO\s*([0-9]{7})\b`)

// Refresh reloads the list if the cached copy has aged out.
func (s *SanctionsList) Refresh(ctx context.Context) error {
	var vessels []SanctionedVessel

	err := cachedJSON("sanctions", sanctionsCacheFile, sanctionsCacheTTL, func() ([]byte, error) {
		// The published URL answers 302 to a storage host; Go's client follows
		// redirects by default, unlike curl, so nothing special is needed.
		b, err := getBody(ctx, s.client, ofacSDNURL, nil)
		if err != nil {
			return nil, fmt.Errorf("ofac: %w", err)
		}
		var doc sdnList
		if err := xml.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("ofac: parse: %w", err)
		}
		out := make([]SanctionedVessel, 0, 256)
		for _, e := range doc.Entries {
			if !strings.EqualFold(strings.TrimSpace(e.SDNType), "Vessel") {
				continue
			}
			v := SanctionedVessel{
				Name:     squash(e.LastName),
				CallSign: squash(e.Vessel.CallSign),
				Type:     squash(e.Vessel.Type),
				Flag:     squash(e.Vessel.Flag),
				Owner:    squash(e.Vessel.Owner),
				Programs: e.Programs,
			}
			for _, id := range e.IDs {
				if m := imoInText.FindStringSubmatch(id.Number); m != nil {
					if n, err := strconv.Atoi(m[1]); err == nil {
						v.IMO = n
						break
					}
				}
			}
			for _, a := range e.AKAs {
				if n := squash(a.LastName); n != "" {
					v.AKA = append(v.AKA, n)
				}
			}
			if v.Name == "" && v.IMO == 0 {
				continue
			}
			out = append(out, v)
		}
		if len(out) == 0 {
			// The cache-through helper refuses to store anything that did not
			// decode; this is the same rule one level up. A parse that yields
			// no vessels means the schema moved, and caching that would hide it.
			return nil, fmt.Errorf("ofac: parsed 0 vessels from %d entries", len(doc.Entries))
		}
		return json.Marshal(out)
	}, &vessels)
	if err != nil {
		return err
	}

	byIMO := make(map[int]*SanctionedVessel, len(vessels))
	byName := make(map[string]*SanctionedVessel, len(vessels)*2)
	for i := range vessels {
		v := &vessels[i]
		if v.IMO != 0 {
			byIMO[v.IMO] = v
		}
		if k := normVesselName(v.Name); k != "" {
			byName[k] = v
		}
		for _, a := range v.AKA {
			if k := normVesselName(a); k != "" {
				// Never let an alias displace a current name: a ship still
				// sailing as X matters more than one that used to be called X.
				if _, taken := byName[k]; !taken {
					byName[k] = v
				}
			}
		}
	}

	s.mu.Lock()
	s.vessels = vessels
	s.byIMO = byIMO
	s.byName = byName
	s.loadedAt = time.Now()
	s.mu.Unlock()
	return nil
}

// Match finds a designated vessel by IMO first, then by name.
//
// IMO IS TRUSTED AND A NAME IS NOT, and the returned bool says which was used.
// An IMO number is unique and permanent; a vessel name is neither — there are
// several ships called ATLANTIC and one of them is designated. So a name match
// is published as a possible match for a reader to judge, never as a fact.
func (s *SanctionsList) Match(imo int, name string) (*SanctionedVessel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if imo != 0 {
		if v, ok := s.byIMO[imo]; ok {
			return v, true
		}
	}
	if k := normVesselName(name); k != "" {
		if v, ok := s.byName[k]; ok {
			return v, false
		}
	}
	return nil, false
}

// Loaded reports whether the index has anything in it yet.
func (s *SanctionsList) Loaded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.vessels) > 0
}

// Count returns how many designated vessels are indexed, and how many of those
// carry an IMO number — the second figure is the one that matters, because
// only those can be matched with confidence.
func (s *SanctionsList) Count() (total, withIMO int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, v := range s.vessels {
		total++
		if v.IMO != 0 {
			withIMO++
		}
	}
	return
}

// normVesselName makes two spellings of one ship compare equal.
//
// AIS names arrive padded, upper-cased and sometimes carrying the "M/V" or
// "M/T" prefix a crew typed in; OFAC's are clean upper case. Punctuation
// differs freely between the two.
var vesselNoise = regexp.MustCompile(`[^A-Z0-9]+`)

func normVesselName(s string) string {
	up := strings.ToUpper(strings.TrimSpace(s))
	for _, p := range []string{"M/V ", "M/T ", "MV ", "MT ", "M.V. ", "M.T. "} {
		up = strings.TrimPrefix(up, p)
	}
	up = vesselNoise.ReplaceAllString(up, "")
	// A one- or two-character residue is not a name, it is noise that would
	// collide with everything.
	if len(up) < 3 {
		return ""
	}
	return up
}
