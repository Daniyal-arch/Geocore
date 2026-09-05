package feed

import (
	"strconv"
	"strings"
)

// parseFloat converts a string to a float64, reporting failure instead of
// returning a silent zero.
//
// WHY THIS EXISTS: several upstreams send numbers as JSON strings — Launch
// Library sends pad latitude as "28.5618571", NHC sends intensity as "45".
// The naive `v, _ := strconv.ParseFloat(s, 64)` discards the error and yields
// 0 on failure, which puts satellites and launch pads at null island (0°,0°)
// off the coast of Africa. Returning ok forces the caller to decide.
func parseFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
