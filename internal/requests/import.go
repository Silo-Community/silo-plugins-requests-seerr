package requests

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/router"
	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// PlanImport only translates settings. Silo binds the saved address and
// credentials to the connection ID and checks the proposed configuration.
func (*Server) PlanImport(_ context.Context, req *v1.PlanRequestImportRequest) (*v1.PlanRequestImportResponse, error) {
	refuse := func(problem string) (*v1.PlanRequestImportResponse, error) {
		return &v1.PlanRequestImportResponse{Problem: problem}, nil
	}
	if len(req.GetConnections()) != 1 || req.Connections[0].GetId() == "" {
		return refuse("Import requires one enabled Seerr connection. Keep built-in routing to use several Seerr instances.")
	}
	source := req.Connections[0]
	media := source.GetSupportedMediaTypes()
	original := source.GetConfig().AsMap()
	config := map[string]any{"media": "both", "requester_mode": "admin"}
	for _, name := range media {
		if name != "movie" && name != "series" {
			return refuse("Seerr only handles movies and series.")
		}
	}
	if len(media) == 1 {
		config["media"] = media[0]
	}
	for _, key := range []string{"supports_4k", "auto_approve", "require_mapped_user"} {
		// The legacy router interprets an absent switch as off.
		config[key] = original[key] == true
	}
	if mode := original["requester_mode"]; mode != nil && mode != "" {
		if mode != "admin" && mode != "mapped" {
			return refuse("Check the requester setting on the Seerr connection.")
		}
		config["requester_mode"] = mode
	}
	for _, key := range serverKeys {
		value, ok := legacyPick(original, key)
		if !ok {
			return refuse("Check the Radarr and Sonarr servers on the Seerr connection.")
		}
		config[key] = value
	}

	// A rule without a server override inherits the old connection's pick,
	// even if Everything else changes that pick for unmatched titles.
	base := maps.Clone(config)
	out := &v1.PlanRequestImportResponse{}
	fallback := map[string]bool{}
	for _, r := range req.GetRoutes() {
		kind := r.GetMediaType()
		if (kind != "movie" && kind != "series") || (len(media) > 0 && !slices.Contains(media, kind)) {
			return refuse("Check that Seerr accepts the media type for each routing rule.")
		}
		if r.GetFallback() {
			if fallback[kind] || r.GetHd().GetConnectionId() == "" {
				return refuse("Choose Seerr for the Standard version in Everything else.")
			}
			fallback[kind] = true
		}
		values := map[string]any{}
		for i, dest := range []*v1.ImportDestination{r.GetHd(), r.GetUhd()} {
			uhd := i == 1
			key := serverKey(kind, uhd)
			if dest.GetConnectionId() == "" {
				if uhd && (r.GetSkipUhd() || r.GetFallback()) && config["supports_4k"] == true {
					values[key] = skip4K
				}
				continue
			}
			if dest.GetConnectionId() != source.GetId() || (uhd && (r.GetSkipUhd() || config["supports_4k"] != true)) {
				return refuse("Check that every rule targets this Seerr connection and uses a version it supports.")
			}
			overrides := dest.GetOverrides().AsMap()
			for field := range overrides {
				if !slices.Contains(serverKeys, field) {
					return refuse("A routing rule changes settings other than Radarr or Sonarr servers. Check its overrides.")
				}
			}
			values[key] = base[key]
			if _, exists := overrides[key]; exists {
				value, ok := legacyPick(overrides, key)
				if !ok {
					return refuse("Check the Radarr and Sonarr servers in the Seerr routing rules.")
				}
				values[key] = value
			}
		}
		if r.GetFallback() {
			maps.Copy(config, values)
		} else {
			if len(values) == 0 {
				return refuse("Choose Seerr or skip 4K in each routing rule.")
			}
			fields, _ := structpb.NewStruct(values)
			out.Rules = append(out.Rules, &v1.ImportedRule{RouteId: r.GetId(), Values: fields})
		}
	}
	for _, r := range req.GetRoutes() {
		if !fallback[r.GetMediaType()] {
			return refuse("Choose Seerr for Everything else before importing.")
		}
	}
	fields, _ := structpb.NewStruct(config)
	out.Connections = []*v1.ImportedConnection{{ConnectionId: source.GetId(), Key: slot, Values: fields}}
	return out, nil
}

var serverKeys = []string{"radarr_server_id", "radarr_4k_server_id", "sonarr_server_id", "sonarr_4k_server_id"}

// Older connections may use numeric IDs, including zero.
func legacyPick(values map[string]any, key string) (string, bool) {
	id, err := (router.Connection{Servers: values}).ServerID(key)
	if err != nil {
		return "", false
	}
	if id == nil {
		return seerrDefault, true
	}
	return strconv.Itoa(*id), true
}
