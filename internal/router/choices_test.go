package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
			fmt.Fprintf(w, `{"server":{"id":%s,"is4k":%t,"activeProfileId":2,"activeDirectory":"/tv/%s"},"profiles":[{"id":2,"name":"Balanced"},{"id":3,"name":"HD"}],"rootFolders":[{"path":"/tv/%s"}]}`, id, id == "2", id, id)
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
			}
			if defaults["root_folder"] != tc.root || defaults["profile_id"] != tc.profile {
				t.Fatalf("%s defaults %v", tc.variant, defaults)
			}
		}
	}
}

func TestSeerrChoiceSubmission(t *testing.T) {
	var moved atomic.Bool
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/service/radarr":
			fmt.Fprintf(w, `[{"id":0,"isDefault":%t},{"id":1,"isDefault":%t}]`, !moved.Load(), moved.Load())
		case "/api/v1/service/radarr/0", "/api/v1/service/radarr/1":
			id := r.URL.Path[len(r.URL.Path)-1:]
			fmt.Fprintf(w, `{"server":{"id":%s,"activeProfileId":2,"activeDirectory":"/movies"},"profiles":[{"id":2,"name":"Balanced"},{"id":3,"name":"HD"}],"rootFolders":[{"path":"/movies"},{"path":"/family"}]}`, id)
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
	for _, bad := range []map[string]any{{"root_folder": "/missing"}, {"profile_id": "9"}, {"profile_id": 3}, {"radarr_server_id": "1"}} {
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
	out, err := s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].ExternalId != "91" || writes.Load() != 1 {
		t.Fatalf("submit %v: %v", out, err)
	}
}
