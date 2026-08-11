package postgres

import (
	"context"
	"iot-parking/pkg/models"
)

func (s *Store) GetLatestSpots(ctx context.Context) ([]models.SpotMsg, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (sid)
			sid,
			status,
			EXTRACT(EPOCH FROM ts)::bigint AS ts,
			ST_Y(geom) AS lat,
			ST_X(geom) AS lng,
			battery
		FROM spot_status_history
		ORDER BY sid, ts DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var spots []models.SpotMsg
	for rows.Next() {
		var m models.SpotMsg
		var lat, lng *float64
		var battery *int
		if err := rows.Scan(&m.SID, &m.Status, &m.TS, &lat, &lng, &battery); err != nil {
			return nil, err
		}
		m.Lat = lat
		m.Lng = lng
		m.Battery = battery
		spots = append(spots, m)
	}
	return spots, nil
}
