package feed

// Raster overlays — the third kind of layer, after points and routes.
//
// WHY SOME DATA CANNOT BE POINTS OR ROUTES
// Global Forest Watch (no relation to the Global FISHING Watch credential in
// .env — different organisation, and this endpoint needs no credential at all)
// publishes deforestation alerts at 10 m resolution
// worldwide. As points that is tens of millions of records for a single day,
// which no browser will draw and no API should serve. But it is already
// rendered, tiled and updated daily by the publisher — so the useful thing to
// carry is not the data, it is the ADDRESS of the data.
//
// An overlay is therefore metadata only: a URL template the client hands
// straight to its imagery layer. Nothing is proxied and nothing is stored.
//
// It still belongs in this catalogue rather than hard-coded in the frontend,
// because "what layers exist" has to be answerable from the API alone. An agent
// asking the server what it can show should not get a partial answer that
// happens to omit every raster product.
type Overlay struct {
	ID    string `json:"id"`
	Label string `json:"label" doc:"Human-readable layer name"`
	// URL is an XYZ tile template with {z}/{x}/{y} placeholders.
	URL         string `json:"url"`
	MaxZoom     int    `json:"max_zoom"`
	Credit      string `json:"credit"`
	Description string `json:"description"`
	// Updated describes the publisher's refresh cadence, not ours — we hold no
	// copy to refresh.
	Updated string `json:"updated"`
}

// Overlays returns the raster layers this server knows about.
//
// The tile endpoint takes NO API KEY. The 307
// it returns redirects to a dated version path (v20260906 today), so the client
// must follow redirects — which browsers do for images without being asked.
func Overlays() []Overlay {
	return []Overlay{
		{
			ID:      "gfw_integrated_alerts",
			Label:   "Deforestation alerts",
			URL:     "https://tiles.globalforestwatch.org/gfw_integrated_alerts/latest/dynamic/{z}/{x}/{y}.png",
			MaxZoom: 12,
			Credit:  "Global Forest Watch / WRI",
			Description: "Integrated GLAD-L, GLAD-S2 and RADD deforestation alerts at " +
				"10 m resolution. Each pixel is a place where tree cover was lost since " +
				"the start of the year, colour-coded by confidence.",
			Updated: "daily",
		},
	}
}
