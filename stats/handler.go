package stats

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

//go:embed dashboard.html
var dashboard []byte

// maxPoints is the most samples sent for a chart.
const maxPoints = 360

// DashboardHandler serves the dashboard page.
func (h *History) DashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/stats" {
		http.Redirect(w, r, "/stats", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(dashboard)
}

type dataResponse struct {
	Version  string   `json:"version,omitempty"`
	Interval int64    `json:"interval_seconds"`
	Samples  []Sample `json:"samples"`
}

// DataHandler serves the samples of the last ?range=<seconds> (default 6
// hours) as JSON.
func (h *History) DataHandler(version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d := 6 * time.Hour
		if s, err := strconv.ParseInt(r.URL.Query().Get("range"), 10, 64); err == nil && s > 0 {
			d = time.Duration(s) * time.Second
		}
		// One extra point, to compute the first increase.
		samples := h.Samples(d+h.opts.Interval, maxPoints+1)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(dataResponse{
			Version:  version,
			Interval: int64(h.opts.Interval / time.Second),
			Samples:  samples,
		})
	}
}
