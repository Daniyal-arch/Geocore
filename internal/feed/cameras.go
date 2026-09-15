package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Traffic cameras — official, public, pointed at roads.
//
// THE BOUNDARY, stated where the cameras are added: this project models
// events, assets, infrastructure and systems, and does not support
// named-person search, face recognition, or tracking individuals. These are
// road-authority cameras published as open data for exactly this use — is the
// pass open, is the expressway moving — and the layer shows a still image, not
// a stream. Scraped private cameras are a different thing and are not here.
//
// Two operators answer today. Singapore's LTA publishes its expressway
// cameras through data.gov.sg with a fresh JPEG every minute. Iceland's road
// authority publishes five hundred cameras on the ring road and the mountain
// passes, which in an Icelandic winter is the difference between a drive and
// a rescue. Others that were probed — Ireland, Austria, Taiwan — refuse or
// time out, and are listed in the tracker for when they do not.
var cameraProviders = []struct {
	name string
	fn   func(context.Context, *http.Client) ([]camera, error)
}{
	{"LTA Singapore", singaporeCameras},
	{"Vegagerðin (Iceland)", icelandCameras},
}

type camera struct {
	id, name, road, note, image, operator string
	lat, lon                              float64
	at                                    time.Time
}

type Cameras struct {
	client *http.Client
}

func NewCameras() *Cameras { return &Cameras{client: NewClient(30 * time.Second)} }

func (c *Cameras) Name() string { return "traffic_cameras" }

// Stills refresh every minute or so upstream; five keeps the layer current
// without asking two public services a thousand times an hour.
func (c *Cameras) Interval() time.Duration { return 5 * time.Minute }

func (c *Cameras) Fetch(ctx context.Context) ([]Point, error) {
	var (
		mu   sync.Mutex
		all  []camera
		wg   sync.WaitGroup
		down int
	)
	for _, p := range cameraProviders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cams, err := p.fn(ctx, c.client)
			if err != nil {
				mu.Lock()
				down++
				mu.Unlock()
				slog.Warn("cameras: provider failed", "provider", p.name, "err", err)
				return
			}
			for i := range cams {
				cams[i].operator = p.name
			}
			mu.Lock()
			all = append(all, cams...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(all) == 0 {
		return nil, fmt.Errorf("cameras: no cameras from %d providers (%d failed)", len(cameraProviders), down)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })

	points := make([]Point, 0, len(all))
	for _, cam := range all {
		props := map[string]any{
			"operator": cam.operator,
			// The current still. The client renders a prop named "image" as a
			// picture; nothing else does anything with it.
			"image": cam.image,
		}
		if cam.road != "" {
			props["road"] = cam.road
		}
		if cam.note != "" {
			props["view"] = cam.note
		}
		label := cam.name
		if label == "" {
			label = "Camera " + cam.id
		}
		points = append(points, Point{
			ID:    "cam-" + cam.id,
			Lat:   cam.lat,
			Lon:   cam.lon,
			Label: label,
			Time:  cam.at,
			Props: props,
		})
	}
	return points, nil
}

// singaporeCameras reads LTA's expressway cameras from data.gov.sg.
func singaporeCameras(ctx context.Context, client *http.Client) ([]camera, error) {
	b, err := getBody(ctx, client, "https://api.data.gov.sg/v1/transport/traffic-images", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []struct {
			Cameras []struct {
				ID        string `json:"camera_id"`
				Timestamp string `json:"timestamp"`
				Image     string `json:"image"`
				Location  struct {
					Lat float64 `json:"latitude"`
					Lon float64 `json:"longitude"`
				} `json:"location"`
			} `json:"cameras"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	var cams []camera
	for _, it := range out.Items {
		for _, c := range it.Cameras {
			at, _ := time.Parse(time.RFC3339, c.Timestamp)
			cams = append(cams, camera{
				id: "sg-" + c.ID, name: "Singapore expressway camera " + c.ID,
				image: c.Image, lat: c.Location.Lat, lon: c.Location.Lon, at: at.UTC(),
			})
		}
	}
	return cams, nil
}

// icelandCameras reads Vegagerðin's road cameras. Field names are Icelandic:
// Breidd/Lengd are latitude/longitude, Slod is the image path, Vegheiti the
// road, Skyring the description ("seen towards the west").
func icelandCameras(ctx context.Context, client *http.Client) ([]camera, error) {
	b, err := getBody(ctx, client, "https://gagnaveita.vegagerdin.is/api/vefmyndavelar2014_1", nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID   int     `json:"Maelist_nr"`
		Name string  `json:"Myndavel"`
		Road string  `json:"Vegheiti"`
		Note string  `json:"Skyring"`
		URL  string  `json:"Slod"`
		Lat  float64 `json:"Breidd"`
		Lon  float64 `json:"Lengd"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	now := time.Now().UTC()
	cams := make([]camera, 0, len(rows))
	for _, r := range rows {
		if r.Lat == 0 || r.Lon == 0 || r.URL == "" {
			continue
		}
		cams = append(cams, camera{
			id: fmt.Sprintf("is-%d", r.ID), name: strings.TrimSpace(r.Name), road: strings.TrimSpace(r.Road),
			note: strings.TrimSpace(r.Note), image: r.URL, lat: r.Lat, lon: r.Lon, at: now,
		})
	}
	return cams, nil
}
