package sd123

import "testing"

func calcChecksum(b []byte) byte {
	sum := 0
	for _, v := range b {
		sum += int(v)
	}
	return byte(sum % 256)
}

func TestDecodeSD123(t *testing.T) {

	// 資料格式：KVLen, KeyLen, Key, Value
	// Fixture for the current parser: KVLen counts key + value bytes.
	// This unit test does not establish the physical device's wire format.
	// KeyLen: fixed value
	// Key: KV表格的key 欄位資訊
	// Value: KV表格的描述欄位資訊
	bkv := []byte{
		2, 1, 0x01, 0x01,
		3, 1, 0x02, 0x01, 0x09,
		2, 1, 0x06, 0x01,
		2, 1, 0x11, 0x0A,
	}

	chk := calcChecksum(bkv)
	length := len(bkv) + 1

	pkt := []byte{
		0xFC, 0xFE,
		byte(length >> 8), byte(length),
	}
	pkt = append(pkt, bkv...)
	pkt = append(pkt, chk)

	status, needAck, err := DecodeSD123(pkt)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if status == nil || status.FrameType != FrameTypeEvent || status.MagnetState != 1 || !needAck {
		t.Fatalf("unexpected event: status=%+v needAck=%v", status, needAck)
	}

	// A damaged packet must not be accepted as a parking event.
	pkt[len(pkt)-1] ^= 1
	if _, _, err := DecodeSD123(pkt); err == nil {
		t.Fatal("expected checksum error")
	}
}
