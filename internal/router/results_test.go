package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func resultPlan(t *testing.T, c *pb.RouterConnection, media string, seasons ...int32) *pb.PlanRequest {
	t.Helper()
	host := &pb.FulfillmentHost{Evidence: []string{fulfillment.EvidenceHeight}}
	s := New()
	d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{CapabilityId: "seerr", Host: host, Connection: c, MediaType: media})
	if err != nil || len(d.GetDiagnostics()) != 0 || fulfillment.ValidateDescriptionForHost(host, d) != nil {
		t.Fatalf("description = %v, %v", d, err)
	}
	req := &pb.PlanRequest{CapabilityId: "seerr", Host: host, Connections: []*pb.RouterConnection{c}, RequestId: "request", ExactSeasons: len(seasons) > 0,
		Request: &pb.RequestDescriptor{MediaType: media, RequesterUserId: 12, ExternalIds: map[string]string{"tmdb": "42"}, Seasons: seasons}}
	for _, v := range d.Variants {
		a := &pb.FulfillmentAction{Id: v.Id, ConnectionId: c.Id, Required: true, DescriptionRevision: d.Revision}
		if err := fulfillment.BindAction(a, v); err != nil {
			t.Fatal(err)
		}
		req.Actions = append(req.Actions, a)
	}
	return req
}

func resultSubmit(t *testing.T, s *Server, req *pb.PlanRequest) *pb.SubmitRequest {
	t.Helper()
	plan, err := s.Plan(t.Context(), req)
	if err != nil || fulfillment.ValidatePlan(req, plan) != nil {
		t.Fatalf("plan = %v, %v", plan, err)
	}
	sub := &pb.SubmitRequest{CapabilityId: req.CapabilityId, Request: req.Request, RequestId: req.RequestId, PlanRevision: 1, Connections: req.Connections, Host: req.Host, AcceptsNoWrite: true}
	for _, job := range plan.Jobs {
		if len(job.GetRecovery().GetOwnerBinding()) == 0 || job.Recovery.ReplaySafe {
			t.Fatalf("unsafe recovery for %q", job.Key)
		}
		sub.Operations = append(sub.Operations, &pb.FulfillmentOperation{TargetId: job.VariantId, OperationKey: "op-" + job.VariantId, Job: job})
	}
	if err := fulfillment.ValidateSubmission(sub); err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestNegotiatedSeerrResults(t *testing.T) {
	s := New()
	c := conn(t, "one", "", true)
	r := &pb.DescribeConnectionRequest{Connection: c, MediaType: "series", Host: &pb.FulfillmentHost{Evidence: []string{fulfillment.EvidenceHeight}}}
	d, err := s.DescribeConnection(t.Context(), r)
	if err != nil || fulfillment.ValidateDescriptionForHost(r.Host, d) != nil || len(d.GetVariants()) != 2 || !d.SupportsSeasons ||
		d.FieldRoles["profile_id"] != fulfillment.FieldRoleProfile || d.FieldRoles["root_folder"] != fulfillment.FieldRoleFolder {
		t.Fatalf("invalid negotiated description: %v, %v", d, err)
	}
	for i, v := range d.Variants {
		if !v.IsDefault || !v.Requestable || v.Is_4K || v.ResultId != []string{"standard", "uhd"}[i] || v.Attributes.GetMaxHeight() != []int32{2159, 0}[i] || v.Attributes.GetHeight() != []int32{0, 2160}[i] {
			t.Fatalf("wrong requirements %v", v)
		}
	}
	r.Host = &pb.FulfillmentHost{}
	if desc, err := s.DescribeConnection(t.Context(), r); err == nil && len(desc.GetDiagnostics()) == 0 {
		t.Fatal("offered a height to a host without evidence")
	}
	r.Host = nil
	if desc, err := s.DescribeConnection(t.Context(), r); err != nil || fulfillment.ValidateDescriptionForHost(nil, desc) != nil || !desc.Variants[1].Is_4K || desc.Variants[1].IsDefault {
		t.Fatal("legacy description changed")
	}
}

func TestRequiredSeerrAliasWins(t *testing.T) {
	first := conn(t, "optional", "https://seerr.example.test", false)
	second := conn(t, "required", "https://SEERR.example.test:443/", false)
	for _, c := range []*pb.RouterConnection{first, second} {
		c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
	}
	p := resultPlan(t, first, "movie")
	p.Actions[0].Required = false
	required := resultPlan(t, second, "movie").Actions[0]
	required.Id = "primary"
	p.Actions = append(p.Actions, required)
	p.Connections = append(p.Connections, second)
	got, err := New().Plan(t.Context(), p)
	if err != nil || fulfillment.ValidatePlan(p, got) != nil || len(got.Jobs) != 1 || got.Jobs[0].ConnectionId != second.Id || len(got.Omissions) != 1 || p.Actions[0].Required {
		t.Fatalf("wrong alias selected: %v, %v", got, err)
	}
}

func TestSeerrAnimeDefaultsAndRouteOverrides(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("discovery wrote to a service")
		}
		switch r.URL.Path {
		case "/api/v1/service/sonarr":
			fmt.Fprint(w, `[{"id":0,"isDefault":true}]`)
		case "/api/v1/service/sonarr/0":
			fmt.Fprint(w, `{"server":{"id":0,"activeProfileId":1,"activeAnimeProfileId":2,"activeDirectory":"/tv","activeAnimeDirectory":"/animation"},
				"profiles":[{"id":1,"name":"Main"},{"id":2,"name":"Subtitled"}],"rootFolders":[{"path":"/tv"},{"path":"/animation"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := New()
	c := conn(t, "library", up.URL, false)
	req := resultPlan(t, c, "series", 1)
	req.Request.IsAnime = true
	a := req.Actions[0]
	for _, override := range []bool{false, true} {
		profile, folder := "2", "/animation"
		if override {
			profile, folder = "1", "/tv"
			a.Overrides, _ = structpb.NewStruct(map[string]any{"sonarr_server_id": "0", "profile_id": profile, "root_folder": folder})
		}
		d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Host: req.Host, Connection: c, MediaType: "series", Action: a, Request: req.Request})
		if err != nil || len(d.GetDiagnostics()) > 0 || d.RequesterFields[0].DefaultValue.GetStringValue() != profile || d.RequesterFields[1].DefaultValue.GetStringValue() != folder {
			t.Errorf("anime settings, override %t: %v %v", override, d, err)
		}
	}
}

func TestSeerrMixedSubmission(t *testing.T) {
	var writes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		fmt.Fprint(w, `{"id":7}`)
	}))
	defer up.Close()
	s := New()
	c := conn(t, "library", up.URL, false)
	req := resultPlan(t, c, "movie")
	// Reject a batch that lost negotiation before sending even its first,
	// otherwise valid, legacy order.
	sub := resultSubmit(t, s, req)
	legacy := proto.CloneOf(sub.Operations[0])
	legacy.TargetId, legacy.OperationKey = "older", "older"
	legacy.Job.Attributes, legacy.Job.ResultId, legacy.Job.Recovery = nil, "", nil
	legacy.Job.Key, legacy.Job.ActionIds = "library:standard", []string{"older"}
	sub.Host, sub.AcceptsNoWrite = nil, false
	sub.Operations = append([]*pb.FulfillmentOperation{legacy}, sub.Operations...)
	if _, err := s.Submit(t.Context(), sub); err == nil || writes.Load() != 0 {
		t.Fatalf("unnegotiated job in batch: %v, writes=%d", err, writes.Load())
	}
}

func TestSeerrSeriesScopeBeforeAndAfterDispatch(t *testing.T) {
	var writes atomic.Int32
	var enabled, partial atomic.Bool
	enabled.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			fmt.Fprint(w, `{"id":4}`)
		case "/api/v1/settings/public":
			fmt.Fprintf(w, `{"enableSpecialEpisodes":%t}`, enabled.Load())
		case "/api/v1/tv/42":
			fmt.Fprint(w, `{"seasons":[{"seasonNumber":0,"episodeCount":1},{"seasonNumber":1,"episodeCount":1},{"seasonNumber":2,"episodeCount":4},{"seasonNumber":3,"episodeCount":0}]}`)
		case "/api/v1/request", "/api/v1/request/18":
			if r.Method == "POST" {
				writes.Add(1)
			}
			s1 := `{"seasonNumber":1},`
			if partial.Load() {
				s1 = ""
			}
			fmt.Fprintf(w, `{"id":18,"status":2,"is4k":false,"media":{"tmdbId":42,"mediaType":"tv"},"requestedBy":{"id":4},"seasons":[%s{"seasonNumber":2}]}`, s1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	c := conn(t, "series", up.URL, false)
	s := New()
	sub := resultSubmit(t, s, resultPlan(t, c, "series", 0, 2))
	enabled.Store(false)
	got := submitResults(t, s, sub)
	if writes.Load() != 0 || len(got) != 1 || got[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED {
		t.Errorf("disabled specials: %v, %d writes", got, writes.Load())
	}
	for _, some := range []bool{true, false} {
		partial.Store(some)
		sub = resultSubmit(t, s, resultPlan(t, c, "series"))
		got = submitResults(t, s, sub)
		if len(got) != 1 || some && (got[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN || got[0].ExternalId != "") || !some && got[0].ExternalId != "18" {
			t.Errorf("whole series (partial=%t): %v", some, got)
		}
	}
}

func TestSeerrLegacyPlanRejectsContradictoryReceipt(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":91,"is4k":true,"media":{"tmdbId":99,"mediaType":"movie"}}`)
	}))
	defer up.Close()
	c := conn(t, "one", up.URL, false)
	s := New()
	p := resultPlan(t, c, "movie")
	p.Host = nil
	p.Actions[0].ResultId, p.Actions[0].Attributes = "", nil
	plan, err := s.Plan(t.Context(), p)
	if err != nil || len(plan.GetJobs()) != 1 {
		t.Fatal(err, plan)
	}
	sub := &pb.SubmitRequest{Connections: p.Connections, Request: p.Request, Operations: []*pb.FulfillmentOperation{{Job: plan.Jobs[0], TargetId: "t", OperationKey: "op"}}}
	if got := submitResults(t, s, sub); len(got) != 1 || got[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN || got[0].ExternalId != "" {
		t.Fatalf("contradictory legacy order: %v", got)
	}
}

func TestBoundSeerrSeasonOrder(t *testing.T) {
	var owner, posts atomic.Int32
	owner.Store(7)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			fmt.Fprintf(w, `{"id":%d}`, owner.Load())
		case "/api/v1/request", "/api/v1/request/12":
			if r.Method == "POST" {
				posts.Add(1)
				var body struct {
					Seasons   []int32
					MediaType string
					Is4K      bool
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !slices.Equal(body.Seasons, []int32{1, 3}) || body.MediaType != "tv" || !body.Is4K {
					t.Errorf("wrong order: %+v %v", body, err)
				}
			}
			fmt.Fprintf(w, `{"id":12,"status":2,"is4k":true,"requestedBy":{"id":%d},"media":{"tmdbId":42,"mediaType":"tv","status4k":3},"seasons":[{"seasonNumber":1},{"seasonNumber":3}]}`, owner.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	c := conn(t, "one", up.URL, true)
	s := New()
	req := resultPlan(t, c, "series", 3, 1)
	req.Actions = req.Actions[1:]
	stale := proto.CloneOf(req)
	stale.Actions[0].Attributes.Height = 1080
	if checked, err := s.ValidateDestination(t.Context(), &pb.ValidateDestinationRequest{Host: req.Host, MediaType: "series", Connection: c, Action: stale.Actions[0]}); err == nil && len(checked.GetFieldErrors()) == 0 && len(checked.GetDiagnostics()) == 0 {
		t.Fatal("accepted changed requirements")
	}
	if plan, err := s.Plan(t.Context(), stale); err == nil && len(plan.GetJobs()) > 0 {
		t.Fatal("planned a stale requirement")
	}
	sub := resultSubmit(t, s, req)
	if posts.Load() != 0 {
		t.Fatal("planning wrote to Seerr")
	}
	for _, mutate := range []func(*pb.SubmitRequest){
		func(r *pb.SubmitRequest) { r.Operations[0].Job.ResultId = "standard" },
		func(r *pb.SubmitRequest) { r.Request.Seasons = []int32{2} },
		func(r *pb.SubmitRequest) { r.Request.ExternalIds["tmdb"] = "24" },
		func(r *pb.SubmitRequest) {
			r.Connections[0].Config.Fields["supports_4k"] = structpb.NewBoolValue(false)
		},
	} {
		bad := proto.CloneOf(sub)
		mutate(bad)
		s.Submit(t.Context(), bad)
		if posts.Load() != 0 {
			t.Fatal("submitted a changed job")
		}
	}
	owner.Store(99)
	s.Submit(t.Context(), sub)
	if posts.Load() != 0 {
		t.Fatal("submitted as a different API owner")
	}
	owner.Store(7)
	got, err := s.Submit(t.Context(), sub)
	if err != nil || posts.Load() != 1 || len(got.GetResults()) != 1 || got.Results[0].ExternalId != "12" || fulfillment.ValidateSubmitResults(sub.Operations, got) != nil {
		t.Fatalf("submission: %v, %v", got, err)
	}
	sub.Operations[0].ExternalId = "12"
	status := &pb.GetStatusRequest{CapabilityId: req.CapabilityId, RequestId: req.RequestId, Operations: sub.Operations, Connections: req.Connections, Request: req.Request}
	for _, id := range []int32{99, 7} {
		owner.Store(id)
		got, err := New().GetStatus(t.Context(), status)
		if err != nil || (len(got.GetResults()) == 1) != (id == 7) || fulfillment.ValidateResults(status.Operations, got.GetResults()) != nil || posts.Load() != 1 {
			t.Fatalf("owner %d: %v, %v", id, got, err)
		}
	}
}
