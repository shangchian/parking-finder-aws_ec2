package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"time"
)

func checksum(b []byte) byte {
	sum := 0
	for _, v := range b {
		sum += int(v)
	}
	return byte(sum % 256)
}

func main() {
	// ---- 讀取 IMEI ----
	imei := flag.String("imei", "", "Specify device IMEI (15 digits)")
	magnet := flag.Int("magnet", 1, "Magnet status (0=vacant, 1=occupied)")
	flag.Parse()

	if *imei == "" {
		fmt.Println("❌ Error: IMEI is required.")
		fmt.Println("Usage: /app/send-sd123 --imei=123456789012345")
		os.Exit(1)
	}
	if len(*imei) != 15 {
		fmt.Printf("❌ Error: IMEI must be exactly 15 digits, got %d\n", len(*imei))
		os.Exit(1)
	}

	if *magnet != 0 && *magnet != 1 {
		fmt.Println("❌ Error: magnet must be 0 or 1")
		os.Exit(1)
	}
	
	// ---- 目標 Gateway ----
	dst := "43.206.140.170:5684"

	// ---- IMEI KV（一定要第一個）----
	kvIMEI := []byte{
		18, 1, 0x03, // KVLen=18, keyLen=1, key=0x03
	}

	kvIMEI = append(kvIMEI, []byte(*imei)...)

	// ---- UNIX 時間戳（第二個 KV）----
	now := time.Now().Unix()
	kvTime := []byte{
		7, 1, 0x04,                    // KVLen=6, keyLen=1, key=0x04
		byte(now >> 24),
		byte(now >> 16),
		byte(now >> 8),
		byte(now),
	}

	// 資料格式：KVLen, KeyLen, Key, Value
	// KVLen: KV 總長度
	// LeyLen: fixed value, 固定佔 1 byte
	// Key: 對應 KV 表格 key 欄位
	// Value: 對應 KV 表格 vale 欄位

	// 解析 bkv 的規則：
	// KVLen = KeyLen + ValueLen + 2
	// ValueLen = KVLen - KeyLen - 2
	// Header (KVLen + KeyLen)
	// KeyLen = 1（永遠）
	// checksum = 所有值相加%256
	kvFrame := []byte{4, 1, 0x01, 0x01}
	kvProto := []byte{5, 1, 0x02, 0x01, 0x09}

	// **Magnet controlled by parameter**
	kvMagnet := []byte{4, 1, 0x06, byte(*magnet)}

	kvTemp := []byte{4, 1, 0x11, 0x0A}

	// ---- Combine BKV ----
	bkv := append([]byte{}, kvIMEI...)
	bkv = append(bkv, kvTime...)
	bkv = append(bkv, kvFrame...)
	bkv = append(bkv, kvProto...)
	bkv = append(bkv, kvMagnet...)
	bkv = append(bkv, kvTemp...)

	// ---- BigFrame ----
	chk := checksum(bkv)
	length := len(bkv) + 1

	pkt := []byte{
		0xFC, 0xFE,
		byte(length >> 8), byte(length),
	}
	pkt = append(pkt, bkv...)
	pkt = append(pkt, chk)

	fmt.Printf("Sending packet (%d bytes) to %s\n", len(pkt), dst)
	fmt.Printf("Packet HEX: %X\n", pkt)

	// ---- Send ----
	conn, err := net.Dial("udp", dst)
	if err != nil {
		panic(err)
	}
	defer conn.Close()

	conn.Write(pkt)
	time.Sleep(1 * time.Second)

	fmt.Println("done.")
}

