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
	// KVLen: don't care
	// KeyLen: fixed value
	// Key: KV表格的key 欄位資訊
	// Value: KV表格的描述欄位資訊
	bkv := []byte{
		4, 1, 0x01, 0x01,
		5, 1, 0x02, 0x01, 0x09,
		4, 1, 0x06, 0x01,
		4, 1, 0x11, 0x0A,
	}

	chk := calcChecksum(bkv)
	length := len(bkv) + 1

	pkt := []byte{
		0xFC, 0xFE,
		byte(length >> 8), byte(length),
	}
	pkt = append(pkt, bkv...)
	pkt = append(pkt, chk)

	_, err := DecodeSD123(pkt)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
}

