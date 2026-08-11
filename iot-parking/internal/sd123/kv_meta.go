package sd123

type KVMeta struct {
    Key    byte
    Name   string
    ValLen int
}

var KVTable = map[byte]KVMeta{
    0x01: {0x01, "type", 1},
    0x02: {0x02, "protocol_ver", 2},
    0x03: {0x03, "imei", 15},
    0x04: {0x04, "time", 4},
    0x05: {0x05, "frame_id", 8},
    0x06: {0x06, "magnet_state", 1},
    0x07: {0x07, "mag_x", 2},
    0x08: {0x08, "mag_y", 2},
    0x09: {0x09, "mag_z", 2},
    0x0F: {0x0F, "csq", 5},
    0x10: {0x10, "snr", 2},
    0x11: {0x11, "temperature", 1},
    0x12: {0x12, "battery_voltage", 2},
    0x30: {0x30, "conn_signal_strength", 2},
    0x39: {0x39, "state", 1},
    0x50: {0x50, "action_calibrate", 1},
    0x52: {0x52, "action_reboot_mcu", 1},
    0xA0: {0xA0, "ack_state", 1},
    0xFF: {0xFF, "has_more_data", 1},
}

