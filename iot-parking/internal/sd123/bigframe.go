package sd123

import "fmt"

const FrameHeader = 0xFCFE

// BigFrame structure:
// [0-1] header = FC FE
// [2-3] length = BKV + checksum (big endian)
// [4..4+length-1] payload = BKV + checksum
func DecodeBigFrame(pkt []byte) ([]byte, error) {

    if len(pkt) < 5 {
        return nil, fmt.Errorf("frame too short")
    }

    // --- header ---
    header := uint16(pkt[0])<<8 | uint16(pkt[1])
    if header != FrameHeader {
        return nil, fmt.Errorf("invalid header")
    }

    // --- length ---
    // length 表示：BKV + checksum 的長度
    length := int(pkt[2])<<8 | int(pkt[3])

    totalFrameSize := 4 + length  // header(2) + len(2) + payload(length)

    if totalFrameSize != len(pkt) {
        fmt.Printf("[BigFrame] WARNING: length mismatch: want=%d got=%d raw=%X\n",
            totalFrameSize, len(pkt), pkt)
        return nil, fmt.Errorf("invalid length")
    }

    // --- payload ---
    payload := pkt[4 : 4+length]

    if len(payload) < 1 {
        return nil, fmt.Errorf("empty payload")
    }

    // checksum 是最後 1 byte
    bkv := payload[:len(payload)-1]
    ck := payload[len(payload)-1]

    // validate checksum
    sum := 0
    for _, v := range bkv {
        sum += int(v)
    }
    if byte(sum%256) != ck {
        fmt.Printf("[BigFrame] WARNING: checksum mismatch (calc=%02X pkt=%02X) raw=%X\n",
            byte(sum%256), ck, pkt)
        return nil, fmt.Errorf("checksum mismatch")
    }

    return bkv, nil
}

