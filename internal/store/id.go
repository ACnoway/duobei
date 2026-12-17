package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// NewID generates an opaque random identifier with the given prefix.
func NewID(prefix string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return prefix + "_" + hex.EncodeToString(buf[:])
}

// NowMillis returns current UTC timestamp in Unix milliseconds.
func NowMillis() int64 {
	return time.Now().UTC().UnixMilli()
}
