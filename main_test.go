package main

import (
	"slices"
	"testing"

	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestEmbeddedManifestLoads(t *testing.T) {
	m, err := publicmanifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatalf("LoadWithChecksum: %v", err)
	}
	if m.GetPluginId() != "silo.requests.seerr" {
		t.Fatalf("plugin_id: want silo.requests.seerr got %q", m.GetPluginId())
	}
	caps := m.GetCapabilities()
	if len(caps) != 1 {
		t.Fatalf("want only the request system, got %d", len(caps))
	}
	system := caps[0].GetRequestSystem()
	if caps[0].GetType() != "request_system.v1" || caps[0].GetId() != "requests" || system.GetRevision() != 1 || !system.GetUsesRequesterEmail() || !system.GetWholeSeriesOnly() || !system.GetSupportsRules() || system.GetImportFromRouter() != "seerr" {
		t.Fatalf("unexpected request system capability %v", caps[0])
	}
	if cfg := m.GetGlobalConfigSchema(); len(cfg) != 1 || cfg[0].GetKey() != "seerr" || !cfg[0].GetCheckBeforeSave() || !slices.Equal(cfg[0].GetDestinationFields(), []string{"url"}) {
		t.Fatalf("unexpected Seerr settings %v", cfg)
	}

	serverFields := make(map[string]bool)
	for _, f := range m.GetGlobalConfigSchema()[0].GetAdminForm().GetFields() {
		serverFields[f.GetKey()] = f.GetDynamicOptions() && f.GetDefaultValue().GetStringValue() == "default"
	}
	for _, key := range []string{"radarr_server_id", "radarr_4k_server_id", "sonarr_server_id", "sonarr_4k_server_id"} {
		if !serverFields[key] {
			t.Fatalf("%s must offer server choices with Seerr's default selected", key)
		}
	}
}
