package sd123

// SpotStatus is the unified decoded result for SD123-PD02 packets.
type SpotStatus struct {
	// ----- 帧类型 (0x01) -----
	FrameType  int    // 0x01 事件帧、心跳帧...
	FrameName  string // 中文/英文名稱，如 "event_frame", "heartbeat_frame"

	// 原始 type byte（含 bit7 ack/noack）
	RawType byte

	// ----- 協議版本 (0x02) -----
	Protocol int

	// ----- IMEI (0x03) -----
	IMEI string

	// ----- 時間戳 (0x04) -----
	Timestamp int64

	// ----- 外部序號 (0x05) -----
	FrameID string

	// ----- 车辆狀態：磁力車位狀態 (0x06) -----
	MagnetState int    // 0=无车, 1=有车
	MagnetName  string // "vacant" / "occupied"

	// ----- 磁力 XYZ (0x07、0x08、0x09) -----
	MagX int
	MagY int
	MagZ int

	// ----- CSQ (0x0F) -----
	CSQStr string // NB 模組 RSSI

	// ----- SNR (0x10) -----
	SNR int

	// ----- 溫度 (0x11) -----
	Temperature int // int8 + 15

	// ----- 電壓 (0x12) -----
	Battery float32 // volts

	// ----- 信號強度 (0x30) -----
	ConnSignal int

	// ----- 狀態位元 (0x39) -----
	StateBits  byte
	StateDetail string

	ActionCalibrate int  // 0x50 action_calibrate (0/1)
	ActionReboot    int  // 0x52 action_reboot_mcu (0/1)
	AckState        int  // 0xA0 ack_state (0..5)

	// ----- 是否有後續大包 (0xFF) -----
	HasMoreData bool
}
