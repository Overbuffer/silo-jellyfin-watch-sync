package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestEncodeCatalogManifest(t *testing.T) {
	path := filepath.Join("..", "..", "manifest.json")
	encoded, err := encodeCatalogManifest(path, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	var manifest pluginv1.PluginManifest
	if err := json.Unmarshal(encoded, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.GetPluginId() != "com.overbuffer.jellyfin-watch-sync" || manifest.GetVersion() != "1.2.3" || manifest.GetChecksum() != "" {
		t.Fatalf("manifest identity = %q version = %q checksum = %q", manifest.GetPluginId(), manifest.GetVersion(), manifest.GetChecksum())
	}
}

func TestEncodeCatalogManifestRejectsMissingFile(t *testing.T) {
	if _, err := encodeCatalogManifest(filepath.Join(t.TempDir(), "missing.json"), "1.2.3"); err == nil {
		t.Fatal("missing manifest was accepted")
	}
}
