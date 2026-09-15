package feed

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Ports — the World Port Index, embedded.
//
// Every layer at sea ends at a port: the vessels are going to one, the cables
// land near one, a closed strait matters because of what is behind it. NGA's
// World Port Index is the reference — 2,951 ports with size, type, shelter,
// the largest vessel that can enter, and what is ashore — and it is US
// Government work, public domain.
//
// EMBEDDED, NOT POLLED. NGA's API delivered a complete file once, then
// partials, then nothing for a day, then four complete files in a row. That
// is not an upstream to poll for data that changes a few times a year. The
// file lives in the repo, slimmed from 112 fields to the ones a viewer reads,
// and is refreshed by hand:
//
//	curl -o wpi.json 'https://msi.nga.mil/api/publications/world-port-index?output=json'
//
// then re-run the slimming (see the fetched date in the file). Coordinates
// come from ycoord/xcoord, which are decimal; the latitude/longitude fields
// are DMS strings with a Latin-1 degree sign in a UTF-8 file.
//
//go:embed data/world-port-index.json
var worldPortIndex []byte

type Ports struct{}

func NewPorts() *Ports { return &Ports{} }

func (p *Ports) Name() string { return "ports" }

// Static. The interval only decides how often the embedded file is re-read.
func (p *Ports) Interval() time.Duration { return 24 * time.Hour }

type wpiPort struct {
	Number  int    `json:"portNumber"`
	Name    string `json:"portName"`
	CC      string `json:"countryCode"`
	Country string `json:"countryName"`
	Locode  string `json:"unloCode"`
	Size    string `json:"harborSize"`
	Type    string `json:"harborType"`
	Shelter string `json:"shelter"`
	// Numbers serialised as strings ("295", "7") — metres, the NGA way.
	MaxLen   json.Number `json:"maxVesselLength"`
	MaxDraft json.Number `json:"maxVesselDraft"`
	Entry    string      `json:"firstPortOfEntry"`
	Security string      `json:"portSecurity"`
	Medical  string      `json:"medFacilities"`
	Drydock  string      `json:"drydock"`
	Railway  string      `json:"railway"`
	Airport  string      `json:"airport"`
	Tugs     string      `json:"tugsSalvage"`
	Water    string      `json:"dodWaterBody"`
	Lat      float64     `json:"ycoord"`
	Lon      float64     `json:"xcoord"`
}

func (p *Ports) Fetch(ctx context.Context) ([]Point, error) {
	var file struct {
		Fetched string    `json:"fetched"`
		Ports   []wpiPort `json:"ports"`
	}
	if err := json.Unmarshal(worldPortIndex, &file); err != nil {
		return nil, fmt.Errorf("ports: embedded index: %w", err)
	}
	now := time.Now().UTC()
	points := make([]Point, 0, len(file.Ports))
	for _, w := range file.Ports {
		if w.Lat == 0 && w.Lon == 0 || w.Name == "" {
			continue
		}
		props := map[string]any{
			"size":      harborSize(w.Size),
			"type":      harborType(w.Type),
			"country":   w.Country,
			"index_of":  file.Fetched,
			"precision": "port location (WPI)",
		}
		if w.Locode != "" {
			props["locode"] = strings.ReplaceAll(w.Locode, " ", "")
		}
		if v, err := w.MaxLen.Float64(); err == nil && v > 0 {
			props["max_vessel_m"] = v
		}
		if v, err := w.MaxDraft.Float64(); err == nil && v > 0 {
			props["max_draft_m"] = v
		}
		if w.Shelter != "" {
			props["shelter"] = shelterName(w.Shelter)
		}
		if w.Water != "" {
			props["water_body"] = w.Water
		}
		for k, v := range map[string]string{"drydock": w.Drydock, "railway": w.Railway, "airport": w.Airport, "tugs": w.Tugs, "medical": w.Medical} {
			if v == "Y" || v == "S" || v == "M" || v == "L" {
				props[k] = true
			}
		}
		if w.Entry == "Y" {
			props["port_of_entry"] = true
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("wpi-%d", w.Number),
			Lat:   w.Lat,
			Lon:   w.Lon,
			Label: w.Name + ", " + w.Country,
			Time:  now,
			Props: props,
		})
	}
	return points, nil
}

func harborSize(c string) string {
	switch c {
	case "L":
		return "large"
	case "M":
		return "medium"
	case "S":
		return "small"
	case "V":
		return "very small"
	}
	return "unknown"
}

func harborType(c string) string {
	switch c {
	case "CN":
		return "coastal, natural"
	case "CB":
		return "coastal, breakwater"
	case "CT":
		return "coastal, tide gate"
	case "RN":
		return "river, natural"
	case "RB":
		return "river basin"
	case "RT":
		return "river, tide gate"
	case "LC":
		return "lake or canal"
	case "OR":
		return "open roadstead"
	case "TH":
		return "typhoon harbour"
	}
	return strings.ToLower(c)
}

func shelterName(c string) string {
	switch c {
	case "E":
		return "excellent"
	case "G":
		return "good"
	case "F":
		return "fair"
	case "P":
		return "poor"
	case "N":
		return "none"
	}
	return c
}
