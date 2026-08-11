package postgres
import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"iot-parking/internal/logging"
	"iot-parking/pkg/models"
)
type Store struct{ pool *pgxpool.Pool; log *logging.Logger }
func New(url string,l *logging.Logger)(*Store,error){
	cfg,err:=pgxpool.ParseConfig(url); if err!=nil{ return nil,err }
	pool,err:=pgxpool.NewWithConfig(context.Background(),cfg); if err!=nil{ return nil,err }
	return &Store{pool:pool,log:l},nil
}
func (s *Store) Close(){ s.pool.Close() }
func (s *Store) InsertHistory(ctx context.Context, m models.SpotMsg) error{
	if m.Lat!=nil && m.Lng!=nil {
		_,err:=s.pool.Exec(ctx,`
		  INSERT INTO spot_status_history (sid,status,ts,geom,battery,payload)
		  VALUES ($1,$2,to_timestamp($3),ST_SetSRID(ST_MakePoint($4,$5),4326),$6,$7)
		  ON CONFLICT (sid,ts) DO NOTHING`,
		  m.SID,m.Status,m.TS,*m.Lng,*m.Lat,m.Battery,map[string]any{
			"sid":m.SID,"status":m.Status,"ts":m.TS,"lat":m.Lat,"lng":m.Lng,"battery":m.Battery,
		  },
		); return err
	}
	_,err:=s.pool.Exec(ctx,`
	  INSERT INTO spot_status_history (sid,status,ts,battery,payload)
	  VALUES ($1,$2,to_timestamp($3),$4,$5)
	  ON CONFLICT (sid,ts) DO NOTHING`,
	  m.SID,m.Status,m.TS,m.Battery,map[string]any{
		"sid":m.SID,"status":m.Status,"ts":m.TS,"lat":m.Lat,"lng":m.Lng,"battery":m.Battery,
	  },
	); return err
}
func IsUniqueViolation(err error) bool { if err==nil{return false}; return strings.Contains(err.Error(),"duplicate key value") }
func (s *Store) PoolQueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return s.pool.QueryRow(ctx, query, args...)
}
