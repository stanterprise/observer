package metrics

import (
	"fmt"
	"time"
)

const (
	ResolutionHour = "hour"
	ResolutionDay  = "day"
	ResolutionWeek = "week"

	// AnchorGranularity is the server-owned rolling refresh slot shared by equivalent requests.
	AnchorGranularity = 5 * time.Minute
	MaxWindowSpan     = 366 * 24 * time.Hour
	MaxWindowPoints   = 400
)

// Preset is a server-owned rolling window ending at the shared anchor.
type Preset struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Resolution string `json:"resolution"`
	Buckets    int    `json:"buckets"`
}

var presets = []Preset{
	{ID: "24h", Label: "Last 24 hours", Resolution: ResolutionHour, Buckets: 24},
	{ID: "7d", Label: "Last 7 days", Resolution: ResolutionDay, Buckets: 7},
	{ID: "30d", Label: "Last 30 days", Resolution: ResolutionDay, Buckets: 30},
	{ID: "90d", Label: "Last 90 days", Resolution: ResolutionDay, Buckets: 90},
	{ID: "90d-weekly", Label: "Last 90 days (weekly)", Resolution: ResolutionWeek, Buckets: 13},
}

// DefaultPreset is used when a request names neither a preset nor an absolute window.
const DefaultPreset = "30d"

// Presets returns the supported rolling windows.
func Presets() []Preset { return append([]Preset(nil), presets...) }

// WindowRequest selects either a preset rolling window or an absolute aligned UTC window.
type WindowRequest struct {
	Preset     string     `json:"preset,omitempty"`
	Start      *time.Time `json:"start,omitempty"`
	End        *time.Time `json:"end,omitempty"`
	Resolution string     `json:"resolution,omitempty"`
}

// Window is a normalized half-open UTC measurement window [Start, End) with aligned buckets.
// Cutoff is the data cutoff: End for closed historical windows, the anchor for open windows.
type Window struct {
	Preset     string    `json:"preset,omitempty"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Resolution string    `json:"resolution"`
	Anchor     time.Time `json:"anchor"`
	Cutoff     time.Time `json:"cutoff"`
	// Open windows end at the rolling anchor, so the anchor is part of their identity.
	Open bool `json:"open"`
}

// Bucket is one aligned half-open interval. End is clipped to the window cutoff.
type Bucket struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// AnchorAt floors t to the shared refresh slot in UTC.
func AnchorAt(t time.Time) time.Time {
	return t.UTC().Truncate(AnchorGranularity)
}

// ValidationError is a client-correctable Metrics request error.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func invalid(code, format string, args ...any) error {
	return &ValidationError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// TruncateUTC aligns t to the start of its resolution bucket. Weeks start on Monday, matching
// PostgreSQL date_trunc('week').
func TruncateUTC(t time.Time, resolution string) time.Time {
	t = t.UTC()
	switch resolution {
	case ResolutionHour:
		return t.Truncate(time.Hour)
	case ResolutionDay:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case ResolutionWeek:
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		offset := (int(day.Weekday()) + 6) % 7
		return day.AddDate(0, 0, -offset)
	}
	return t
}

func addResolution(t time.Time, resolution string, n int) time.Time {
	switch resolution {
	case ResolutionHour:
		return t.Add(time.Duration(n) * time.Hour)
	case ResolutionDay:
		return t.AddDate(0, 0, n)
	case ResolutionWeek:
		return t.AddDate(0, 0, 7*n)
	}
	return t
}

func validResolution(resolution string) bool {
	return resolution == ResolutionHour || resolution == ResolutionDay || resolution == ResolutionWeek
}

// NormalizeWindow resolves req against the shared anchor. Rolling presets end at the anchor and
// start at an aligned bucket boundary, so the final bucket is partial. Absolute windows must be
// aligned to their resolution; one ending after the anchor is treated as open at the anchor.
func NormalizeWindow(req WindowRequest, anchor time.Time) (Window, error) {
	anchor = AnchorAt(anchor)
	if req.Start == nil && req.End == nil {
		id := req.Preset
		if id == "" {
			id = DefaultPreset
		}
		for _, preset := range presets {
			if preset.ID != id {
				continue
			}
			if req.Resolution != "" && req.Resolution != preset.Resolution {
				return Window{}, invalid("invalid_window", "preset %q uses %s resolution", preset.ID, preset.Resolution)
			}
			start := addResolution(TruncateUTC(anchor, preset.Resolution), preset.Resolution, -(preset.Buckets - 1))
			return Window{Preset: preset.ID, Start: start, End: anchor, Resolution: preset.Resolution, Anchor: anchor, Cutoff: anchor, Open: true}, nil
		}
		return Window{}, invalid("invalid_window", "unknown window preset %q", id)
	}
	if req.Preset != "" {
		return Window{}, invalid("invalid_window", "use either a preset or start and end, not both")
	}
	if req.Start == nil || req.End == nil {
		return Window{}, invalid("invalid_window", "absolute windows require both start and end")
	}
	resolution := req.Resolution
	if resolution == "" {
		resolution = ResolutionDay
	}
	if !validResolution(resolution) {
		return Window{}, invalid("invalid_window", "unsupported resolution %q; use hour, day or week", resolution)
	}
	start, end := req.Start.UTC(), req.End.UTC()
	if !end.After(start) {
		return Window{}, invalid("invalid_window", "window end must be after start")
	}
	if !TruncateUTC(start, resolution).Equal(start) || !TruncateUTC(end, resolution).Equal(end) {
		return Window{}, invalid("invalid_window", "window start and end must align to %s boundaries in UTC", resolution)
	}
	if end.Sub(start) > MaxWindowSpan {
		return Window{}, invalid("invalid_window", "window span exceeds %d days", int(MaxWindowSpan/(24*time.Hour)))
	}
	if !start.Before(anchor) {
		return Window{}, invalid("invalid_window", "window must start before the current data cutoff %s", anchor.Format(time.RFC3339))
	}
	window := Window{Start: start, End: end, Resolution: resolution, Anchor: anchor, Cutoff: end}
	if end.After(anchor) {
		window.Open = true
		window.Cutoff = anchor
	}
	if points := len(window.Buckets()); points > MaxWindowPoints {
		return Window{}, invalid("invalid_window", "window has %d points; the maximum is %d", points, MaxWindowPoints)
	}
	return window, nil
}

// Buckets lists the aligned buckets covering [Start, Cutoff).
func (w Window) Buckets() []Bucket {
	var buckets []Bucket
	for start := w.Start; start.Before(w.Cutoff); {
		end := addResolution(start, w.Resolution, 1)
		if end.After(w.Cutoff) {
			end = w.Cutoff
		}
		buckets = append(buckets, Bucket{Start: start, End: end})
		start = addResolution(start, w.Resolution, 1)
		if len(buckets) > MaxWindowPoints {
			break
		}
	}
	return buckets
}
