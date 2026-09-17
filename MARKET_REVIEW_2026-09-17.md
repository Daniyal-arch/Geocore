**GeoCore: current product and practical commercialization review, 17 September 2026**

My recommended first product is **operational disruption monitoring for a regional warehouse, cold-chain or logistics operator**. Combine customer locations and scheduled movements with relevant hazards, then deliver an exception list that assigns responsibility. The highest-value missing data source is the customer's own facility and shipment spreadsheet.

If those buyers are difficult to reach, test **storm inspection prioritization for roofing businesses** or **construction opportunity alerts for one trade in one market**. These have clearer links to revenue-producing work and visible paid competitors. Select one initial workflow; retain GeoCore's broader platform underneath it.

Assumptions: small initial data budget, no confirmed launch geography or customer relationships. Product rankings, proposed prices and validation targets are hypotheses. Competitor prices and case studies demonstrate category spending, not proven demand for GeoCore.

**Current state, checked against implementation and the running local API.**

The code contains 50 distinct feed IDs plus one separately advertised Global Forest Watch deforestation raster overlay. The local server reported 49 feeds, 41 with map points and approximately 94,624 points at the observed snapshot around 13:28 Pakistan time. One feed, `bgp_hijacks`, reported a timeout. `power_plants` is implemented and unconditionally registered in current source but was absent from the running API list; the cause was not established. Four desk feeds and on-demand traffic correctly have no map-point snapshot, so zero-point layers cannot all be treated as failures.

`go test ./...` and `npm run typecheck` passed. The Go tests comprise a small unit suite and opt-in live probes; this was not a fresh check of every upstream. Review covered documentation, server wiring, feed implementations and caching, storage, HTTP API and TypeScript/Cesium source. It did not include a browser interaction test, hosted-production review, sustained uptime measurement or customer interviews.

| Area | What exists | What it means commercially |
|---|---|---|
| Ingestion | Go background polling, source cadence, retry/backoff, streaming support and selected disk caches | A useful foundation for a focused product; no backend rewrite needed |
| Data/API | Normalized points, routes, orbital/gauge elements, raster metadata; snapshots, bounding-box filtering and generated OpenAPI | Useful integration primitives; customer assets and analytical joins are missing |
| Viewer | Ten groups, layer toggles, category filters/styling, details, selected-source time series, imagery and nonspatial desk feeds | Good exploratory coverage; the user still determines business relevance manually |
| History | Latest in-memory snapshots, selected source-provided series, raw caches and short trails | Not a durable event archive or customer audit log |
| Customer workflow | No customer asset upload, saved business geography, impact matching, alert delivery/acknowledgement or report-export workflow found | Main gap between the globe and recurring customer value |
| Commercial delivery | No accounts/tenant separation, billing or customer API access accounting found | Begin with a managed pilot; separate customer access before storing private customer data |

Already implemented coverage includes:

- Hazards: earthquakes, FIRMS fires, NIFC wildfires, NWS/Meteoalarm, GDACS/EONET, cyclones, tsunami messages, storm reports, SIGMETs, volcanoes and aurora.
- Movement/sea/space: civil and military aircraft, AIS vessels, Global Fishing Watch gaps/encounters, ports, buoys, satellites, launches and reentries.
- Infrastructure: cables, power plants, dams, airports, datacenters, internet outages, European grid data, traffic and official cameras.
- Other context: UCDP/GDELT, Ukraine alerts, GPS-interference inference, WHO/UNHCR, cyber indicators, emissions, markets, FRED, prediction markets and headlines.

The word “live” needs qualification. UCDP implementation uses a monthly historical feed with roughly two months' publication lag. GFW events are batch-published and capped at 3,000 records per feed. Ports are embedded static data; Climate TRACE and UNHCR contain annual context; satellites move according to orbital models. A polling interval does not establish observation freshness. The documentation contains older source counts and backlog statuses, so it should be regenerated from code/runtime.

**Three implementation changes matter before selling operational alerts.**

1. `internal/feed/nwsalerts.go` reduces warning polygons to representative points, skips null-geometry zone alerts and filters requests to initial alert messages. Preserve affected polygons, resolve zones and handle updates/cancellations/expiry. A nearby marker is not a reliable test of whether a facility is affected. [NWS geolocation guide](https://www.weather.gov/media/documentation/docs/NWS_Geolocation.pdf)
2. `internal/feed/diskcache.go` can fall back to old disk data while returning success; `internal/store/store.go` then stamps the snapshot with the current time. Record upstream observation/publication time, successful retrieval time, fallback age and coverage separately. A reread cache must not look like a new observation.
3. Store normalized event revisions, customer assets, impact matches and alert outcomes durably. Current visual trails retain at most 40 positions for 600 objects per selected feed and expire after 15 minutes of inactivity; they do not provide an operational history.

Do not infer actual dependencies from proximity. A factory near a power plant does not identify its electricity supplier. A vessel near a port does not identify a customer's shipment. Obtain these links from the customer or an entitled operational source.

**Ranked offers and actual buyers.** All proposed prices below are experiments in USD, not forecasts or validated willingness to pay.

| Priority | User / budget owner | What they pay for | Additional data | Initial price test |
|---|---|---|---|---|
| 1: Site disruption watch | Warehouse/cold-chain operations manager; owner or head of operations | Daily exception list and timely alerts for their own sites, with ownership and acknowledgement | Customer sites/thresholds, forecasts, affected-area geometry and selected river/road feeds | $150–500/month for a scoped 20–100-site service |
| 2: Storm inspection prioritization | Roofing-company owner or restoration operations manager | Ranked existing-customer properties to inspect after storms | MRMS hail swaths, customer prior-job addresses, building/parcel geometry and roof history where available | $79–199/month for one territory |
| 3: Construction opportunity watch | Equipment/dumpster rental branch manager, materials sales manager, specialist subcontractor owner | Qualified local projects at a commercially relevant stage | Planning applications, permits, status changes, contractors and available business contacts | $99–249/month for one trade and market |
| 4: Freight corridor exceptions | Forwarder owner or importer's logistics coordinator | Their shipments affected by closures, changed milestones or port notices | Customer bookings/routes/time windows, entitled carrier milestones, terminal notices | $250–750/month after a pilot funds integration/data |
| 5: Crop sourcing-area watch | Rice mill/processor procurement manager or exporter | Weekly anomalies showing where to call suppliers or inspect sourcing areas | Supplier/field boundaries, crop calendar, rainfall/vegetation history and relevant local prices/arrivals | Start as a scoped paid briefing; establish price locally |

Tomorrow.io markets property-level weather monitoring and preparation workflows; Everbridge documents the communication requirements of the 25-building Stockley Park estate. These support the site-monitoring category, while leaving the affordability of a small-business product unproven. [Tomorrow.io](https://www.tomorrow.io/solutions/real-estate-asset-management/), [Stockley Park](https://www.everbridge.com/resource/business-continuity-stockley-park-case-study/)

HailTrace lists weather-history reports at $40, reviewed reports at $150 and certified reports at $1,000. Higher prices include expertise GeoCore does not provide. Start with inspection prioritization and sourced histories; radar-estimated hail is not proof of roof damage. [HailTrace reports](https://hailtrace.com/hail-reports)

ConstructConnect lists Starter at $129/month per market and Professional from $199/month per market billed annually. Shovels documents entry Online/API plans from $599/month. An initial GeoCore offer needs specialization in trade, location and timing. An HVAC permit may mean the installer is already selected; earlier planning applications matter for specification-stage selling, while later mobilization may still be useful for rental suppliers. [ConstructConnect pricing](https://www.constructconnect.com/pricing), [Shovels pricing](https://docs.shovels.ai/docs/knowledge-base/getting-started/pricing-structure), [planning-stage data](https://www.shovels.ai/blog/decisions-api-launch/)

**Specific data additions, in practical order.**

| Addition | Cadence/coverage and access | Revenue-producing output |
|---|---|---|
| Customer CSV/Excel/GeoJSON | Customer facilities, suppliers, routes, bookings, criticality, responsible person and operating thresholds; updated when operations change | Connect an event to the buyer's business; no third-party acquisition fee |
| Hourly weather forecasts | NWS forecast/grid endpoints for US; commercial Open-Meteo for convenient international access; direct ECMWF if scale justifies integration | Upcoming rain/wind/heat/snow thresholds at named sites |
| Complete warning polygons/zones and NIFC/WFIGS fire perimeters | Enhance existing US hazard feeds; preserve the observation time as well as feed refresh time | Asset/route intersection with affected areas |
| GloFAS river-flow forecast + JRC flood hazard maps | Daily GloFAS forecast; static JRC exposure context. Open-Meteo implementation offers approximately 5 km river discharge and a 30-day forecast | Flag exposed sites near a relevant forecast river-flow anomaly; not building-level inundation |
| One region's road closures, e.g. 511NY | Approved free commercial developer access; 10 calls/minute; regional coverage | Match incidents/restrictions to the customer's planned route and time |
| NOAA MRMS MESH and accumulated hail swaths | US radar coverage; roughly 1 km estimates, two-minute MESH updates | Inspection shortlist intersected with a roofer's existing customer book |
| Planning applications/agendas + building permits | Selected municipality; NYC DOB NOW approved permits is a daily-updated example | Qualified leads with project stage, trade relevance, company, source document and change |
| Entitled carrier milestones following DCSA conventions | Carrier/account-specific events. DCSA is a standard, not free access to shipment data | Booking-level exceptions and changed customer delivery expectations |

NWS explicitly permits use for any purpose. Open-Meteo's **free hosted API is noncommercial** even though its data is CC BY 4.0; purchase commercial service access or use an appropriate direct source. ECMWF open forecasts permit commercial use, but ingestion and hosting still cost engineering and infrastructure. [NWS API](https://www.weather.gov/documentation/services-web-api), [Open-Meteo plans](https://open-meteo.com/en/pricing), [ECMWF open data](https://www.ecmwf.int/en/forecasts/datasets/open-data)

JRC maps are CC BY 4.0 but explicitly not official hazard maps. River discharge must be matched to the right river and cannot be presented as water depth in a warehouse. [Flood API](https://open-meteo.com/en/docs/flood-api), [JRC dataset](https://data.jrc.ec.europa.eu/dataset/jrc-floods-floodmapgl_rp50y-tif)

511NY requires developer approval and compliance with its distribution agreement. OSM can supply road geometry under ODbL obligations; it does not supply dependable live closures or unlimited hosted infrastructure. [511NY resources](https://www.511ny.org/developers/resources), [agreement](https://www.511ny.org/developers/daa), [OSM licence](https://www.openstreetmap.org/copyright)

Sources for the alternative workflows: [NOAA MESH](https://vlab.noaa.gov/web/wdtd/-/maximum-estimated-size-of-hail-mes-2), [NYC permits](https://data.cityofnewyork.us/Housing-Development/DOB-NOW-Build-Approved-Permits/rbx6-tga4/data), [NYC open-data FAQ](https://www.nyc.gov/opendata/get-started/FAQs), [DCSA implementation guide](https://reference.dcsa.org/content/standards/guidelines/implementation-guides/implementing-track-and-trace).

Utility outages are a later addition for cold storage or retail chains, conditional on regional access. UK Power Networks' Live Faults dataset currently requires registration and its individual licence needs verification. A utility incident does not confirm that a particular building lost power; customer UPS/power telemetry can resolve that uncertainty. [UKPN Live Faults](https://ukpowernetworks.opendatasoft.com/explore/assets/ukpn-live-faults/)

For crop sourcing, use Sentinel and CHIRPS only after obtaining supplier/field geography and identifying a seasonal procurement decision. CHIRPS v3 preliminary data follows five-day periods; it is not an instant stream. Avoid promising unvalidated yield or disease predictions. [Copernicus access](https://www.copernicus.eu/en/terms-use/how-access-data), [CHIRPS v3](https://www.chc.ucsb.edu/data/chirps3)

**Pakistan is viable if buyer access is stronger there.** Interview a cold-store operator, regional distributor, warehouse group or forwarder and use its footprint to choose the first corridor. PMD's Flood Forecasting Division already publishes river flows, bulletins and forecasts; NDMA already provides public disaster alerts. GeoCore's contribution should be matching those notices to customer facilities and responsibilities. Commercial machine-access/reuse arrangements for these portals were not verified; initially use links or an agreed feed rather than assuming unrestricted scraping. Preserve district-level uncertainty. [PMD FFD](https://ffd.pmd.gov.pk/), [NDMA alerts](https://report.ndma.gov.pk/)

**Material commercial-rights issues in existing or tempting new feeds.**

| Source | Practical issue |
|---|---|
| adsb.fi | Open data is personal/noncommercial. Obtain permission or replace/omit it in a commercial offering. [Official terms](https://github.com/adsbfi/opendata/blob/main/README.md) |
| OpenSky | Commercial and operational REST use require written licensing. A working account is not a commercial licence. [Terms](https://opensky-network.org/about/terms-of-use) |
| Global Fishing Watch APIs | Default access is noncommercial; custom arrangements are limited and require discussion. [Commercial FAQ](https://globalfishingwatch.org/faqs/can-i-use-global-fishing-watch-apis-for-commercial-purposes/) |
| ip-api free endpoint | No commercial use; it is an underlying geolocation dependency of several layers. [Documentation](https://ip-api.com/docs/api:json) |
| ACLED | Corporate licensing and derivative/redistribution restrictions. Do not assume it is a free paid-dashboard feed. [EULA](https://acleddata.com/eula) |
| IMF PortWatch | IMF requests permission for potential commercial reuse. Useful aggregate port context, not live customer container ETA. [Terms](https://www.imf.org/en/about/copyright-and-terms) |
| PowerOutage.us API | Default terms restrict third-party publication/distribution. Negotiate embedded-product rights. [Terms](https://poweroutage.us/legal/apitermsofuse) |
| Current Esri basemap URLs | Legacy anonymous URLs being reachable does not establish commercial entitlement. Use appropriate authenticated services/account or an alternative. [Migration guidance](https://www.esri.com/arcgis-blog/products/developers/developers/open-source-developers-time-to-upgrade-to-the-new-arcgis-basemap-layer-service), [current tile service](https://developers.arcgis.com/rest/static-basemap-tiles/) |

This is a targeted review, not a completed licence audit of all feeds. Record commercial use, embedded display, raw redistribution, derivatives, retention and attribution separately for sources included in a paid package.

**Minimum sellable workflow.** Keep Go ingestion and the Cesium map. Add customer data import, an affected-assets table, configurable rules, source evidence, persistent event revisions and alert delivery/acknowledgement. A database with spatial support is appropriate when polygon/route matching becomes central; the current in-memory viewer path can remain. Start with ordinary exports and email or another agreed channel. Manual onboarding and invoicing are sufficient for validation; an AI assistant can follow once customers have useful questions to ask.

The record to sell is: **customer asset/order → relevant event → time window → source/freshness → reason for match → responsible person → acknowledgement/outcome**.

A hypothetical alert: “Warehouse W-12 is inside an active official warning area until 18:00. Review outbound handling against your wet-weather procedure. Assigned to the site manager.” A proximity match should say “nearby” and explain the distance rather than assert impact.

**First-revenue plan.**

1. Days 1–7: interview ten people in one role. Ask about a recent disrupted operation or missed sale, their existing spreadsheet/messages, the decision that better information could change, and who approves spending.
2. Days 8–14: obtain a small authorized customer dataset and manually produce the actual exception/lead list with source evidence. Ask three prospects to buy a four-week pilot with explicit scope and a real price.
3. Days 15–30: automate that output, adding the one source that changes the decision. Address geometry, freshness and commercial-use requirements for the included feeds.
4. Days 31–60: measure usefulness, false alarms, actions, support effort and costs; ask for renewal. Three paid pilots and two renewals is a reasonable chosen go/no-go target, not a forecast.

Ten retained customers at $249/month would yield $2,490 monthly revenue before costs. This is arithmetic, not a customer-acquisition forecast. Include data rights, hosting, maps, notifications, payment fees and founder support time in profitability. Do not purchase global AIS or other large fixed data commitments before a customer-funded use case exists.

I would defer more satellites, generalized cyber/news feeds, market gauges and GBFS during this validation. Add a source when it changes a recurring decision for a reachable buyer or improves an output that buyer will pay to receive.
