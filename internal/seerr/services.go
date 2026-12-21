package seerr

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Service kinds, as Seerr names them in /api/v1/service/{kind}.
const (
	ServiceRadarr = "radarr"
	ServiceSonarr = "sonarr"
)

// Server is one Radarr or Sonarr server configured in Seerr, as
// GET /api/v1/service/{radarr,sonarr} lists it. Seerr numbers each kind's
// servers from 0, so 0 is a real id.
type Server struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Is4K      bool   `json:"is4k"`
	IsDefault bool   `json:"isDefault"`
}

// ListServers returns the Radarr (kind "radarr") or Sonarr (kind "sonarr")
// servers configured in Seerr.
func ListServers(ctx context.Context, c *httpclient.Client, kind string) ([]Server, error) {
	if kind != ServiceRadarr && kind != ServiceSonarr {
		return nil, fmt.Errorf("seerr: unknown service kind %q", kind)
	}
	var out []Server
	if err := c.GetJSON(ctx, "/api/v1/service/"+kind, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ServerOptions are scoped to one Seerr service. Profile numbers and folder
// paths may recur on other servers, so a change of destination invalidates them.
type ServerOptions struct {
	Server struct {
		Server
		ActiveProfileID      int    `json:"activeProfileId"`
		ActiveDirectory      string `json:"activeDirectory"`
		ActiveAnimeProfileID int    `json:"activeAnimeProfileId"`
		ActiveAnimeDirectory string `json:"activeAnimeDirectory"`
	} `json:"server"`
	Profiles []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"profiles"`
	RootFolders []struct {
		Path string `json:"path"`
	} `json:"rootFolders"`
}

func LoadServerOptions(ctx context.Context, c *httpclient.Client, kind string, id int) (*ServerOptions, error) {
	var out ServerOptions
	if err := c.GetJSON(ctx, fmt.Sprintf("/api/v1/service/%s/%d", kind, id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}
