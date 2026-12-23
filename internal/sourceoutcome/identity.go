package sourceoutcome

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"

	"domains.lst/sub-preprocessor/internal/config"
)

func SourceID(src config.SubscriptionSource) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "source-outcome/source/v1")
	var prefix [8]byte
	for _, value := range [...]string{src.Name, src.URL, src.Body, src.Feed, src.HWID} {
		binary.BigEndian.PutUint64(prefix[:], uint64(len(value)))
		_, _ = h.Write(prefix[:])
		_, _ = io.WriteString(h, value)
	}
	var managed [1]byte
	if src.Managed {
		managed[0] = 1
	}
	_, _ = h.Write(managed[:])
	var digest [sha256.Size]byte
	return hex.EncodeToString(h.Sum(digest[:0]))
}
