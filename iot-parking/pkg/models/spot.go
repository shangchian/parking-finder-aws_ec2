package models
type SpotMsg struct {
	SID     string   `json:"sid"`
	Status  string   `json:"status"` // "vacant" | "occupied"
	TS      int64    `json:"ts"`
	Lat     *float64 `json:"lat,omitempty"`
	Lng     *float64 `json:"lng,omitempty"`
	Battery *int     `json:"battery,omitempty"`
}
