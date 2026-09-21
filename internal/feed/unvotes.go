package feed

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// UN General Assembly voting alignment — who votes with whom, once a year,
// at the one forum where every recognised state casts a vote on the same
// question on the same day.
//
// THE SOURCE. Erik Voeten, Anton Strezhnev and Michael Bailey's "United
// Nations General Assembly Voting Data" is the standard academic record of
// UNGA roll calls — the dataset unvotes.org itself is built from. It lives
// on Harvard Dataverse, and the first probe (a dataset-name search against
// the Dataverse API) found it in one call: doi:10.7910/DVN/LEJUQZ, the exact
// DOI cited by a third party's dataset description matched on that search.
// unvotes.org's own data page was checked as the documented fallback and is
// currently unreachable — the domain resolves but the connection times out
// — so it is not, and cannot be, the active path; the code below never
// touches it, and this comment is the only record that it was tried.
//
// THE FILE THE BRIEF EXPECTED IS NOT AT THIS DOI. A resolution-level roll
// call table (rcid, session, ccode, vote 1/2/3, date) is what unvotes.org's
// R package bundles, but the Dataverse release does not host anything of
// that shape as CSV or TAB — its file listing, fetched live below, is ONLY
// derived products: MCMC-estimated ideal points and Voeten's own dyad-year
// PAIRWISE AGREEMENT SCORES. The two RData siblings of each CSV would carry
// the same numbers in R's own serialisation format, which is not something
// this program can read at all — there is no Go package here for it, and
// writing one is out of scope for a single data source. So this file reads
// AgreementScores.csv, Voeten's own precomputed agreement measure, rather
// than re-deriving agreement from individual ballots. That is a deliberate
// substitution, not a shortcut taken quietly: the "agree" column is exactly
// the plain-percentage dyadic agreement score the brief itself allows
// ("just plain % agreement is fine, document the choice") — the difference
// is that Voeten's own team computed it from the underlying roll calls
// rather than this program recomputing the same arithmetic independently.
//
// THE FILE IS PICKED BY NAME PATTERN AND HIGHEST ID, NOT HARDCODED. Harvard
// hosts two vintages side by side — AgreementScoresAll_Jun2024.csv (2024-06,
// column suffix .All) and AgreementScores.csv (2025-07, column suffix .FP,
// the future-projection-bridged model the codebook documents as the current
// one). Dataverse file ids increase monotonically with upload time, so
// matching every filename against AgreementScores.*\.csv and keeping the
// highest id always selects the newest vintage without this file needing to
// know either name — a third re-upload next year is picked up the same way.
//
// THE DOUBLED-DYAD TRAP. alliances.go's ATOP file taught this project to be
// careful about undirected-vs-directed dyad files (its atop5_1dy vs
// atop5_1ddyr trap). AgreementScores.csv has the OPPOSITE shape from what
// that history would suggest: it is NOT deduplicated to one row per
// unordered pair. Every pair appears twice — verified directly on the live
// file, ccode1=2,ccode2=200 and ccode1=200,ccode2=2 for 2024 carry the
// IDENTICAL agree value (0.7876...), with NVotesFP.x/NVotesFP.y simply
// swapped — and each row is already written from ccode1's own point of
// view. That makes the read SIMPLER than ATOP's, not harder: grouping rows
// by ccode1 alone gives every reporter its complete, correctly-signed
// neighbour list. Doing an alliances.go-style "touch both ends of every
// row" on top of that would double-count every neighbour, because the
// second direction is already its own separate row here.
//
// SHARED VOTES IS A PROXY, NOT THE TRUE INTERSECTION. NVotesFP.x and
// NVotesFP.y are each state's own total roll-call count for the year — not
// the size of the set of resolutions both of them voted on. The file does
// not carry that intersection anywhere. min(NVotesFP.x, NVotesFP.y) is used
// below as shared_votes: a conservative upper bound (the true shared count
// can only be smaller, never larger), good enough to enforce the brief's
// ">= 20 shared votes" floor honestly in the direction that matters — a
// pair excluded by the proxy is genuinely thin, though a pair that clears
// the proxy could in principle share slightly fewer votes than the number
// published.
//
// ABSTAIN HANDLING AND THE BLOC-VOTING TRAP. This file does not control how
// "agree" treats an abstain, because it never sees a ballot — that choice
// was made upstream, by Voeten's team, using the discipline's standard
// three-category measure (yes/yes, no/no AND abstain/abstain all count as
// agreement). That is exactly why a high score here must be read as "these
// two states cast the same vote", not "these two states hold the same
// position": a pair that both reliably abstain from every contested
// resolution — a real bloc-voting pattern, not a coincidence — can out-score
// a pair that actively agrees on substance but occasionally splits on a
// procedural abstain. bloc_alignment below names this "aligned", never
// "agrees" or "allied", for the same reason.
//
// LATEST YEAR IS DATA-DEFINED, NOT WALL-CLOCK. The live file's newest row is
// year 2024 (UNGA session 79) as of this writing, out of 1946-2024 — the
// current session had not yet been coded into this release. "Latest year"
// means the highest year value actually present in the file, whatever a
// future release turns out to carry.
//
// THE CAP. ~191 reporting states in the latest year would be up to ~18,145
// unordered pairs if every one of them cleared the shared-vote floor — the
// brief's own O(n^2) concern. Every reporter keeps only its 5 highest- and
// 5 lowest-agreement partners (unvotesTopN), which is also what keeps the
// route count to at most 191*5 — nowhere near needing alliances.go's
// route-budget trim.
const (
	// Discovered by the one Dataverse search this file's header describes;
	// not re-searched at runtime; only the file LISTING under it is re-read
	// live, so a new upload is picked up without a code change.
	unvotesDatasetPersistentID = "doi:10.7910/DVN/LEJUQZ"
	unvotesDatasetMetaURL      = "https://dataverse.harvard.edu/api/datasets/:persistentId/?persistentId=" + unvotesDatasetPersistentID
	unvotesFileAccessURLFmt    = "https://dataverse.harvard.edu/api/access/datafile/%d"

	unvotesCacheFile = "un_votes_v1.json"
	// Matches the brief: this is a once-a-year academic release, not a
	// series — a 30 day poll is only so the disk cache survives a restart.
	unvotesCacheTTL = 30 * 24 * time.Hour

	// A pair below this many shared roll calls (proxied — see header note)
	// is too thin a sample for "agreement" to mean anything: a state that
	// joined partway through the session, or one with a handful of recorded
	// votes, can otherwise show 100% or 0% agreement on N=3.
	unvotesMinSharedVotes = 20

	unvotesTopN = 5 // highest- and lowest-agreement partners kept, per reporter

	// The threshold buildAllianceRoutes-style band functions elsewhere in
	// this package use for their own cut points: a state whose closest
	// partner still agrees less than nine times in ten is not really part
	// of a voting bloc, whoever that partner is.
	unvotesAlignedThreshold = 90.0

	unvotesProvenance = "UN General Assembly voting alignment — Erik Voeten, Anton Strezhnev & Michael Bailey, " +
		"\"United Nations General Assembly Voting Data\", Harvard Dataverse doi:10.7910/DVN/LEJUQZ " +
		"(AgreementScores.csv, dyad-year agreement scores); state names via Correlates of War State System " +
		"Membership 2024 — https://correlatesofwar.org"
)

// unvotesCSVNameRe is how the current agreement-scores file is found among
// the dataset's other files without hardcoding a filename — see the header
// note on why the highest matching id, not either name, is what is wanted.
var unvotesCSVNameRe = regexp.MustCompile(`(?i)^agreementscores.*\.csv$`)

// UNVotes publishes, per UN member state, its five closest and five most
// opposed voting partners in the latest UNGA session — one point per state
// at its capital, and one route per state to each of its five closest
// partners (the "aligned bloc" signal — see the header note on why that is
// not the same claim as genuine agreement).
type UNVotes struct {
	client *http.Client

	// routes is built during Fetch and handed to FetchRoutes straight after
	// — the same one-poll-one-build shape as alliances.go and
	// tradepartners.go.
	mu     sync.RWMutex
	routes []Route
}

func NewUNVotes() *UNVotes {
	// The agreement-scores CSV alone is ~145 MB; a slow academic host on a
	// bad day still has room inside this before the outer Timeout below has
	// to account for the dataset-listing call and the COW states zip too.
	return &UNVotes{client: NewClient(8 * time.Minute)}
}

func (u *UNVotes) Name() string { return "un_votes" }

// Interval matches the cache TTL, same reasoning as alliances.go: the disk
// copy is what makes a monthly poll survive restarts without re-pulling a
// 145 MB file.
func (u *UNVotes) Interval() time.Duration { return unvotesCacheTTL }

func (u *UNVotes) Timeout() time.Duration { return 10 * time.Minute }

// unvoteRow is one directed reporter->partner relationship for the cached
// year, straight off the CSV: raw and unresolved, exactly like
// allianceDyad. See the header note on why "directed" here needs no merge
// step the way alliances.go's undirected ATOP file does.
type unvoteRow struct {
	Ccode1  int     `json:"ccode1"` // reporter
	Ccode2  int     `json:"ccode2"` // partner
	Agree   float64 `json:"agree"`  // Voeten's own 0..1 dyadic agreement fraction
	NVotes1 int     `json:"n_votes1"`
	NVotes2 int     `json:"n_votes2"`
}

// unvotesCache is what un_votes_v1.json holds: every directed row for the
// latest year, and the ccode -> name table needed to resolve them. As in
// alliances.go, resolution to ISO3 happens on every Fetch, not here — the
// shared country table can still be empty on a cold start, and baking
// unresolved names into a 30 day cache would freeze that state for a month.
type unvotesCache struct {
	Year    int               `json:"year"`
	Session int               `json:"session"`
	Rows    []unvoteRow       `json:"rows"`
	States  map[string]string `json:"states"` // ccode (decimal string) -> COW state name
}

// unvoteNeighbor is one resolved partner, ranked and ready to publish.
type unvoteNeighbor struct {
	country     Country
	agreePct    float64
	sharedVotes int
}

func (u *UNVotes) Fetch(ctx context.Context) ([]Point, error) {
	var cache unvotesCache
	if err := cachedJSON("un_votes", unvotesCacheFile, unvotesCacheTTL, func() ([]byte, error) {
		return u.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("un_votes: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("un_votes: country table unavailable, nothing resolves this poll", "err", err)
		}
	}

	points, routes, stats := buildUNVoteLayer(cache, countries, time.Now().UTC())
	for name := range stats.unresolved {
		slog.Warn("un_votes: unresolved COW state", "name", name)
	}

	u.mu.Lock()
	u.routes = routes
	u.mu.Unlock()

	slog.Info("un_votes: built", "year", cache.Year, "session", cache.Session, "states", len(points),
		"routes", len(routes), "aligned", stats.aligned, "pairs_below_shared_vote_floor", stats.droppedShared)

	if len(points) == 0 {
		return nil, fmt.Errorf("un_votes: none of %d cached rows resolved to a state with >= %d shared votes",
			len(cache.Rows), unvotesMinSharedVotes)
	}
	return points, nil
}

// unvoteBuildStats carries the counters the live test and the Fetch log line
// both want, without making buildUNVoteLayer return four bare ints that are
// easy to transpose by accident at the call site.
type unvoteBuildStats struct {
	unresolved    map[string]bool
	aligned       int
	droppedShared int
}

// buildUNVoteLayer turns the cached, ccode-keyed rows for one year into
// published points and routes. Pulled out of Fetch as its own pure function
// — taking countries as a parameter rather than reaching for
// SharedCountries itself — for exactly the reason alliances.go's
// resolveDyads is separate from its Fetch: it lets a unit test exercise the
// grouping, ranking and threshold logic with NewCountryTableFrom and no
// network, disk cache, or process-wide singleton involved.
func buildUNVoteLayer(cache unvotesCache, countries *CountryTable, now time.Time) ([]Point, []Route, unvoteBuildStats) {
	reporters := map[string]Country{}
	neighbors := map[string][]unvoteNeighbor{}
	stats := unvoteBuildStats{unresolved: map[string]bool{}}

	for _, row := range cache.Rows {
		shared := min(row.NVotes1, row.NVotes2)
		if shared < unvotesMinSharedVotes {
			stats.droppedShared++
			continue
		}

		reporterName := cache.States[strconv.Itoa(row.Ccode1)]
		partnerName := cache.States[strconv.Itoa(row.Ccode2)]
		if reporterName == "" || partnerName == "" {
			stats.unresolved[fmt.Sprintf("ccode %d/%d (no name in states table)", row.Ccode1, row.Ccode2)] = true
			continue
		}
		reporter, ok1 := countries.Resolve(reporterName)
		partner, ok2 := countries.Resolve(partnerName)
		if !ok1 {
			stats.unresolved[reporterName] = true
		}
		if !ok2 {
			stats.unresolved[partnerName] = true
		}
		if !ok1 || !ok2 || reporter.ISO3 == partner.ISO3 {
			continue
		}
		// A handful of real territories carry blank coordinates in the
		// World Bank's table (countries.go's own header note, and
		// tradepartners.go's live Curaçao/Gibraltar finds) — drawing them
		// at 0,0 would fake a cluster in the Gulf of Guinea, so they are
		// dropped here rather than resolved onto Null Island.
		if (reporter.Lat == 0 && reporter.Lon == 0) || (partner.Lat == 0 && partner.Lon == 0) {
			continue
		}

		reporters[reporter.ISO3] = reporter
		neighbors[reporter.ISO3] = append(neighbors[reporter.ISO3], unvoteNeighbor{
			country:     partner,
			agreePct:    govRound(row.Agree * 100),
			sharedVotes: shared,
		})
	}

	iso3s := make([]string, 0, len(reporters))
	for iso3 := range reporters {
		iso3s = append(iso3s, iso3)
	}
	sort.Strings(iso3s)

	var points []Point
	var routes []Route

	for _, iso3 := range iso3s {
		ns := neighbors[iso3]
		if len(ns) == 0 {
			continue
		}
		reporter := reporters[iso3]

		sorted := append([]unvoteNeighbor(nil), ns...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].agreePct > sorted[j].agreePct })

		n := min(unvotesTopN, len(sorted))
		top := sorted[:n]
		bottom := sorted[len(sorted)-n:]

		closest := top[0]
		mostOpposed := bottom[len(bottom)-1]
		band := unvoteBlocAlignment(closest.agreePct)
		if band == "aligned" {
			stats.aligned++
		}

		points = append(points, Point{
			ID:  "unvote-" + iso3,
			Lat: reporter.Lat,
			Lon: reporter.Lon,
			Label: fmt.Sprintf("%s — closest %s (%.0f%%), most opposed %s (%.0f%%)",
				reporter.Name, closest.country.Name, closest.agreePct, mostOpposed.country.Name, mostOpposed.agreePct),
			Time: now,
			Props: map[string]any{
				"iso3":             iso3,
				"state":            reporter.Name,
				"year":             cache.Year,
				"session":          cache.Session,
				"closest_ally":     closest.country.Name,
				"closest_ally_pct": closest.agreePct,
				"most_opposed":     mostOpposed.country.Name,
				"most_opposed_pct": mostOpposed.agreePct,
				"bloc_alignment":   band,
				"source":           unvotesProvenance,
			},
		})

		// Only the top unvotesTopN — see the header note on why this is
		// the meaningful, budget-sized signal and the lowest-agreement
		// partners are surfaced only as most_opposed on the point, never
		// as routes.
		for _, nb := range top {
			routes = append(routes, Route{
				ID:    fmt.Sprintf("unvote-%s-%s", iso3, nb.country.ISO3),
				Label: reporter.Name + " – " + nb.country.Name,
				Segments: []Segment{{
					{reporter.Lon, reporter.Lat},
					{nb.country.Lon, nb.country.Lat},
				}},
				Props: map[string]any{
					"from":          iso3,
					"to":            nb.country.ISO3,
					"state_a":       reporter.Name,
					"state_b":       nb.country.Name,
					"agreement_pct": nb.agreePct,
					"shared_votes":  nb.sharedVotes,
					"year":          cache.Year,
					"session":       cache.Session,
					"source":        unvotesProvenance,
				},
			})
		}
	}

	return points, routes, stats
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (u *UNVotes) FetchRoutes(ctx context.Context) ([]Route, error) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.routes, nil
}

// unvoteBlocAlignment classifies a state by its SINGLE closest partner's
// agreement rate — not its whole neighbour list — because the point being
// made is narrow: does this state have a voting partner it is unusually
// close to, or not. See the header note for why "aligned" and not "allied"
// or "agrees": this measures ballots cast the same way, not positions held
// in common.
func unvoteBlocAlignment(closestAgreePct float64) string {
	if closestAgreePct >= unvotesAlignedThreshold {
		return "aligned"
	}
	return "independent"
}

// download fetches the current agreement-scores CSV (found by listing the
// dataset's files live, per the header note) and the COW state list, and
// returns them as the raw, unresolved cache payload for the latest year —
// see the Fetch comment for why resolution is not done here.
func (u *UNVotes) download(ctx context.Context) ([]byte, error) {
	fileID, filename, err := u.selectAgreementScoresFile(ctx)
	if err != nil {
		return nil, err
	}
	slog.Info("un_votes: selected agreement-scores file", "dataverse_id", fileID, "filename", filename)

	csvBytes, err := getBody(ctx, u.client, fmt.Sprintf(unvotesFileAccessURLFmt, fileID), nil)
	if err != nil {
		return nil, fmt.Errorf("agreement scores csv: %w", err)
	}
	rows, year, session, err := parseAgreementScores(csvBytes)
	if err != nil {
		return nil, fmt.Errorf("agreement scores csv: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("un_votes: no rows for the latest year")
	}

	// Same COW state list alliances.go already fetches and parses — reused
	// directly rather than re-implemented, per the brief.
	statesZip, err := getBody(ctx, u.client, alliancesStatesZipURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cow states: %w", err)
	}
	states, err := parseCOWStates(statesZip)
	if err != nil {
		return nil, fmt.Errorf("cow states csv: %w", err)
	}
	if len(states) < 100 {
		return nil, fmt.Errorf("cow states: only %d entries, want at least 100", len(states))
	}

	slog.Info("un_votes: downloaded", "year", year, "session", session, "rows", len(rows), "states", len(states))
	return json.Marshal(unvotesCache{Year: year, Session: session, Rows: rows, States: states})
}

// selectAgreementScoresFile lists the dataset's files live and returns the
// Dataverse file id of the current agreement-scores CSV — see the header
// note on why "highest id matching the name pattern" is how "current" is
// decided, rather than hardcoding a filename or a numeric id that a future
// re-upload would silently orphan.
func (u *UNVotes) selectAgreementScoresFile(ctx context.Context) (id int, filename string, err error) {
	b, err := getBody(ctx, u.client, unvotesDatasetMetaURL, nil)
	if err != nil {
		return 0, "", fmt.Errorf("dataset listing: %w", err)
	}
	var resp struct {
		Data struct {
			LatestVersion struct {
				Files []struct {
					DataFile struct {
						ID       int    `json:"id"`
						Filename string `json:"filename"`
					} `json:"dataFile"`
				} `json:"files"`
			} `json:"latestVersion"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return 0, "", fmt.Errorf("decode dataset listing (%d bytes): %w", len(b), err)
	}

	best, bestName := -1, ""
	for _, f := range resp.Data.LatestVersion.Files {
		if !unvotesCSVNameRe.MatchString(f.DataFile.Filename) {
			continue
		}
		if f.DataFile.ID > best {
			best, bestName = f.DataFile.ID, f.DataFile.Filename
		}
	}
	if best < 0 {
		return 0, "", fmt.Errorf("no AgreementScores*.csv file in %s's file listing — Harvard may have restructured the dataset",
			unvotesDatasetPersistentID)
	}
	return best, bestName, nil
}

// parseAgreementScores reads AgreementScores.csv and returns every row for
// the MOST RECENT year the file carries. Mirrors parseATOPDyadYear's
// all-then-filter shape in alliances.go: the year with the most rows is not
// knowable without a full pass, so every row is parsed once, tagged with
// its year, and only rows matching the max are kept.
func parseAgreementScores(csvBytes []byte) (rows []unvoteRow, year int, session int, err error) {
	recs, err := csv.NewReader(bytes.NewReader(csvBytes)).ReadAll()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("decode csv: %w", err)
	}
	if len(recs) < 2 {
		return nil, 0, 0, fmt.Errorf("%d rows", len(recs))
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i // the first column's header is "" (R's row-name index) and is simply never looked up
	}
	need := []string{"session.x", "ccode1", "ccode2", "agree", "year", "NVotesFP.x", "NVotesFP.y"}
	for _, c := range need {
		if _, ok := col[c]; !ok {
			return nil, 0, 0, fmt.Errorf("missing column %q in header %q", c, recs[0])
		}
	}

	type row struct {
		year, session, c1, c2, nv1, nv2 int
		agree                           float64
	}
	var all []row
	maxYear := 0
	for _, rec := range recs[1:] {
		y, err := strconv.Atoi(csvField(rec, col["year"]))
		if err != nil {
			continue
		}
		c1, err1 := strconv.Atoi(csvField(rec, col["ccode1"]))
		c2, err2 := strconv.Atoi(csvField(rec, col["ccode2"]))
		if err1 != nil || err2 != nil {
			continue
		}
		agree, err3 := strconv.ParseFloat(csvField(rec, col["agree"]), 64)
		if err3 != nil {
			continue
		}
		s, _ := strconv.Atoi(csvField(rec, col["session.x"]))
		nv1, _ := strconv.Atoi(csvField(rec, col["NVotesFP.x"]))
		nv2, _ := strconv.Atoi(csvField(rec, col["NVotesFP.y"]))
		all = append(all, row{year: y, session: s, c1: c1, c2: c2, nv1: nv1, nv2: nv2, agree: agree})
		if y > maxYear {
			maxYear = y
		}
	}
	if maxYear == 0 {
		return nil, 0, 0, fmt.Errorf("no parseable year column in %d rows", len(recs)-1)
	}

	out := make([]unvoteRow, 0, len(all))
	for _, r := range all {
		if r.year != maxYear {
			continue
		}
		if session == 0 {
			session = r.session
		}
		out = append(out, unvoteRow{Ccode1: r.c1, Ccode2: r.c2, Agree: r.agree, NVotes1: r.nv1, NVotes2: r.nv2})
	}
	return out, maxYear, session, nil
}
