package pgstore

import (
	"crypto/rand"
	"encoding/hex"
)

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
