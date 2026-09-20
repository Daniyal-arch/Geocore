package feed

import (
	"bufio"
	"compress/bzip2"
	"compress/gzip"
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

// ASRankIndex — who an Autonomous System depends on to reach the rest of
// the internet, and whose it is.
//
// An IODA outage, a datacenter or a submarine cable landing all name an ASN
// somewhere in their record, and an ASN by itself is an opaque number. This
// index, built from CAIDA's AS-relationships and AS-organizations
// datasets, turns that number into a country, an organisation name, and —
// the useful part — the list of networks it PAYS TO REACH THE INTERNET
// THROUGH. An AS whose only providers are registered in one foreign
// country has a real, structural dependency on that country for
// reachability; a Tier-1 network with no providers at all, only peers and
// customers, is close to the top of the tree everyone else hangs off.
//
// # THE TWO SOURCE FILES
//
// CAIDA publishes both monthly, both keyless:
//
//   - as-relationships/serial-1/YYYYMMDD.as-rel.txt.bz2 — one line per
//     ordered AS pair, `as1|as2|rel`, where rel -1 means as1 is a PROVIDER
//     of as2 (as2 pays as1, or is otherwise beneath it) and rel 0 means
//     they PEER as equals. ~526,000 relationship lines as of this build,
//     under 2 MB compressed.
//   - as-organizations/YYYYMMDD.as-org2info.txt.gz — ONE FILE, TWO SECTIONS,
//     switched by a second `#format:` comment line partway through: the
//     first section is `org_id|changed|org_name|country|source`, the
//     second (found at line 98167 in this build, not a fixed offset) is
//     `aut|changed|aut_name|org_id|opaque_id|source`. An org_id beginning
//     `@aut-` is CAIDA's own synthetic organisation for an AS with no
//     formal registry org record — still a valid row, just not a real
//     organisation name.
//
// Both are dated filenames with no "latest" alias; the newest is found by
// listing the directory and taking the lexicographically last match, which
// sorts correctly because the dates are YYYYMMDD.
//
// # THE WHOLE REFRESH IS SLOW, MEASURED, NOT ESTIMATED
//
// A full Refresh — two directory listings, a 6.4 MB org file downloaded
// and scanned line by line, a 1.7 MB bz2 relationship file (526,023 lines)
// decoded through compress/bzip2, which has no writer and decodes single-
// threaded — took 3m31s end to end against the real publicdata.caida.org
// mirror. Entirely acceptable at a 7-day refresh floor and the reason this
// is a background-loaded shared index rather than a per-request Source:
// nothing waiting on a Fetch call should ever pay this cost directly.
//
// # 32-BIT ASNs ARE ROUTINE NOW
//
// The legacy 16-bit range topped out at 65535; the file's numbers run well
// past that (some into the hundreds of thousands), parsed as a plain int
// throughout — there is no reason left to special-case the boundary.
//
// # RIGHTS
//
// CAIDA AS Relationships and AS Organizations datasets. Publicly available
// research data — see https://publicdata.caida.org/datasets/.
const (
	asrankRelDirURL = "https://publicdata.caida.org/datasets/as-relationships/serial-1/"
	asrankOrgDirURL = "https://publicdata.caida.org/datasets/as-organizations/"

	asrankCacheFile = "asrank_index.json"
	asrankCacheTTL  = 7 * 24 * time.Hour

	// A customer cone this shallow is not a real transit hierarchy — a
	// parse that comes back under this is treated as a shape change
	// upstream, not a quiet month.
	asrankMinASNs = 50000
)

// ASEntry is what a single ASN resolves to. Providers is capped — a stub
// network can list one, a Tier-1 lists none, and nothing published here
// needs more than a handful for a tooltip to say "transit via X, Y".
type ASEntry struct {
	ASN       int    `json:"asn"`
	Name      string `json:"name"`
	Org       string `json:"org"`
	Country   string `json:"country"`
	Providers []int  `json:"providers,omitempty"`
	Customers int    `json:"customers"`
	Peers     int    `json:"peers"`
}

type ASRankIndex struct {
	client *http.Client

	mu     sync.RWMutex
	byASN  map[int]ASEntry
	loaded bool
}

func NewASRankIndex() *ASRankIndex {
	return &ASRankIndex{client: NewClient(3 * time.Minute), byASN: map[int]ASEntry{}}
}

func (a *ASRankIndex) Loaded() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.loaded
}

func (a *ASRankIndex) Count() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.byASN)
}

// Lookup answers from the index only; nil means unknown or not yet loaded.
func (a *ASRankIndex) Lookup(asn int) *ASEntry {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if e, ok := a.byASN[asn]; ok {
		return &e
	}
	return nil
}

// TopByCustomers is the transit backbone as this dataset sees it — a proxy
// for customer-cone size without computing the cone itself.
func (a *ASRankIndex) TopByCustomers(n int) []ASEntry {
	a.mu.RLock()
	all := make([]ASEntry, 0, len(a.byASN))
	for _, e := range a.byASN {
		all = append(all, e)
	}
	a.mu.RUnlock()
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].Customers > all[j-1].Customers; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	if n < len(all) {
		all = all[:n]
	}
	return all
}

// Refresh downloads and parses both datasets, replacing the index only if
// the result clears the sanity floor.
func (a *ASRankIndex) Refresh(ctx context.Context) error {
	var entries map[int]ASEntry
	err := cachedJSON("asrank", asrankCacheFile, asrankCacheTTL, func() ([]byte, error) {
		return a.collect(ctx)
	}, &entries)
	if err != nil {
		return err
	}
	if len(entries) < asrankMinASNs {
		return fmt.Errorf("asrank: only %d ASNs parsed, want at least %d", len(entries), asrankMinASNs)
	}
	a.mu.Lock()
	a.byASN = entries
	a.loaded = true
	a.mu.Unlock()
	return nil
}

func (a *ASRankIndex) collect(ctx context.Context) ([]byte, error) {
	relURL, err := asrankNewestFile(ctx, a.client, asrankRelDirURL, `\d{8}\.as-rel\.txt\.bz2`)
	if err != nil {
		return nil, fmt.Errorf("find as-rel file: %w", err)
	}
	orgURL, err := asrankNewestFile(ctx, a.client, asrankOrgDirURL, `\d{8}\.as-org2info\.txt\.gz`)
	if err != nil {
		return nil, fmt.Errorf("find as-org file: %w", err)
	}

	orgOf, autName, orgName, orgCountry, err := asrankParseOrgs(ctx, a.client, orgURL)
	if err != nil {
		return nil, fmt.Errorf("parse orgs: %w", err)
	}

	entries := map[int]ASEntry{}
	get := func(asn int) ASEntry {
		if e, ok := entries[asn]; ok {
			return e
		}
		e := ASEntry{ASN: asn, Name: autName[asn]}
		if org, ok := orgOf[asn]; ok {
			e.Org = orgName[org]
			e.Country = orgCountry[org]
		}
		return e
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download as-rel: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("as-rel: status %d", resp.StatusCode)
	}

	sc := bufio.NewScanner(bzip2.NewReader(resp.Body))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 3 {
			continue
		}
		as1, err1 := strconv.Atoi(parts[0])
		as2, err2 := strconv.Atoi(parts[1])
		rel, err3 := strconv.Atoi(parts[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		e1, e2 := get(as1), get(as2)
		switch rel {
		case -1: // as1 provides transit to as2
			e1.Customers++
			if len(e2.Providers) < 10 {
				e2.Providers = append(e2.Providers, as1)
			}
		case 0: // peers
			e1.Peers++
			e2.Peers++
		}
		entries[as1] = e1
		entries[as2] = e2
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan as-rel: %w", err)
	}

	// Backfill: an ASN mentioned by the relationship file but never seen as
	// a `get()` call above (impossible in practice — every parsed line
	// calls get() on both sides — kept as a defensive pass in case that
	// ever changes) still gets its org/name filled in from the same maps.
	for asn, e := range entries {
		if e.Org == "" {
			if org, ok := orgOf[asn]; ok {
				e.Org = orgName[org]
				e.Country = orgCountry[org]
			}
		}
		if e.Name == "" {
			e.Name = autName[asn]
		}
		entries[asn] = e
	}

	if len(entries) < asrankMinASNs {
		return nil, fmt.Errorf("only %d ASNs parsed from %s", len(entries), relURL)
	}
	return json.Marshal(entries)
}

// asrankNewestFile lists a CAIDA dataset directory and returns the URL of
// the lexicographically last filename matching pattern — which is also the
// newest, since every filename in these directories is a YYYYMMDD date.
func asrankNewestFile(ctx context.Context, client *http.Client, dirURL, pattern string) (string, error) {
	b, err := getBody(ctx, client, dirURL, nil)
	if err != nil {
		return "", err
	}
	matches := regexp.MustCompile(pattern).FindAllString(string(b), -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("no file matching %s in listing", pattern)
	}
	best := matches[0]
	for _, m := range matches[1:] {
		if m > best {
			best = m
		}
	}
	return dirURL + best, nil
}

// asrankParseOrgs reads the WHOLE org file in one pass — one download, one
// gunzip — switching behaviour at the second `#format:` comment line
// rather than at a fixed byte or line offset, since that offset moves
// every time CAIDA republishes (98,167 in this build; not to be hardcoded).
//
// Returns: autToOrg (ASN -> org_id), autName (ASN -> CAIDA's own handle for
// the AS, e.g. "COGENT-174"), orgName and orgCountry (org_id -> the
// organisation's name and ISO country, section one).
func asrankParseOrgs(ctx context.Context, client *http.Client, orgURL string) (autToOrg, autName map[int]string, orgName, orgCountry map[string]string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, orgURL, nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, nil, nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer gz.Close()

	orgName = map[string]string{}
	orgCountry = map[string]string{}
	autToOrg = map[int]string{}
	autName = map[int]string{}

	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	inAutSection := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			if strings.Contains(line, "aut_name") {
				inAutSection = true
			}
			continue
		}
		parts := strings.Split(line, "|")
		if inAutSection {
			// aut|changed|aut_name|org_id|opaque_id|source
			if len(parts) < 4 {
				continue
			}
			asn, err := strconv.Atoi(parts[0])
			if err != nil {
				continue
			}
			autToOrg[asn] = parts[3]
			autName[asn] = parts[2]
			continue
		}
		// org_id|changed|org_name|country|source
		if len(parts) < 4 {
			continue
		}
		orgName[parts[0]] = parts[2]
		orgCountry[parts[0]] = parts[3]
	}
	if err := sc.Err(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(autToOrg) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("aut section never found — the #format marker may have changed")
	}
	return autToOrg, autName, orgName, orgCountry, nil
}

// --- shared process-wide instance, the SharedGCAT / SharedScreening shape ---

var (
	sharedASRank     *ASRankIndex
	sharedASRankOnce sync.Once
	sharedASRankMu   sync.Mutex
	sharedASRankBusy bool
	sharedASRankTry  time.Time
)

const asrankRetryAfter = 30 * time.Minute

// SharedASRank returns the process-wide index, kicking off a background
// load if one is not already running or recently failed. Never blocks.
func SharedASRank(log *slog.Logger) *ASRankIndex {
	sharedASRankOnce.Do(func() { sharedASRank = NewASRankIndex() })
	idx := sharedASRank

	sharedASRankMu.Lock()
	if idx.Loaded() || sharedASRankBusy || time.Since(sharedASRankTry) < asrankRetryAfter {
		sharedASRankMu.Unlock()
		return idx
	}
	sharedASRankBusy = true
	sharedASRankTry = time.Now()
	sharedASRankMu.Unlock()

	go func() {
		defer func() {
			sharedASRankMu.Lock()
			sharedASRankBusy = false
			sharedASRankMu.Unlock()
		}()
		if err := idx.Refresh(context.Background()); err != nil {
			if log != nil {
				log.Warn("asrank index unavailable; transit lookups draw unannotated until the next try",
					"err", err, "retry_in", asrankRetryAfter)
			}
			return
		}
		if log != nil {
			log.Info("asrank index loaded", "asns", idx.Count())
		}
	}()
	return idx
}
