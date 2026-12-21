package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestSeerrChoiceScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/service/sonarr":
			fmt.Fprint(w, `[{"id":0,"isDefault":true},{"id":1},{"id":2,"isDefault":true,"is4k":true}]`)
		case "/api/v1/service/sonarr/0", "/api/v1/service/sonarr/1", "/api/v1/service/sonarr/2":
			id := r.URL.Path[len(r.URL.Path)-1:]
			_, _ = fmt.Fprintf(w, `{"server":{"id":%s,"is4k":%t,"activeProfileId":2,"activeDirectory":"/tv/%s"},
                "profiles":[
                    {"id":2,"name":"Balanced"}, {"id":3,"name":"HD"}, {"id":4,"name":" Ultra-HD "},
                    {"id":5,"name":"HD - 720p/1080p"}, {"id":6,"name":"4K"}, {"id":7,"name":"uHd"},
                    {"id":8,"name":"2160p"}, {"id":9,"name":"HD-1080p"}, {"id":10,"name":"SD"},
                    {"id":11,"name":"Any"}, {"id":12,"name":"HD + UHD"}, {"id":13,"name":"4Kids"},
                    {"id":14,"name":"HD-720p"}, {"id":15,"name":"UHD-2160p"}, {"id":16,"name":"4K UHD"},
                    {"id":17,"name":"Ultra-HD 4K"}, {"id":18,"name":"WEB-2160p"},
                    {"id":19,"name":"Remux-2160p"}, {"id":20,"name":"UHD Bluray + WEB"},
                    {"id":21,"name":"WEB-1080p"}, {"id":22,"name":"Remux-1080p"},
                    {"id":23,"name":"HD Bluray + WEB"}, {"id":24,"name":"4K Family"},
                    {"id":25,"name":"1080p/2160p"}, {"id":26,"name":"Ultra HD + HD"}
                ],"rootFolders":[{"path":"/tv/%s"}]}`, id, id == "2", id, id)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := conn(t, "tv", srv.URL, true)
	r := &pb.DescribeConnectionRequest{Connection: c, MediaType: "series"}
	s := New()
	d, err := s.DescribeConnection(t.Context(), r)
	if err != nil || len(d.GetApproverFields()) != 2 || len(d.GetRequesterFields()) != 2 {
		t.Fatalf("missing policy fields %v: %v", d, err)
	}
	seen := map[string]bool{}
	for _, tc := range []struct {
		variant, profile, root string
		overrides              map[string]any
	}{
		{"standard", "2", "/tv/0", nil},
		{"standard", "3", "/tv/1", map[string]any{"sonarr_server_id": "1", "profile_id": "3"}},
		{"uhd", "2", "/tv/2", nil},
	} {
		r.Action = &pb.FulfillmentAction{ConnectionId: c.Id, VariantId: tc.variant}
		r.Action.Overrides, _ = structpb.NewStruct(tc.overrides)
		d, err = s.DescribeConnection(t.Context(), r)
		if err != nil || fulfillment.ValidateDescription(d) != nil || len(d.GetDiagnostics()) > 0 || seen[d.Revision] {
			t.Fatalf("unscoped options %v: %v", d, err)
		}
		seen[d.Revision] = true
		for _, fields := range [][]*pb.AdminFormField{d.RequesterFields, d.ApproverFields} {
			defaults := map[string]string{}
			for _, f := range fields {
				if len(f.Options) == 0 || strings.Contains(f.Options[0].Label, "/tv") {
					t.Fatalf("invalid field %v", f)
				}
				defaults[f.Key] = f.DefaultValue.GetStringValue()
				if f.Key == "profile_id" {
					want := []string{"Balanced", "HD", "HD - 720p/1080p", "HD-1080p", "SD", "Any", "HD + UHD", "4Kids", "HD-720p",
						"WEB-1080p", "Remux-1080p", "HD Bluray + WEB", "4K Family", "1080p/2160p", "Ultra HD + HD"}
					if tc.variant == "uhd" {
						want = []string{"Balanced", "Ultra-HD", "4K", "uHd", "2160p", "Any", "HD + UHD", "4Kids",
							"UHD-2160p", "4K UHD", "Ultra-HD 4K", "WEB-2160p", "Remux-2160p", "UHD Bluray + WEB", "4K Family", "1080p/2160p", "Ultra HD + HD"}
					}
					var got []string
					for _, opt := range f.Options {
						got = append(got, opt.Label)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("%s profiles %q, want %q", tc.variant, got, want)
					}
				}
			}
			if defaults["root_folder"] != tc.root || defaults["profile_id"] != tc.profile {
				t.Fatalf("%s defaults %v", tc.variant, defaults)
			}
		}
	}
}

func TestSeerrChoiceSubmission(t *testing.T) {
	var moved, renamed atomic.Bool
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/service/radarr":
			fmt.Fprintf(w, `[{"id":0,"isDefault":%t},{"id":1,"isDefault":%t}]`, !moved.Load(), moved.Load())
		case "/api/v1/service/radarr/0", "/api/v1/service/radarr/1":
			id := r.URL.Path[len(r.URL.Path)-1:]
			name := "HD"
			if renamed.Load() {
				name = "Ultra-HD"
			}
			_, _ = fmt.Fprintf(w, `{"server":{"id":%s,"activeProfileId":2,"activeDirectory":"/movies"},"profiles":[{"id":2,"name":"Balanced"},{"id":3,"name":%q},{"id":4,"name":"Ultra-HD"}],"rootFolders":[{"path":"/movies"},{"path":"/family"}]}`, id, name)
		case "/api/v1/request":
			writes.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["profileId"] != float64(3) || body["rootFolder"] != "/family" || body["serverId"] != float64(0) {
				t.Errorf("different order sent %v: %v", body, err)
			}
			fmt.Fprint(w, `{"id":91,"status":2}`)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := conn(t, "cinema", srv.URL, false)
	a := &pb.FulfillmentAction{Id: "films", ConnectionId: c.Id, VariantId: "standard"}
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "123"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{a}}
	s := New()
	d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Connection: c, MediaType: "movie", Action: a})
	if err != nil || len(d.GetDiagnostics()) != 0 {
		t.Fatal(d, err)
	}
	a.DescriptionRevision = d.Revision
	for _, bad := range []map[string]any{{"root_folder": "/missing"}, {"profile_id": "9"}, {"profile_id": "4"}, {"profile_id": 3}, {"radarr_server_id": "1"}} {
		a.Choices, _ = structpb.NewStruct(bad)
		if p, err := s.Plan(t.Context(), req); err != nil || len(p.GetJobs()) != 0 || len(p.GetOmissions()) != 1 {
			t.Fatalf("invalid choice accepted %v: %v", p, err)
		}
	}
	a.Choices, _ = structpb.NewStruct(map[string]any{"profile_id": "3", "root_folder": "/family"})
	p, err := s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 || p.Jobs[0].Settings.AsMap()["profile_id"] != float64(3) || p.Jobs[0].Settings.AsMap()["root_folder"] != "/family" {
		t.Fatalf("expected one typed job %v: %v", p, err)
	}
	moved.Store(true)
	if changed, err := s.Plan(t.Context(), req); err != nil || len(changed.GetJobs()) != 0 || len(changed.GetOmissions()) != 1 {
		t.Fatalf("retargeted an existing selection %v: %v", changed, err)
	}
	sub := &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{{TargetId: "t1", OperationKey: "o1", Job: p.Jobs[0]}}}
	renamed.Store(true)
	if stale, err := s.Submit(t.Context(), sub); err != nil || stale.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || stale.Results[0].GetDiagnostic().GetCode() != "choices" || writes.Load() != 0 {
		t.Fatalf("sent renamed profile %v: %v", stale, err)
	}
	renamed.Store(false)
	out, err := s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].ExternalId != "91" || writes.Load() != 1 {
		t.Fatalf("submit %v: %v", out, err)
	}
}
