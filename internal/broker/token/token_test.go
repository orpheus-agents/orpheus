package token

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCredentials(t *testing.T) {
	raw := base64.URLEncoding.EncodeToString(make([]byte, 32))
	for _, v := range []string{"", raw[:43], raw + "\n", strings.Repeat("!", 44)} {
		if _, err := ParseKey(v); err == nil {
			t.Fatal("accepted malformed signing key")
		}
	}
	key, err := ParseKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := ParseKey(raw)
	sid, id := uuid.New(), uuid.New()
	value := key.Sign(sid, id)
	if value != again.Sign(sid, id) || value == key.Sign(id, sid) {
		t.Fatal("token binding")
	}
	if s, i, ok := again.Verify(value); !ok || s != sid || i != id {
		t.Fatal("invalid round trip")
	}
	other, _ := ParseKey("B" + raw[1:])
	if _, _, ok := other.Verify(value); ok {
		t.Fatal("different key")
	}
	for i := range value {
		ch := "A"
		if value[i] == 'A' {
			ch = "B"
		}
		if _, _, ok := key.Verify(value[:i] + ch + value[i+1:]); ok {
			t.Fatalf("tamper at %d", i)
		}
	}
}
