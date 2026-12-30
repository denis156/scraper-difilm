package vidlink

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"time"

	"golang.org/x/crypto/nacl/secretbox"
)

// tokenKey is Vidlink's public client-side key (shared by community
// decryptors such as walterwhite-69/Vidlink.pro-Decryptor). The token is not a
// secret; it only tells the API which TMDB ID and expiry we want.
var tokenKey = mustKey("c75136c5668bbfe65a7ecad431a745db68b5f381555b38d8f6c699449cf11fcd")

// tokenTTLSeconds is added to the current Unix time before sealing, matching
// the web player's token (now + 480 seconds).
const tokenTTLSeconds = 480

func mustKey(encoded string) [32]byte {
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw) != 32 {
		panic("vidlink: invalid token key")
	}
	var key [32]byte
	copy(key[:], raw)
	return key
}

// encodeToken builds the XSalsa20-Poly1305 token expected by Vidlink's
// /api/b/... endpoints: base64url(nonce || secretbox(id || uint64be(now+480))).
// The nonce is 24 zero bytes, exactly like the web player.
func encodeToken(id string, now time.Time) string {
	var nonce [24]byte
	var expiry [8]byte
	binary.BigEndian.PutUint64(expiry[:], uint64(now.Unix()+tokenTTLSeconds))

	plain := make([]byte, 0, len(id)+len(expiry))
	plain = append(plain, id...)
	plain = append(plain, expiry[:]...)

	sealed := secretbox.Seal(nil, plain, &nonce, &tokenKey)
	out := make([]byte, 0, len(nonce)+len(sealed))
	out = append(out, nonce[:]...)
	out = append(out, sealed...)
	return base64.RawURLEncoding.EncodeToString(out)
}
