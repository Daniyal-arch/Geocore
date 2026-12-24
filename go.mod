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
	golang.org/x/text v0.19.0
)

require golang.org/x/sync v0.8.0 // indirect
