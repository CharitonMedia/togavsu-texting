// Package ids makes UUIDv7 ids in the core's form without importing core internals.
package ids

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"
)

var (
	zero          = int(0)
	one           = zero + 1
	two           = one + one
	uuidTimeBytes = two + two + two
	uuidVariant   = two * two * two
	uuidBytes     = uuidVariant * two
	uuidGroups    = []int{two * two, two, two, two, uuidTimeBytes}
)

// New returns a UUIDv7 for the current time.
func New() string {
	return NewAt(time.Now().UTC())
}

// NewAt returns a UUIDv7 for t.
func NewAt(t time.Time) string {
	b := make([]byte, uuidBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	ts := make([]byte, uuidVariant)
	binary.BigEndian.PutUint64(ts, uint64(t.UnixMilli()))
	copy(b[:uuidTimeBytes], ts[two:])
	b[uuidTimeBytes] = (b[uuidTimeBytes] & 0x0f) | 0x70
	b[uuidVariant] = (b[uuidVariant] & 0x3f) | 0x80
	parts := make([]string, 0, len(uuidGroups))
	var off int
	for _, n := range uuidGroups {
		parts = append(parts, hex.EncodeToString(b[off:off+n]))
		off += n
	}
	return strings.Join(parts, "-")
}
