package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OpenSky Network — every aircraft on the planet, in one request.
//
// ⚠️ READ THE LICENCE BEFORE SHIPPING THIS PUBLICLY.
// OpenSky's terms of use state that the REST API is "provided for non-profit
// research and educational use only", and that use "in any operational capacity
// — including but not limited to integration into a live product, service, or
// automated system — requires a written license from OpenSky Network,
// REGARDLESS of the entity's non-profit status." They separately forbid
// distributing the data to anyone outside your own institution.
//
// A public globe is both operational use and redistribution. Being free and
// open-source is explicitly not an exemption. Written permission from
// contact@opensky-network.org is required before this layer faces the public;
// until then adsb.fi (see adsbcivil.go) is the licence-safe alternative and is
// used automatically whenever these credentials are absent.
//
// WHY IT IS WORTH THE PAPERWORK
// One HTTP call returns ~11,500 aircraft worldwide. The alternative is tiling
// eighty 250-nautical-mile circles at one request per second — ninety seconds of
// wall time, eighty chances to fail, and coverage that is an editorial guess
// about where aircraft are. This is simply the right shape of API for a globe.
const (
	openSkyTokenURL = "https://auth.opensky-network.org/auth/realms/" +
		"opensky-network/protocol/openid-connect/token"
	openSkyStatesURL = "https://opensky-network.org/api/states/all"
)

// Credits are charged by query area, and a global call costs 4 of a registered
// account's 4,000 per day — 1,000 global calls, one every ~86 seconds.
//
// Ninety seconds sits just inside that with room for a retry. Note that tiling
// would be far WORSE on credits, not better: covering the world in cheap 1-credit
// boxes would cost ~800 credits per sweep against 4 for the global call.
const openSkyInterval = 90 * time.Second

type OpenSky struct {
	client *http.Client
	id     string
	secret string
	log    *slog.Logger

	mu      sync.Mutex
	token   string
	expires time.Time
}

// NewOpenSky returns nil unless both halves of the credential are present.
func NewOpenSky(clientID, clientSecret string, log *slog.Logger) Source {
	if clientID == "" || clientSecret == "" {
		return nil
	}
	return &OpenSky{
		client: NewClient(120 * time.Second),
		id:     clientID,
		secret: clientSecret,
		log:    log.With("source", "adsb_civil"),
	}
}

// Name deliberately matches the adsb.fi source: they are two implementations of
// one layer, and only one is ever registered, so the frontend never learns which
// produced the aircraft it is drawing.
func (o *OpenSky) Name() string { return "adsb_civil" }

func (o *OpenSky) Interval() time.Duration { return openSkyInterval }

func (o *OpenSky) Timeout() time.Duration { return 100 * time.Second }

// bearer returns a valid access token, fetching a new one when needed.
//
// The token lives THIRTY MINUTES, not the 24 hours several other APIs here use.
// Refreshing a minute early avoids the race where a token passes this check and
// expires in flight.
func (o *OpenSky) bearer(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.token != "" && time.Now().Before(o.expires.Add(-60*time.Second)) {
		return o.token, nil
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", o.id)
	form.Set("client_secret", o.secret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openSkyTokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("opensky: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)

	resp, err := o.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("opensky: token request: %w", Redact(err, o.secret))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("opensky: token status %d", resp.StatusCode)
	}

	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return "", fmt.Errorf("opensky: decode token: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("opensky: empty access token")
	}

	o.token = tok.AccessToken
	o.expires = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return o.token, nil
}

// openSkyStates is an array of ARRAYS, not objects — the whole response is
// positional. See the index constants below for why that matters.
type openSkyStates struct {
	Time   int64               `json:"time"`
	States [][]json.RawMessage `json:"states"`
}

// Field positions in a state vector.
//
// THE ORDER IS LONGITUDE BEFORE LATITUDE. Index 5 is longitude and index 6 is
// latitude — the same GeoJSON convention that puts every naive reader in the
// wrong hemisphere. There are no field names anywhere in the response to catch
// the mistake, so these constants are the only defence.
const (
	osIcao24      = 0
	osCallsign    = 1
	osCountry     = 2
	osLastContact = 4
	osLongitude   = 5
	osLatitude    = 6
	osBaroAlt     = 7
	osOnGround    = 8
	osVelocity    = 9
	osTrueTrack   = 10
	osGeoAlt      = 13
	osSquawk      = 14
	osFieldCount  = 15
)

func (o *OpenSky) Fetch(ctx context.Context) ([]Point, error) {
	token, err := o.bearer(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openSkyStatesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("opensky: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opensky: request: %w", Redact(err, o.secret))
	}
	defer resp.Body.Close()

	// The credit budget is in a response header, and it is the only warning you
	// get before a day's quota is gone.
	if rem := resp.Header.Get("X-Rate-Limit-Remaining"); rem != "" {
		o.log.Debug("opensky credits", "remaining", rem)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("opensky: credit budget exhausted for today")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opensky: status %d", resp.StatusCode)
	}

	var out openSkyStates
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("opensky: decode: %w", err)
	}

	points := make([]Point, 0, len(out.States))

	for _, st := range out.States {
		if len(st) < osFieldCount {
			continue
		}

		lon, okLon := osFloat(st[osLongitude])
		lat, okLat := osFloat(st[osLatitude])
		if !okLon || !okLat {
			// Position is genuinely nullable here: an aircraft can be heard
			// without being located.
			continue
		}

		icao, _ := osString(st[osIcao24])
		if icao == "" {
			continue
		}

		onGround, _ := osBool(st[osOnGround])

		// Geometric altitude when available, barometric otherwise. Both are
		// metres already — unlike adsb.fi, which reports feet.
		var alt *float64
		if a, ok := osFloat(st[osGeoAlt]); ok {
			alt = &a
		} else if a, ok := osFloat(st[osBaroAlt]); ok {
			alt = &a
		}
		if onGround {
			z := 0.0
			alt = &z
		}

		callsign, _ := osString(st[osCallsign])
		callsign = strings.TrimSpace(callsign)
		label := callsign
		if label == "" {
			label = strings.ToUpper(icao)
		}

		props := map[string]any{"hex": icao}
		if c, ok := osString(st[osCountry]); ok && c != "" {
			props["origin_country"] = c
		}
		if v, ok := osFloat(st[osVelocity]); ok {
			// Metres per second upstream; knots is what aviation reads.
			props["speed_kt"] = v * 1.94384
		}
		if t, ok := osFloat(st[osTrueTrack]); ok {
			props["track"] = t
		}
		if s, ok := osString(st[osSquawk]); ok && s != "" {
			props["squawk"] = s
		}
		if onGround {
			props["on_ground"] = true
		}

		t := time.Now().UTC()
		if secs, ok := osFloat(st[osLastContact]); ok && secs > 0 {
			t = time.Unix(int64(secs), 0).UTC()
		}

		points = append(points, Point{
			ID:    "os-" + icao,
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Alt:   alt,
			Time:  t,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("opensky: no located aircraft in response")
	}
	return points, nil
}

// Every field in a state vector is nullable, so each accessor reports whether it
// actually got a value rather than silently returning a zero that would place an
// aircraft off West Africa.
func osFloat(raw json.RawMessage) (float64, bool) {
	var f *float64
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return 0, false
	}
	return *f, true
}

func osString(raw json.RawMessage) (string, bool) {
	var s *string
	if json.Unmarshal(raw, &s) != nil || s == nil {
		return "", false
	}
	return *s, true
}

func osBool(raw json.RawMessage) (bool, bool) {
	var b *bool
	if json.Unmarshal(raw, &b) != nil || b == nil {
		return false, false
	}
	return *b, true
}
