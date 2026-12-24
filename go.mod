// go.mod declares the module and its dependencies.
//
// Run `go mod tidy` after installing Go — it resolves these, picks compatible
// versions and writes go.sum. The versions below are a starting point; tidy
// will correct them.
module geocore

go 1.23

require (
	github.com/coder/websocket v1.8.15
	github.com/danielgtaylor/huma/v2 v2.26.0
	github.com/go-chi/chi/v5 v5.1.0
	github.com/prometheus/client_golang v1.20.5
	golang.org/x/sync v0.8.0
	golang.org/x/text v0.19.0
	golang.org/x/time v0.5.0
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/klauspost/compress v1.17.10 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/prometheus/client_model v0.6.1 // indirect
	github.com/prometheus/common v0.55.0 // indirect
	github.com/prometheus/procfs v0.15.1 // indirect
	golang.org/x/sys v0.26.0 // indirect
	google.golang.org/protobuf v1.35.1 // indirect
)
