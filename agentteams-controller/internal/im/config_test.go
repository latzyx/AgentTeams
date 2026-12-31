package im

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSeedsFileAndInline(t *testing.T) {
	registerStubPlatforms()
	dir := t.TempDir()
	path := filepath.Join(dir, "im.json")
	fileDoc := `{"channels":[{"id":"file-channel","platform":"mock","enabled":true,"credentials":{"token":"file-secret"},"routes":[{"name":"default","target":{"kind":"room","name":"!r:x"}}]}]}`
	if err := os.WriteFile(path, []byte(fileDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Enabled:      true,
		MockMode:     true,
		ConfigFile:   path,
		ChannelsJSON: `{"channels":[{"id":"inline-channel","platform":"mock","routes":[{"name":"default","target":{"kind":"worker","name":"w1"}}]}]}`,
	}
	seeds, err := cfg.LoadSeeds()
	if err != nil {
		t.Fatalf("load seeds: %v", err)
	}
	if len(seeds) != 2 || seeds[0].ID != "file-channel" || seeds[1].ID != "inline-channel" {
		t.Fatalf("seeds: %+v", seeds)
	}
	svc := NewService(cfg, NewMemoryStore(), NewMemorySecretStore())
	if err := svc.SeedChannels(context.Background(), seeds); err != nil {
		t.Fatalf("seed: %v", err)
	}
	creds, err := svc.loadCredentials(context.Background(), "file-channel")
	if err != nil || creds["token"] != "file-secret" {
		t.Fatalf("seed credentials: %v %+v", err, creds)
	}
}

func TestLoadSeedsRejectsInvalidChannel(t *testing.T) {
	registerStubPlatforms()
	cfg := Config{Enabled: true, MockMode: true, ChannelsJSON: `{"channels":[{"id":"Bad ID","platform":"mock"}]}`}
	seeds, err := cfg.LoadSeeds()
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	svc := NewService(cfg, NewMemoryStore(), NewMemorySecretStore())
	err = svc.SeedChannels(context.Background(), seeds)
	if err == nil || !strings.Contains(err.Error(), "Bad ID") {
		t.Fatalf("expected invalid channel error, got %v", err)
	}
}
