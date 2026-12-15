package main

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrokerCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orpheus.toml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_CONFIG_FILE", path)
	t.Setenv("DATABASE_URL", "postgres://localhost/broker")
	t.Setenv("ENV_ENCRYPTION_KEY", "")
	t.Setenv("BROKER_SIGNING_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"broker"}, io.Discard); err == nil || !strings.Contains(err.Error(), "BROKER_SIGNING_KEY") {
		t.Fatal(err)
	}
	t.Setenv("BROKER_SIGNING_KEY", base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err := run(ctx, []string{"broker"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}
