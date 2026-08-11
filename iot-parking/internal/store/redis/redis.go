package redis
import (
	"context"
	"os"
	"strconv"
	goredis "github.com/redis/go-redis/v9"
	"iot-parking/internal/logging"
	"iot-parking/pkg/models"
	"encoding/json"
)
type Store struct{ rdb *goredis.Client; log *logging.Logger }
func New(addr string, l *logging.Logger) *Store {
	pass := os.Getenv("REDIS_PASS")
	rdb := goredis.NewClient(&goredis.Options{
		Addr:     addr,
		Password: pass, // 使用 .env 裡的密碼
	})
	return &Store{rdb: rdb, log: l}
}
func (s *Store) Close() error { return s.rdb.Close() }
func (s *Store) UpsertSpot(ctx context.Context, m models.SpotMsg) error{
	key:="spot:"+m.SID
	fields:=map[string]string{ "status":m.Status, "ts":strconv.FormatInt(m.TS,10) }
	if m.Lat!=nil { fields["lat"]=strconv.FormatFloat(*m.Lat,'f',-1,64) }
	if m.Lng!=nil { fields["lng"]=strconv.FormatFloat(*m.Lng,'f',-1,64) }
	if m.Battery!=nil { fields["battery"]=strconv.Itoa(*m.Battery) }
	// 寫入 Redis Hash
	if err := s.rdb.HSet(ctx, key, fields).Err(); err != nil { return err }

	// 推播即時更新事件給 API WebSocket
	js, _ := json.Marshal(m)
	if err := s.rdb.Publish(ctx, "spots:updates", js).Err(); err != nil {
		s.log.Warnf("redis publish failed: %v", err)
	}

	return nil
}
// GetAllSpots 回傳所有 spot:* 的狀態
func (s *Store) GetAllSpots(ctx context.Context) ([]map[string]string, error) {
	keys, err := s.rdb.Keys(ctx, "spot:*").Result()
	if err != nil {
		return nil, err
	}
	var spots []map[string]string
	for _, key := range keys {
		data, _ := s.rdb.HGetAll(ctx, key).Result()
		data["sid"] = key[5:]
		spots = append(spots, data)
	}
	return spots, nil
}

// SubscribeSpots 讓 API server 監聽 Redis 的更新通知
func (s *Store) SubscribeSpots() *goredis.PubSub {
	return s.rdb.Subscribe(context.Background(), "spots:updates")
}
