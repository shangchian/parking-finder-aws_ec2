package sd123

import (
	"encoding/hex"
	"fmt"
)

// -------------------------------------------------------------
// 帧类型（低 4 bits, bit3~bit0） — 依 7 張圖片彙整
// -------------------------------------------------------------
const (
	FrameTypeEvent       = 0x01 // 事件帧
	FrameTypeHeartbeat   = 0x02 // 心跳帧
	FrameTypeConfig      = 0x03 // 设置帧（平台下行 / MCU 反馈）
	FrameTypeAttribute   = 0x04 // 属性帧
	// 0x05: 查询帧（目前沒用）
	// 0x06: OTA 帧
	// 0x07: 厂测帧
	// 0x08: 脉数据帧（校准波形）
	FrameTypeDebug       = 0x09 // 调试帧
	// 0x0A: 预留 / 其他
	FrameTypeSensorEvent = 0x0B // 传感器事件帧
)

// DecodeSD123 returns:
// *SpotStatus  → 若是「事件相關」等上行帧就填好資料（只要能 parse BKV 就不為 nil）
// bool         → 此帧是否「需要平台回 ACK」(type.bit7 == 0)
// error        → 解析過程中真正的錯誤（panic / BigFrame 結構錯誤）
//
// BigFrame 結構：
//   0-1 : 0xFCFE (header)
//   2-3 : length (uint16, 含 length 自己 + BKV + checksum)
//   4.. : BKV... + checksum(1 byte, 對 BKV 求和 % 256)
func DecodeSD123(pkt []byte) (*SpotStatus, bool, error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[SD123] PANIC RECOVERED: %v raw=%X\n", r, pkt)
		}
	}()

	// 1) 解析 BigFrame → 取得 BKV 原始 bytes（不含 checksum）
	bkvBytes, err := DecodeBigFrame(pkt)
	if err != nil {
		// BigFrame 不合法時，不進解析流程
		fmt.Printf("[SD123] Invalid BigFrame: %v raw=%X\n", err, pkt)
		// BigFrame 錯誤才真的回 error
		return nil, false, err	
	}

	if len(bkvBytes) < 2 {
		fmt.Printf("[SD123] BKV too short (%d bytes), raw=%X\n", len(bkvBytes), pkt)
		return nil, false, fmt.Errorf("bkv too short")
	}

	// 2) BKV 解析
	kvs, err := ParseBKV(bkvBytes)
	if err != nil {
		fmt.Printf("[SD123] ParseBKV ERROR: %v raw=%X\n", err, pkt)
		return nil, false, err
	}

	// 3) 抓出 type（Key = 0x01）
	var rawType byte = 0xFF
	for _, kv := range kvs {
		if kv.Key == 0x01 && len(kv.Value) >= 1 {
			rawType = kv.Value[0]
			break
		}
	}

	if rawType == 0xFF {
		fmt.Printf("[SD123] No Type KV found raw=%X\n", pkt)
		return nil, false, fmt.Errorf("no type kv")
	}

	// type bit 定義（見 KV 表格）：
	// bit7: 0 = ack（需要回 ACK）, 1 = noack（不需要回 ACK）
	// bit6~bit4: 預留
	// bit3~bit0: 帧类型（01 事件, 02 心跳, 03 设置, 04 属性, 09 调试, 0B 传感器事件 ...）
	frameType := int(rawType & 0x0F)
	needAck := (rawType & 0x80) == 0 // ★ 0 表示「需要回 ACK」

	typeName := decodeFrameType(frameType)

	fmt.Printf("[SD123] Type raw=0x%02X frameType=0x%02X(%s) needAck=%v\n",
		rawType, frameType, typeName, needAck)

	// 4) 建立 SpotStatus，將所有共通欄位填入
	s := &SpotStatus{
		FrameType: frameType,
		FrameName: typeName,
		RawType:   rawType,
	}

	for _, kv := range kvs {
		meta, ok := KVTable[kv.Key]
		if !ok {
			// 未在 KVTable 定義的 key，略過即可
			fmt.Printf("[SD123] Unknown Key=0x%02X len=%d (ignored)\n", kv.Key, len(kv.Value))
			continue
		}

		if len(kv.Value) < meta.ValLen {
			fmt.Printf("[SD123] Invalid length key=0x%02X want=%d got=%d raw=%X\n",
				kv.Key, meta.ValLen, len(kv.Value), pkt)
			continue
		}

		switch meta.Key {

		// -----------------------------
		// 0x01 type（原始 type byte）
		// -----------------------------
		case 0x01:
			// already stored in s.RawType, keep for completeness if needed later
		// -----------------------------
		// 0x02 協議版本 (uint16, BE)
		// -----------------------------
		case 0x02: // protocol_ver (uint16, BigEndian)
			s.Protocol = int(BytesToUint16(kv.Value))

		// -----------------------------
		// 0x03 IMEI（ASCII 字串）
		// -----------------------------
		case 0x03:
			s.IMEI = string(kv.Value)

		// -----------------------------
		// 0x04 時間戳（Unix 秒, uint32）
		// -----------------------------
		case 0x04:
			s.Timestamp = int64(BytesToUint32(kv.Value))

		// -----------------------------
		// 0x05 FrameID (流水號，8 bytes buffer)
		// -----------------------------
		case 0x05:
			s.FrameID = hex.EncodeToString(kv.Value)

		// -----------------------------
		// 0x06 車位磁場狀態（事件 / 心跳）
		// 0 = 無車, 1 = 有車
		// -----------------------------
		case 0x06:
			s.MagnetState = int(kv.Value[0])
			s.MagnetName = decodeMagnetState(s.MagnetState)

		// -----------------------------
		// 0x07 / 0x08 / 0x09 磁場 XYZ (int16)
		// -----------------------------
		case 0x07:
			s.MagX = int(int16(BytesToUint16(kv.Value)))
		case 0x08:
			s.MagY = int(int16(BytesToUint16(kv.Value)))
		case 0x09:
			s.MagZ = int(int16(BytesToUint16(kv.Value)))

		// -----------------------------
		// 0x0F CSQ (字串)
		// -----------------------------
		case 0x0F:
			s.CSQStr = string(kv.Value)

		// -----------------------------
		// 0x10 SNR (int16, NB 連接參數)
		// -----------------------------
		case 0x10:
			s.SNR = int(int16(BytesToUint16(kv.Value)))

		// -----------------------------
		// 0x11 溫度(int8) + 15 = 攝氏
		// -----------------------------
		case 0x11:
			s.Temperature = int(int8(kv.Value[0])) + 15

		// -----------------------------
		// 0x12 電池電壓 mV (uint16)
		// -----------------------------
		case 0x12:
			s.Battery = float32(BytesToUint16(kv.Value)) / 1000.0

		// -----------------------------
		// 0x30 NB 信號強度 RSRP (int16)
		// -----------------------------
		case 0x30:
			s.ConnSignal = int(int16(BytesToUint16(kv.Value)))

		// -----------------------------
		// 0x39 設備狀態 bits
		// -----------------------------
		case 0x39:
			s.StateBits = kv.Value[0]
			s.StateDetail = decodeStateBits(kv.Value[0])

		// -----------------------------
		// 0x50 觸發校準（平台下行用）
		// -----------------------------
		case 0x50:
			s.ActionCalibrate = int(kv.Value[0]) // bool enum, 0/1

		// -----------------------------
		// 0x52 觸發設備重啟（平台下行用）
		// -----------------------------
		case 0x52:
			s.ActionReboot = int(kv.Value[0])

		// -----------------------------
		// 0xA0 ack_state（MCU 回覆平台配置 / 重啟指令）
		// -----------------------------
		case 0xA0:
			s.AckState = int(kv.Value[0])

		// -----------------------------
		// 0xFF has_more_data
		// -----------------------------
		case 0xFF:
			s.HasMoreData = kv.Value[0] == 1
		}
	}

	return s, needAck, nil
}

// -------------------------------------------------------------
// BuildAckFrame: 依「上行帧」生成平台 ACK 帧
//
// 事件帧：   MCU 上行 type=0x01 → ACK type=0x81
// 心跳帧：   MCU 上行 type=0x02 → ACK type=0x82
// 属性帧：   MCU 上行 type=0x04 → ACK type=0x84
// 调试帧：   MCU 上行 type=0x09 → ACK type=0x89
// 传感器事件帧： MCU 上行 type=0x0B → ACK type=0x8B
//
// ACK BKV 結構（依事件 / 心跳 / 属性 / 传感器事件說明表）：
//   0x01 type        1 byte = 0x80 | frameType
//   0x02 protocol_ver 2 bytes
//   0x03 imei        15 bytes
//   0x04 time         4 bytes (Unix)
//   0x05 frame_id     8 bytes (如果有；沒有可以不帶)
//   0xFF has_more_data 1 byte (0)
// -------------------------------------------------------------
func BuildAckFrame(s *SpotStatus) []byte {

	bkv := []byte{}

	// type = 0x80 | 低 4 bits 帧类型
	ackType := byte(0x80 | (byte(s.FrameType) & 0x0F))
	bkv = append(bkv, 0x01, 0x01, ackType)

	// protocol_ver
	bkv = append(bkv, 0x02, 0x02)
	bkv = append(bkv, byte(s.Protocol>>8), byte(s.Protocol))

	// imei
	imeiBytes := []byte(s.IMEI)
	if len(imeiBytes) > 15 {
		imeiBytes = imeiBytes[:15]
	}
	bkv = append(bkv, 0x03, byte(len(imeiBytes)))
	bkv = append(bkv, imeiBytes...)

	// time
	t := uint32(s.Timestamp)
	bkv = append(bkv, 0x04, 0x04)
	bkv = append(bkv, byte(t>>24), byte(t>>16), byte(t>>8), byte(t))

	// frame_id（如果有，就照表格帶 0x05；沒有可以略過）
	if s.FrameID != "" {
		frameIDBytes, _ := hex.DecodeString(s.FrameID)
		if len(frameIDBytes) > 0 {
			bkv = append(bkv, 0x05, byte(len(frameIDBytes)))
			bkv = append(bkv, frameIDBytes...)
		}
	}

	// has_more_data = 0
	bkv = append(bkv, 0xFF, 0x01, 0x00)

	// checksum = sum(BKV) % 256
	sum := 0
	for _, v := range bkv {
		sum += int(v)
	}
	ck := byte(sum % 256)

	// frame length = 2(bytes length field) + len(BKV) + 1(checksum)
	length := 2 + len(bkv) + 1

	out := []byte{
		0xFC, 0xFE,                   // header
		byte(length >> 8), byte(length), // length
	}
	out = append(out, bkv...)
	out = append(out, ck)

	return out
}

func decodeFrameType(t int) string {
	switch t {
	case FrameTypeEvent:
		return "event_frame" // 事件帧
	case FrameTypeHeartbeat:
		return "heartbeat" // 心跳帧
	case FrameTypeConfig:
		return "config" // 设置帧
	case FrameTypeAttribute:
		return "attribute" // 属性帧
	case FrameTypeDebug:
		return "debug" // 调试帧
	case FrameTypeSensorEvent:
		return "sensor_event" // 传感器事件帧
	default:
		return "unknown"
	}
}

func decodeMagnetState(v int) string {
	if v == 1 {
		return "occupied"
	}
	return "vacant"
}

func decodeStateBits(b byte) string {
	return fmt.Sprintf(
		"bit7:%d bit6:%d bit5:%d bit4:%d bit3:%d bit2:%d bit1:%d bit0:%d",
		(b>>7)&1, (b>>6)&1, (b>>5)&1, (b>>4)&1,
		(b>>3)&1, (b>>2)&1, (b>>1)&1, b&1,
	)
}

