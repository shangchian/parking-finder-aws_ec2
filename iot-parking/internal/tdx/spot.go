package tdx

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Tainan's four independent lists have different update schedules.
type Feed struct {
	SourceTime string
	Version    int
	Authority  string
	Items      []Item
}
type Point struct{ PositionLat, PositionLon float64 }
type Item struct {
	ParkingSpotID, ParkingSegmentID                                     string
	Position, ParkingSegmentPosition                                    Point
	ParkingSegmentName                                                  struct{ Zh_tw string }
	SpotStatus, DeviceStatus, ServiceStatus, SpaceType, AvailableSpaces *int
	DataCollectTime                                                     string
}
type Snapshot struct {
	StaticSpots, LiveSpots, StaticSegments, LiveSegments Feed
}

// LayerSnapshot is one complete production map layer. Spot snapshots include
// static segment metadata for road names, but no segment observations.
type LayerSnapshot struct {
	Layer    string   `json:"layer"`
	Snapshot Snapshot `json:"snapshot"`
}

func (s Snapshot) feeds() [4]Feed {
	return [4]Feed{s.StaticSpots, s.LiveSpots, s.StaticSegments, s.LiveSegments}
}

type Row struct {
	TrustedUnavailable bool       `json:"trustedUnavailable,omitempty"`
	ID                 string     `json:"id"`
	Level              string     `json:"level"`
	SegmentID          string     `json:"segmentId"`
	Name               string     `json:"name"`
	Lat                float64    `json:"lat"`
	Lng                float64    `json:"lng"`
	Reason             string     `json:"reason"`
	Facts              string     `json:"facts"`
	ObservedAt         *time.Time `json:"observedAt"`
	ValidUntil         *time.Time `json:"validUntil"`
	Available          *int       `json:"available"`
}

func instant(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
func code(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}
func validPoint(p Point) bool {
	return p.PositionLat >= 22 && p.PositionLat <= 24 && p.PositionLon >= 119 && p.PositionLon <= 121.5
}
func key(segment, id string) string { return fmt.Sprintf("%d:%s%s", len(segment), segment, id) }
func observationFacts(i Item) string {
	return fmt.Sprintf("%d/%d/%d/%d", code(i.SpotStatus), code(i.DeviceStatus), code(i.ServiceStatus), code(i.AvailableSpaces))
}
func spotReason(static, live Item) string {
	switch {
	case code(live.DeviceStatus) != 1:
		return "device_unknown"
	case code(live.SpotStatus) == 1:
		return "occupied"
	case code(live.SpotStatus) == 3:
		return "reserved"
	case code(live.SpotStatus) != 2:
		return "unknown"
	case code(live.ServiceStatus) != 1:
		return "closed"
	case code(static.SpaceType) != 1:
		return "restricted"
	default:
		return "vacant"
	}
}
func (s Snapshot) Rows(window time.Duration, now time.Time) ([]Row, error) {
	return s.rows("", window, now)
}

func (s Snapshot) rows(selected string, window time.Duration, now time.Time) ([]Row, error) {
	if window <= 0 {
		return nil, errors.New("invalid freshness window")
	}
	for i, f := range s.feeds() {
		if selected == "spot" && i == 3 || selected == "segment" && i < 2 {
			if f.SourceTime != "" || f.Authority != "" || f.Version != 0 || f.Items != nil {
				return nil, fmt.Errorf("unexpected feed %d in %s snapshot", i, selected)
			}
			continue
		}
		sourceTime := instant(f.SourceTime)
		if f.Authority != "TNN" || len(f.Items) == 0 || sourceTime == nil || sourceTime.After(now) {
			return nil, errors.New("incomplete Tainan feed")
		}
		if selected != "" {
			for _, item := range f.Items {
				if strings.TrimSpace(item.ParkingSegmentID) == "" || (i < 2) != (strings.TrimSpace(item.ParkingSpotID) != "") {
					return nil, fmt.Errorf("invalid item identity in feed %d", i)
				}
			}
		}
	}
	roads := map[string]string{}
	for _, i := range s.StaticSegments.Items {
		roads[i.ParkingSegmentID] = i.ParkingSegmentName.Zh_tw
	}
	var rows []Row
	visible := 0
	for _, layer := range []struct {
		level      string
		base, live Feed
	}{{"spot", s.StaticSpots, s.LiveSpots}, {"segment", s.StaticSegments, s.LiveSegments}} {
		if selected != "" && layer.level != selected {
			continue
		}
		index := map[string]Item{}
		ambiguous := map[string]bool{}
		for _, i := range layer.live.Items {
			k := key(i.ParkingSegmentID, i.ParkingSpotID)
			if prev, ok := index[k]; ok {
				a, b := instant(prev.DataCollectTime), instant(i.DataCollectTime)
				if a != nil && b != nil && b.Before(*a) {
					continue
				}
				if a == nil || b == nil || b.Equal(*a) {
					if observationFacts(i) != observationFacts(prev) || a == nil || b == nil {
						ambiguous[k] = true
					}
				} else {
					delete(ambiguous, k)
				}
			}
			index[k] = i
		}
		static := map[string]Item{}
		bad := map[string]bool{}
		for _, i := range layer.base.Items {
			k := key(i.ParkingSegmentID, i.ParkingSpotID)
			if prev, ok := static[k]; ok && (prev.Position != i.Position || prev.ParkingSegmentPosition != i.ParkingSegmentPosition || code(prev.SpaceType) != code(i.SpaceType)) {
				bad[k] = true
			}
			static[k] = i
		}
		// Keep observation watermarks even while static geometry is missing.
		for k, i := range index {
			if _, ok := static[k]; !ok {
				static[k] = Item{ParkingSegmentID: i.ParkingSegmentID, ParkingSpotID: i.ParkingSpotID}
			}
		}
		sourceTime := instant(layer.live.SourceTime)
		for _, b := range static {
			if strings.TrimSpace(b.ParkingSegmentID) == "" {
				continue
			}
			k := key(b.ParkingSegmentID, b.ParkingSpotID)

			pos := b.Position
			if layer.level == "segment" {
				pos = b.ParkingSegmentPosition
			} else if b.ParkingSpotID == "" {
				continue
			}
			if bad[k] || !validPoint(pos) {
				pos = Point{}
			} else {
				visible++
			}
			r := Row{ID: "tdx:TNN:" + layer.level + ":" + k, Level: layer.level, SegmentID: b.ParkingSegmentID, Name: roads[b.ParkingSegmentID], Lat: pos.PositionLat, Lng: pos.PositionLon, Reason: "unknown"}
			live, ok := index[k]
			if ok {
				r.ObservedAt = instant(live.DataCollectTime)
				r.Facts = observationFacts(live)
				src := sourceTime
				if r.ObservedAt != nil && !r.ObservedAt.After(now) && !src.After(now) {
					until := r.ObservedAt.Add(window)
					if t := src.Add(window); t.Before(until) {
						until = t
					}
					r.ValidUntil = &until
					if layer.level == "spot" {
						r.Reason = spotReason(b, live)
						r.TrustedUnavailable = (r.Reason == "occupied" || r.Reason == "reserved") && code(live.ServiceStatus) == 1 && code(b.SpaceType) == 1
					} else if code(live.ServiceStatus) == 1 && code(live.AvailableSpaces) >= 0 {
						r.Reason = "segment"
						r.Available = live.AvailableSpaces
					}
				}
			}
			if ambiguous[k] {
				r.Reason = "conflict"
				r.Available = nil
			}
			if r.ObservedAt != nil && r.ObservedAt.After(now) {
				r.ObservedAt = nil
			}
			if pos == (Point{}) {
				r.ValidUntil = nil
				r.Available = nil
				r.Reason = "unlocated"
			}
			rows = append(rows, r)
		}
	}
	if visible == 0 {
		return nil, errors.New("no valid Tainan geometry")
	}
	return rows, nil
}

type Bounds struct{ West, South, East, North float64 }

func (b Bounds) valid() bool {
	for _, n := range []float64{b.West, b.South, b.East, b.North} {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return false
		}
	}
	return b.West >= -180 && b.West < b.East && b.East <= 180 && b.South >= -90 && b.South < b.North && b.North <= 90
}
