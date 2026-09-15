package feed

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Spamhaus DROP — netblocks so bad that routers should refuse them outright.
//
// "Don't Route Or Peer": address ranges Spamhaus has determined are hijacked
// or leased by professional spam and malware operations, with no legitimate
// traffic in them. A few hundred entries, each a whole network — which is what
// makes it a map rather than a list. On a globe it is where cybercrime
// infrastructure is physically hosted, to the city, and it pairs with the
// Tor and outage layers under the same heading.
//
// Free for non-commercial use; the list changes a few times a day.
const spamhausDROPURL = "https://www.spamhaus.org/drop/drop.txt"

type Spamhaus struct {
	client *http.Client
}

func NewSpamhaus() *Spamhaus { return &Spamhaus{client: NewClient(30 * time.Second)} }

func (s *Spamhaus) Name() string { return "rogue_netblocks" }

// Spamhaus asks that the list be fetched no more than once an hour.
func (s *Spamhaus) Interval() time.Duration { return 6 * time.Hour }

func (s *Spamhaus) Timeout() time.Duration { return 3 * time.Minute }

func (s *Spamhaus) Fetch(ctx context.Context) ([]Point, error) {
	body, err := getBody(ctx, s.client, spamhausDROPURL, nil)
	if err != nil {
		return nil, fmt.Errorf("spamhaus: %w", err)
	}

	// Lines are "1.10.16.0/20 ; SBL256894". The block's first host address
	// is what gets geolocated — the whole range is one allocation and lands
	// in one place.
	var ips []string
	listing := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		cidr, ref, _ := strings.Cut(line, ";")
		cidr = strings.TrimSpace(cidr)
		ip, _, err := net.ParseCIDR(cidr)
		if err != nil {
			continue
		}
		first := make(net.IP, len(ip.To4()))
		copy(first, ip.To4())
		if first == nil {
			continue
		}
		first[3]++ // .0 is the network; .1 is a host
		key := first.String()
		ips = append(ips, key)
		listing[key] = cidr + " " + strings.TrimSpace(ref)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("spamhaus: no netblocks in %d bytes", len(body))
	}

	points := placeAddresses(ctx, "drop", ips, listing)
	for i := range points {
		points[i].Props["netblocks"] = points[i].Props["count"]
		delete(points[i].Props, "count")
		points[i].Label = strings.Replace(points[i].Label, " — ", " — ", 1) + " netblocks"
	}
	return points, nil
}
