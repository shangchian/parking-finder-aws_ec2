package sd123

import (
	"encoding/binary"
	"fmt"
)

type KV struct {
	Key   byte
	Value []byte
}

/*
正確 BKV 結構：（廠商確認）

[length][key_length][key][value...]

length      = 整個 (key_length + key + value) 長度
key_length  = key 所佔 bytes（本協議 key_length 永遠是 1）
key         = 1 byte（0x01, 0x02, 0x03 ...）
value       = 剩餘 bytes

例如：
04 01 0A 82 EB
↓  ↓  ↓   ↓  ↓
L   KL K   V  V

length = 4
key_length = 1
key = 0x0A
value = 82 EB
*/
func ParseBKV(b []byte) (out []KV, err error) {

	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ParseBKV panic: %v raw=%X", r, b)
		}
	}()

	i := 0
	for i < len(b) {

		// 至少要包含 length + key_length
		if i+2 > len(b) {
			return nil, fmt.Errorf("invalid kv: missing length/key_length at %d", i)
		}

		length := int(b[i])          // bytes of (key_length + key + value)
		keyLen := int(b[i+1])       // normally = 1
		start := i + 2              // start of key
		keyPos := start
		valPos := start + keyLen    // start of value
		end := i + 2 + length       // end of kv (excluded)

		// 基本長度檢查
		if end > len(b) {
			return nil, fmt.Errorf("invalid kv length=%d at %d (end=%d > len=%d)", length, i, end, len(b))
		}

		if keyLen != 1 {
			return nil, fmt.Errorf("unsupported key_length=%d at %d", keyLen, i)
		}

		key := b[keyPos]
		value := b[valPos:end]

		out = append(out, KV{
			Key:   key,
			Value: value,
		})

		i = end // 前進到下一個 kv
	}

	return out, nil
}

// helper functions
func BytesToUint16(b []byte) uint16 {
	return binary.BigEndian.Uint16(b)
}

func BytesToUint32(b []byte) uint32 {
	return binary.BigEndian.Uint32(b)
}

