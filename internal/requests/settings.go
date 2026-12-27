package requests

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	slot         = "seerr"
	seerrDefault = "default"
	skip4K       = "skip"
)

// A single Seerr connection owns the choice of downstream servers. Keep
// authentication separate from the values a rule or a saved order can carry.
type settings struct {
	address, apiKey, media string
	config                 map[string]any
}

func readSettings(entries []*v1.ConfigEntry) *settings {
	for _, entry := range entries {
		if entry.GetKey() != slot {
			continue
		}
		m := entry.GetValue().AsMap()
		str := func(key string) string {
			value, _ := m[key].(string)
			delete(m, key)
			return strings.TrimSpace(value)
		}
		return &settings{address: strings.TrimRight(str("url"), "/"), apiKey: str("api_key"), media: str("media"), config: m}
	}
	return &settings{}
}

func (s *Server) Configure(_ context.Context, entries []*v1.ConfigEntry) error {
	s.settings.Store(readSettings(entries))
	return nil
}

func (s *settings) ready() bool {
	if s == nil || s.apiKey == "" || len(s.mediaTypes()) == 0 {
		return false
	}
	u, err := url.Parse(s.address)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func (s *settings) mediaTypes() []string {
	if s == nil || s.media == "" || s.media == "both" {
		return []string{"movie", "series"}
	}
	if s.media == "movie" || s.media == "series" {
		return []string{s.media}
	}
	return nil
}

func (s *settings) offers4K() bool {
	return s.ready() && s.config["supports_4k"] == true
}

func (s *settings) connection(id string) *v1.RouterConnection {
	if !s.ready() || id != slot {
		return nil
	}
	// The source came from a Struct. Each caller gets its own mutable copy.
	cfg, _ := structpb.NewStruct(s.config)
	return &v1.RouterConnection{Id: slot, BaseUrl: s.address, ApiKey: s.apiKey, Config: cfg}
}

func serverKey(media string, uhd bool) string {
	key := "radarr"
	if media == "series" {
		key = "sonarr"
	}
	if uhd {
		key += "_4k"
	}
	return key + "_server_id"
}

// The first matching rule that sets this tier wins. An explicit "default"
// selects Seerr's default even when the connection has a different pick.
func (s *settings) pick(key string, rules []*v1.RequestRule) (string, string) {
	for _, rule := range rules {
		v := rule.GetValues().GetFields()[key].GetStringValue()
		if v != "" && v != later {
			return v, rule.GetId()
		}
	}
	if v, _ := s.config[key].(string); v != "" {
		return v, ""
	}
	return seerrDefault, ""
}

func (s *settings) route(media string, uhd bool, rules []*v1.RequestRule) (*v1.RouterConnection, error) {
	if !s.ready() || !slices.Contains(s.mediaTypes(), media) || (uhd && !s.offers4K()) {
		return nil, nil
	}
	key := serverKey(media, uhd)
	selected, _ := s.pick(key, rules)
	if uhd && selected == skip4K {
		return nil, nil
	}
	if !validServerID(selected) {
		return nil, errors.New("Check the Seerr server selected for this request.")
	}
	c := s.connection(slot)
	c.Config.Fields[key] = structpb.NewStringValue(selected)
	return c, nil
}
