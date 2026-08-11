package handler

import (
	"context"
	"encoding/json"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"iot-parking/internal/logging"
	"iot-parking/internal/store/postgres"
	"iot-parking/internal/store/redis"
	"iot-parking/pkg/models"
)

type SpotHandler struct{ log *logging.Logger; pg *postgres.Store; rdb *redis.Store }
func NewSpotHandler(l *logging.Logger, pg *postgres.Store, rdb *redis.Store)*SpotHandler{ return &SpotHandler{log:l, pg:pg, rdb:rdb} }

func (h *SpotHandler) OnMessage(_ mqtt.Client, msg mqtt.Message){
	var m models.SpotMsg
	if err := json.Unmarshal(msg.Payload(), &m); err != nil { h.log.Errorf("bad json on %s: %v", msg.Topic(), err); return }
	if m.SID=="" || m.Status=="" || m.TS==0 { h.log.Warnf("missing fields: %+v", m); return }

	ctx,cancel:=context.WithTimeout(context.Background(),5*time.Second); defer cancel()
	if err:=h.pg.InsertHistory(ctx,m); err!=nil {
		if postgres.IsUniqueViolation(err){ h.log.Debugf("dup ignored sid=%s ts=%d", m.SID, m.TS)
		} else { h.log.Errorf("pg insert: %v", err) }
	} else {
		h.log.Infof("saved sid=%s status=%s ts=%d", m.SID, m.Status, m.TS)
	}
	if err:=h.rdb.UpsertSpot(ctx,m); err!=nil { h.log.Errorf("redis upsert: %v", err) }
}
