package feed

import "strconv"

// Geopolitical rasters from NASA GIBS.
//
// WHY THESE, AND WHY GIBS
// The single most useful raster for reading a crisis is the night. A city that
// was bright last week and is dark tonight is a blackout, a siege or a storm —
// and VIIRS sees every city on Earth every night. NASA's Global Imagery Browse
// Services (GIBS) renders that band, plus true colour, sea ice and population,
// into XYZ tiles that any imagery layer can consume with no key and no proxy.
// Fees and access constraints are declared "none" in the capabilities; NASA
// asks only for acknowledgement, which the Credit field carries.
//
// THE TWO GIBS TRAPS
//  1. Path order is {z}/{y}/{x}, not {z}/{x}/{y}. The client substitutes by
//     placeholder NAME (Cesium's UrlTemplateImageryProvider does), so the
//     template below is still a valid XYZ template — but anyone building a
//     URL by hand will get a wrong tile, not an error, if they swap them.
//  2. Every time-varying layer has a TIME path segment. The literal word
//     "default" resolves server-side to the layer's latest published day,
//     which is what a live globe wants and needs no client change. To show a
//     historical day, replace that segment with an ISO date, YYYY-MM-DD
//     (verified: 2026-09-17 returns a tile). Not every day exists — the
//     capabilities publish gaps — and a missing day returns a transparent
//     tile, not a 404.
//
// Every entry here was verified by fetching a real tile (z=3, x=4, y=2, or a
// polar tile for sea ice) and checking Content-Type image/* and size > 1 KB.
// See TestLiveGeopoliticalOverlays.

// gibsBase is the Web Mercator (EPSG:3857) endpoint of the "best" quality
// chain, which is the one whose tiles line up with ordinary XYZ basemaps.
const gibsBase = "https://gibs.earthdata.nasa.gov/wmts/epsg3857/best"

// gibsURL builds a GIBS tile template. time is "default" for the latest day,
// an ISO date for a fixed day, or "" for layers with no time dimension.
// level is the N in GoogleMapsCompatible_LevelN, which is also the maximum
// zoom the layer serves.
func gibsURL(layer, time string, level int, ext string) string {
	u := gibsBase + "/" + layer + "/default/"
	if time != "" {
		u += time + "/"
	}
	return u + "GoogleMapsCompatible_Level" + strconv.Itoa(level) + "/{z}/{y}/{x}." + ext
}

// GeopoliticalOverlays returns the NASA GIBS raster layers this server knows
// about: nightlights, sea ice, daily true colour and population density.
func GeopoliticalOverlays() []Overlay {
	return []Overlay{
		{
			ID:      "gibs_viirs_nightlights",
			Label:   "Nightlights (VIIRS, last night)",
			URL:     gibsURL("VIIRS_SNPP_DayNightBand_At_Sensor_Radiance", "default", 8, "png"),
			MaxZoom: 8,
			Credit:  "NASA EOSDIS GIBS",
			Description: "At-sensor radiance from the Suomi NPP VIIRS Day/Night Band, " +
				"rendered from the most recent night GIBS has processed (usually last " +
				"night, sometimes the night before). Bright pixels are light reaching " +
				"the satellite: city lighting, gas flares, fishing fleets, wildfire. " +
				"It is NOT electricity supply — cloud blocks lights entirely, moonlight " +
				"and snow brighten whole regions, and aurora and airglow add noise. Read " +
				"a dark city against the previous nights and the cloud cover, not on " +
				"its own. Replace the 'default' path segment with YYYY-MM-DD for a " +
				"specific night.",
			Updated: "daily",
		},
		{
			ID:      "gibs_black_marble_2016",
			Label:   "Black Marble (2016 composite)",
			URL:     gibsURL("VIIRS_Black_Marble", "2016-01-01", 8, "png"),
			MaxZoom: 8,
			Credit:  "NASA EOSDIS GIBS / NASA Earth Observatory",
			Description: "NASA's cloud-free annual composite of VIIRS nightlights for " +
				"2016. Static — it never changes — and useful as the baseline that " +
				"the nightly radiance layer is compared against: what this city " +
				"normally looks like from orbit. A 2012 composite also exists on the " +
				"same layer with TIME 2012-01-01.",
			Updated: "static (2016)",
		},
		{
			ID:      "gibs_sea_ice_concentration",
			Label:   "Sea ice concentration",
			URL:     gibsURL("GHRSST_L4_MUR_Sea_Ice_Concentration", "default", 7, "png"),
			MaxZoom: 7,
			Credit:  "NASA EOSDIS GIBS / JPL MUR SST",
			Description: "Fraction of each ocean pixel covered by sea ice, from the " +
				"GHRSST Level 4 MUR analysis, for the most recent day published " +
				"(typically yesterday). Transparent where there is no ice, so " +
				"mid-latitude tiles are empty; look at the poles. This is an " +
				"analysis product blending passive microwave with a model, not a " +
				"single satellite pass. Replace 'default' with YYYY-MM-DD for a past " +
				"day.",
			Updated: "daily",
		},
		{
			ID:      "gibs_modis_terra_truecolor",
			Label:   "True colour (MODIS Terra, today)",
			URL:     gibsURL("MODIS_Terra_CorrectedReflectance_TrueColor", "default", 9, "jpg"),
			MaxZoom: 9,
			Credit:  "NASA EOSDIS GIBS",
			Description: "What the planet looked like in daylight on the most recent " +
				"day, from the Terra satellite's morning overpass. Smoke plumes, dust " +
				"storms, floods, ash and the swirl of a cyclone are all visible. Within " +
				"the same day the image fills in swath by swath as Terra circles, so " +
				"'today' can have gaps that close over the following hours; strips " +
				"with no data are black. Replace 'default' with YYYY-MM-DD for a past " +
				"day — the archive runs back to February 2000.",
			Updated: "daily, filled in through the day",
		},
		{
			ID:      "gibs_population_density_2020",
			Label:   "Population density (GPW 2020)",
			URL:     gibsURL("GPW_Population_Density_2020", "", 7, "png"),
			MaxZoom: 7,
			Credit:  "NASA EOSDIS GIBS / CIESIN SEDAC",
			Description: "People per square kilometre from the Gridded Population of " +
				"the World v4, 2020 estimate, on a roughly 1 km grid. Static. The " +
				"layer to switch on under a hazard footprint to see how many people " +
				"are inside it. Census-derived, so it counts residents, not where " +
				"people are at any given hour.",
			Updated: "static (2020 estimate)",
		},
	}
}
