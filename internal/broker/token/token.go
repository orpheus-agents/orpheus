// Package token binds a broker credential to one session and one service.
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

type Key struct{ key [32]byte }

func ParseKey(raw string) (*Key, error) {
	b, err := base64.URLEncoding.Strict().DecodeString(raw)
	if err != nil || len(b) != 32 || base64.URLEncoding.EncodeToString(b) != raw {
		return nil, errors.New("BROKER_SIGNING_KEY must be a padded base64url encoded 32-byte key")
	}
	return &Key{key: [32]byte(b)}, nil
}

const prefix = "orb1."

var pattern = regexp.MustCompile(regexp.QuoteMeta(prefix) + `[a-zA-Z0-9_-]{43}\.[a-zA-Z0-9_-]{43}`)

// Contains identifies candidate headers, including combined credential values.
// Only Verify authenticates a token.
func Contains(value string) bool { return pattern.MatchString(value) }

func Redact(value, replacement string) string {
	return pattern.ReplaceAllLiteralString(value, replacement)
}

func (k *Key) mac(s string) []byte {
	h := hmac.New(sha256.New, k.key[:])
	h.Write([]byte(s))
	return h.Sum(nil)
}
func (k *Key) Sign(session, service uuid.UUID) string {
	var ids [32]byte
	copy(ids[:16], session[:])
	copy(ids[16:], service[:])
	msg := prefix + base64.RawURLEncoding.EncodeToString(ids[:])
	return msg + "." + base64.RawURLEncoding.EncodeToString(k.mac(msg))
}

func (k *Key) Verify(raw string) (uuid.UUID, uuid.UUID, bool) {
	const end = len(prefix) + 43
	if len(raw) != end+1+43 || !strings.HasPrefix(raw, prefix) || raw[end] != '.' {
		return uuid.Nil, uuid.Nil, false
	}
	enc := base64.RawURLEncoding.Strict()
	sig, err := enc.DecodeString(raw[end+1:])
	if err != nil || !hmac.Equal(sig, k.mac(raw[:end])) {
		return uuid.Nil, uuid.Nil, false
	}
	b, err := enc.DecodeString(raw[len(prefix):end])
	if err != nil || len(b) != 32 {
		return uuid.Nil, uuid.Nil, false
	}
	return uuid.UUID(b[:16]), uuid.UUID(b[16:]), true
}
