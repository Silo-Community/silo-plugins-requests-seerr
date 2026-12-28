package requests

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

type Checks struct {
	v1.UnimplementedConfigurationChecksServer
}

func validServerID(v string) bool {
	if v == seerrDefault {
		return true
	}
	n, err := strconv.Atoi(v)
	return err == nil && n >= 0 && strconv.Itoa(n) == v
}

func (s *settings) choices(ctx context.Context) map[string]*v1.ConfigOptionList {
	if !s.ready() {
		return nil
	}
	// Optional lookups must leave enough time for the form to reach Silo.
	budget := 10 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	out := map[string]*v1.ConfigOptionList{}
	client := httpclient.New(s.address, s.apiKey, nil)
	for _, media := range s.mediaTypes() {
		servers, err := seerr.ListServers(ctx, client, serviceKind(media))
		if err != nil {
			continue
		}
		for _, uhd := range []bool{false, true} {
			def := &v1.ConfigOption{Value: seerrDefault, Label: serverLabel(seerrDefault)}
			opts := []*v1.ConfigOption{def}
			for _, server := range servers {
				if server.Is4K != uhd {
					continue
				}
				if server.IsDefault {
					def.Label += " (" + server.Name + ")"
				}
				opts = append(opts, &v1.ConfigOption{Value: strconv.Itoa(server.ID), Label: server.Name})
			}
			if uhd {
				opts = append(opts, &v1.ConfigOption{Value: skip4K, Label: serverLabel(skip4K)})
			}
			out[serverKey(media, uhd)] = &v1.ConfigOptionList{Options: opts}
		}
	}
	return out
}

func (Checks) TestConfiguration(ctx context.Context, req *v1.TestConfigurationRequest) (*v1.TestConfigurationResponse, error) {
	s := readSettings(req.GetConfig())
	if req.GetBeforeSave() && s.address == "" && s.apiKey == "" {
		return &v1.TestConfigurationResponse{Ok: true}, nil
	}
	out := &v1.TestConfigurationResponse{FieldErrors: map[string]string{}}
	if s.apiKey == "" {
		out.FieldErrors["api_key"] = "Enter the API key. A new address needs it again."
	} else if !s.ready() {
		out.FieldErrors["url"] = "Enter an HTTP or HTTPS address without login details, a query, or a fragment."
	}
	if len(out.FieldErrors) > 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := seerr.Me(ctx, httpclient.New(s.address, s.apiKey, nil)); err != nil {
		out.Message = "Could not sign in to Seerr. Check the address and API key."
		return out, nil
	}
	out.OptionsByField = s.choices(ctx)
	if req.GetBeforeSave() {
		for _, media := range s.mediaTypes() {
			for _, uhd := range []bool{false, true} {
				if uhd && !s.offers4K() {
					continue
				}
				key := serverKey(media, uhd)
				value, _ := s.pick(key, nil)
				if value == seerrDefault || (uhd && value == skip4K) {
					continue
				}
				if !slices.ContainsFunc(out.OptionsByField[key].GetOptions(), func(o *v1.ConfigOption) bool { return o.GetValue() == value }) {
					out.FieldErrors[key] = "Choose a server Seerr offers for this version."
				}
			}
		}
	}
	out.Ok = len(out.FieldErrors) == 0
	return out, nil
}
