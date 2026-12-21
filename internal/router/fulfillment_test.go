package router

import (
	"encoding/json"
	"fmt"
	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlansOnlyOfferedSeerrOrders(t *testing.T) {
	for _, flag := range []string{"absent", "false", "true"} {
		t.Run(flag, func(t *testing.T) {
			c := conn(t, "first", "", flag == "true")
			if flag == "absent" {
				c.Config = nil
			}
			s := New()
			d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Connection: c})
			count := 1
			if flag == "true" {
				count = 2
			}
			if err != nil || len(d.GetVariants()) != count || !d.GetVariants()[0].GetIsDefault() || d.GetSupportsSeasons() {
				t.Fatalf("invalid description %v, %v", d, err)
			}
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: "first", VariantId: "standard", Required: true}, {Id: "two", ConnectionId: "first", VariantId: "uhd"}}}
			plan, err := s.Plan(t.Context(), req)
			if err != nil || len(plan.GetJobs()) != count || len(plan.GetOmissions()) != 2-count {
				t.Fatalf("invalid plan %v, %v", plan, err)
			}
			v, err := s.ValidateDestination(t.Context(), &pb.ValidateDestinationRequest{Connection: c, MediaType: "movie", Action: req.Actions[1]})
			if err != nil || (len(v.GetFieldErrors()) > 0) != (count == 1) {
				t.Fatalf("invalid validation %v, %v", v, err)
			}
			req.Request.MediaType = "series"
			req.Request.Seasons = []int32{1}
			req.ExactSeasons = true
			plan, err = s.Plan(t.Context(), req)
			if err == nil && (len(plan.GetJobs()) != 0 || len(plan.GetOmissions()) != 2) {
				t.Fatalf("expanded seasons %v", plan)
			}
		})
	}
}

func TestSeerrSubmitsToSelectedConnectionsAndRecoversByTarget(t *testing.T) {
	s := New()
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: "admin@admin.com"}}
	orders := make(chan map[string]any, 5)
	for i, id := range []string{"east", "west"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/user":
				fmt.Fprintf(w, `{"results":[{"email":"admin@admin.com","id":%d}]}`, i+10)
			case "/api/v1/request":
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				orders <- b
				if i == 1 {
					http.Error(w, "lost reply", 502)
					return
				}
				fmt.Fprint(w, `{"id":91,"status":1}`)
			case "/api/v1/movie/42":
				fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":92,"status":2,"requestedBy":{"id":11}}]}}`)
			case "/api/v1/request/91":
				fmt.Fprint(w, `{"id":91,"is4k":true,"status":1,"media":{"tmdbId":42,"mediaType":"movie","status4k":2}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		c := conn(t, id, srv.URL, true)
		c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
		req.Connections = append(req.Connections, c)
		req.Actions = append(req.Actions, &pb.FulfillmentAction{Id: id, ConnectionId: id, VariantId: "standard"})
	}
	req.Actions = append(req.Actions, &pb.FulfillmentAction{Id: "east4k", ConnectionId: "east", VariantId: "uhd"})
	p, err := s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 3 || len(orders) > 0 {
		t.Fatalf("plan %v, %v", p, err)
	}
	sub := &pb.SubmitRequest{Request: req.Request, Connections: req.Connections}
	for _, j := range p.GetJobs() {
		sub.Operations = append(sub.Operations, &pb.FulfillmentOperation{TargetId: j.ActionIds[0], OperationKey: "order-" + j.Key, Job: j})
	}
	res, err := s.Submit(t.Context(), sub)
	if err != nil || len(res.GetResults()) != 3 || len(orders) != 3 {
		t.Fatalf("submit %v, %v", res, err)
	}
	for i, r := range res.Results {
		b := <-orders
		if b["userId"] != float64(10+i%2) || b["is4k"] != (sub.Operations[i].Job.VariantId == "uhd") || r.TargetId != sub.Operations[i].TargetId || r.ExternalId != itoa(91+i%2) {
			t.Fatalf("order %v, result %v", b, r)
		}
	}
	sub.Operations[0].ExternalId = "91"
	status, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: sub.Operations[:2]})
	if err != nil || len(status.GetResults()) != 2 || status.Results[0].GetWording().GetLabel() != "Awaiting approval" || status.Results[1].ExternalId != "92" || len(orders) > 0 {
		t.Fatalf("status %v, %v", status, err)
	}
}

func TestPlanAndRevalidateServerPreset(t *testing.T) {
	var stale atomic.Bool
	orders := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/service/radarr":
			fmt.Fprint(w, `[{"id":0,"is4k":false}]`)
		case "/api/v1/service/radarr/0":
			if stale.Load() {
				fmt.Fprint(w, `{"server":{"id":0},"profiles":[],"rootFolders":[]}`)
				return
			}
			// Administrators may deliberately pin a profile with a custom name.
			_, _ = fmt.Fprint(w, `{"server":{"id":0},"profiles":[{"id":3,"name":"Ultra-HD"}],"rootFolders":[{"path":"/films"}]}`)
		case "/api/v1/request":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			orders <- b
			fmt.Fprint(w, `{"id":51,"status":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := conn(t, "movies", srv.URL, false)
	overrides, _ := structpb.NewStruct(map[string]any{"radarr_server_id": "0", "profile_id": "3", "root_folder": "/films"})
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "order", ConnectionId: c.Id, VariantId: "standard", Overrides: overrides}}}
	s := New()
	plan, err := s.Plan(t.Context(), req)
	if err != nil || len(plan.GetJobs()) != 1 || len(orders) > 0 {
		t.Fatalf("plan %v, %v", plan, err)
	}
	submit := &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{{TargetId: "t1", OperationKey: "o1", Job: plan.Jobs[0]}}}
	result, err := s.Submit(t.Context(), submit)
	if err != nil || len(orders) != 1 {
		t.Fatalf("result %v, %v", result, err)
	}
	b := <-orders
	if b["profileId"] != float64(3) || b["rootFolder"] != "/films" || b["serverId"] != float64(0) {
		t.Fatalf("preset lost %v", b)
	}
	stale.Store(true)
	submit.Operations[0].TargetId = "t2"
	submit.Operations[0].OperationKey = "o2"
	result, err = s.Submit(t.Context(), submit)
	if err != nil || result.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || len(orders) > 0 {
		t.Fatalf("stale preset accepted %v %v", result, err)
	}
}

func TestMappedSeerrPermissionsOnSeparateSubmissions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revoke bool
		single bool
		want   int
	}{
		{"dual", false, false, seerr.PermRequest | seerr.PermRequest4K | seerr.PermAutoApprove | seerr.PermAutoApprove4K},
		{"standard only", false, true, seerr.PermRequest | seerr.PermAutoApprove},
		{"4K disabled after planning", true, false, seerr.PermRequest | seerr.PermAutoApprove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var created, orders atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/settings/public":
					fmt.Fprint(w, `{"emailEnabled":true}`)
				case r.URL.Path == "/api/v1/user" && r.Method == "GET":
					if created.Load() == 0 {
						fmt.Fprint(w, `{"results":[]}`)
						return
					}
					fmt.Fprintf(w, `{"results":[{"email":"admin@admin.com","id":9,"permissions":%d}]}`, created.Load())
				case r.URL.Path == "/api/v1/user" && r.Method == "POST":
					var u seerr.User
					_ = json.NewDecoder(r.Body).Decode(&u)
					if !created.CompareAndSwap(0, int32(u.Permissions)) {
						t.Error("duplicate user creation")
					}
					fmt.Fprint(w, `{"id":9}`)
				case r.URL.Path == "/api/v1/request" && r.Method == "POST":
					var b seerr.CreateRequestBody
					_ = json.NewDecoder(r.Body).Decode(&b)
					if b.UserID != 9 || b.Is4K && (tc.revoke || int(created.Load())&seerr.PermRequest4K == 0) {
						t.Errorf("unauthorized order %+v", b)
					}
					fmt.Fprintf(w, `{"id":%d,"status":2,"is4k":%t}`, orders.Add(1), b.Is4K)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			c := conn(t, "movies", srv.URL, true)
			c.ApiKey = "private-key"
			c.Config.Fields["api_key"] = structpb.NewStringValue("private-key")
			c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
			c.Config.Fields["require_mapped_user"] = structpb.NewBoolValue(true)
			c.Config.Fields["auto_approve"] = structpb.NewBoolValue(true)
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: "admin@admin.com"}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: c.Id, VariantId: "standard"}, {Id: "two", ConnectionId: c.Id, VariantId: "uhd"}}}
			if tc.single {
				req.Actions = req.Actions[:1]
			}
			p, err := New().Plan(t.Context(), req)
			if err != nil || len(p.GetJobs()) != len(req.Actions) || strings.Contains(p.String(), c.ApiKey) || strings.Contains(p.String(), c.BaseUrl) || strings.Contains(p.String(), req.Request.RequesterEmail) {
				t.Fatalf("invalid or sensitive plan: %v", err)
			}
			if tc.revoke {
				c.Config.Fields["supports_4k"] = structpb.NewBoolValue(false)
			}
			for _, j := range p.Jobs {
				op := &pb.FulfillmentOperation{TargetId: j.Key, OperationKey: j.Key, Job: j}
				r, err := New().Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{op}})
				want := pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED
				if tc.revoke && j.VariantId == "uhd" {
					want = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
				}
				if err != nil || len(r.GetResults()) != 1 || r.Results[0].Outcome != want {
					t.Fatalf("result %v %v", r, err)
				}
			}
			if int(created.Load()) != tc.want {
				t.Fatalf("permissions %d, want %d", created.Load(), tc.want)
			}
		})
	}
}

func TestLostSubmitReconcilesWithoutAnotherPost(t *testing.T) {
	for _, mode := range []string{"admin", "mapped"} {
		t.Run(mode, func(t *testing.T) { checkLostSubmit(t, mode) })
	}
}

func checkLostSubmit(t *testing.T, mode string) {
	t.Helper()
	var posts atomic.Int32
	var recovered, knownID atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "unknown", http.StatusBadGateway)
			return
		}
		if knownID.Load() {
			if r.URL.Path != "/api/v1/request/18" {
				t.Errorf("unexpected lookup for known order: %s", r.URL.Path)
			}
			_, _ = fmt.Fprint(w, `{"id":18,"status":2,"media":{"tmdbId":42,"mediaType":"movie"}}`)
			return
		}
		if r.URL.Path == "/api/v1/auth/me" {
			_, _ = fmt.Fprint(w, `{"id":7}`)
			return
		}
		if r.URL.Path == "/api/v1/movie/42" && recovered.Load() {
			_, _ = fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":18,"status":2,"requestedBy":{"id":7}}]}}`)
			return
		}
		if r.URL.Path == "/api/v1/movie/42" {
			_, _ = fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":17,"status":2,"requestedBy":{"id":8}}]}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := conn(t, "movies", srv.URL, false)
	c.Config.Fields["requester_mode"] = structpb.NewStringValue(mode)
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: c.Id, VariantId: "standard"}}}
	p, err := New().Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 {
		t.Fatal(p, err)
	}
	ops := []*pb.FulfillmentOperation{{TargetId: "7", OperationKey: "order", Job: p.Jobs[0]}}
	sub, err := New().Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
	if err != nil || len(sub.GetResults()) != 1 || sub.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN {
		t.Fatal(sub, err)
	}
	check := &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: ops}
	st, err := New().GetStatus(t.Context(), check)
	if err != nil || len(st.GetResults()) != 0 {
		t.Fatal(st, err)
	}
	recovered.Store(true)
	st, err = New().GetStatus(t.Context(), check)
	if err != nil || len(st.GetResults()) != 1 || st.Results[0].ExternalId != "18" || posts.Load() != 1 {
		t.Fatal(st, err, posts.Load())
	}
	knownID.Store(true)
	ops[0].ExternalId = "18"
	st, err = New().GetStatus(t.Context(), check)
	if err != nil || len(st.GetResults()) != 1 || st.Results[0].ExternalId != "18" || posts.Load() != 1 {
		t.Fatal(st, err, posts.Load())
	}
}

func TestMappedOrderRejectsMissingSeerrUserID(t *testing.T) {
	var orders atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/request" {
			orders.Add(1)
			fmt.Fprint(w, `{"id":21}`)
			return
		}
		if r.Method == "GET" {
			fmt.Fprint(w, `{"results":[]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := conn(t, "movies", srv.URL, true)
	c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
	c.Config.Fields["require_mapped_user"] = structpb.NewBoolValue(true)
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: "admin@admin.com"}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: c.Id, VariantId: "uhd"}}}
	p, err := New().Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 {
		t.Fatal(p, err)
	}
	ops := []*pb.FulfillmentOperation{{TargetId: "7", OperationKey: "order", Job: p.Jobs[0]}}
	sub, err := New().Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
	if err != nil || len(sub.GetResults()) != 1 || sub.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || orders.Load() != 0 {
		t.Fatal(sub, err, orders.Load())
	}
}

func TestDescriptionScopesServerFieldsByMedia(t *testing.T) {
	for _, tc := range []struct{ media, want string }{
		{"movie", "radarr_server_id,radarr_4k_server_id,profile_id,root_folder"},
		{"series", "sonarr_server_id,sonarr_4k_server_id,profile_id,root_folder"},
		{"", "radarr_server_id,radarr_4k_server_id,sonarr_server_id,sonarr_4k_server_id,profile_id,root_folder"},
	} {
		backend := &multiServerSeerr{}
		srv := httptest.NewServer(backend.handler())
		desc, err := New().DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Connection: conn(t, "first", srv.URL, true), MediaType: tc.media, Probe: true})
		srv.Close()
		if (tc.media != "movie") != (backend.listCalls["sonarr"] == 1) || (tc.media != "series") != (backend.listCalls["radarr"] == 1) {
			t.Errorf("media %q looked up %v", tc.media, backend.listCalls)
		}
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, field := range desc.RouteFields {
			keys = append(keys, field.Key)
		}
		if got := strings.Join(keys, ","); got != tc.want {
			t.Errorf("media %q got %s, want %s", tc.media, got, tc.want)
		}
	}
}

func TestMappedRecoveryRequiresOneConfirmedOwner(t *testing.T) {
	for _, tc := range []struct {
		name, email, user, owner string
		required, duplicate      bool
	}{
		{name: "owner lookup unavailable"},
		{name: "invalid owner", owner: `{"id":0}`},
		{name: "mapping required", required: true, owner: `{"id":7}`},
		{name: "lookup unavailable", email: "admin@admin.com", owner: `{"id":7}`},
		{name: "no mapping now", email: "admin@admin.com", user: `{"results":[]}`, owner: `{"id":7}`},
		{name: "missing mapped ID", email: "admin@admin.com", user: `{"results":[{"email":"admin@admin.com"}]}`, owner: `{"id":7}`},
		{name: "two owner orders", owner: `{"id":7}`, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected write: %s", r.Method)
				}
				var result string
				switch r.URL.Path {
				case "/api/v1/auth/me":
					result = tc.owner
				case "/api/v1/user":
					result = tc.user
				case "/api/v1/movie/42":
					orders := `{"id":18,"status":2,"requestedBy":{"id":7}}`
					if tc.duplicate {
						orders += `,{"id":19,"status":2,"requestedBy":{"id":7}}`
					}
					result = fmt.Sprintf(`{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[%s]}}`, orders)
				}
				if result == "" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = fmt.Fprint(w, result)
			}))
			defer srv.Close()
			c := conn(t, "movies", srv.URL, false)
			c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
			c.Config.Fields["require_mapped_user"] = structpb.NewBoolValue(tc.required)
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: tc.email}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: c.Id, VariantId: "standard"}}}
			plan, err := New().Plan(t.Context(), req)
			if err != nil || len(plan.GetJobs()) != 1 {
				t.Fatal(plan, err)
			}
			st, err := New().GetStatus(t.Context(), &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{{TargetId: "7", OperationKey: "order", Job: plan.Jobs[0]}}})
			if err != nil || len(st.GetResults()) != 0 {
				t.Fatal(st, err)
			}
		})
	}
}

func TestDuplicateSubmissionRequiresOwnedOrder(t *testing.T) {
	const (
		rejected  = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
		accepted  = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED
		uncertain = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN
	)
	for _, tc := range []struct {
		name, media string
		status      int
		reply       string
		owner       int
		want        pb.FulfillmentOutcome
	}{
		{"other movie requester", "movie", 409, `{"message":"Request for this media already exists."}`, 8, rejected},
		{"same movie requester", "movie", 409, `{}`, 7, accepted},
		{"other series requester", "series", 202, `{"message":"No seasons available to request"}`, 8, rejected},
		{"same series requester", "series", 202, `{"message":"No seasons available to request"}`, 7, accepted},
		{"generic accepted", "series", 202, `{"message":"Processing"}`, 8, uncertain},
		{"empty success", "series", 201, ``, 8, uncertain},
		{"unconfirmed error", "series", 502, `{"message":"No seasons available to request"}`, 8, uncertain},
		{"timeout", "movie", 408, ``, 8, uncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/auth/me":
					_, _ = fmt.Fprint(w, `{"id":7}`)
				case "/api/v1/request":
					if r.Method != http.MethodPost {
						_, _ = fmt.Fprint(w, `{"results":[]}`)
						return
					}
					posts.Add(1)
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.reply)
				case "/api/v1/movie/42", "/api/v1/tv/42":
					_, _ = fmt.Fprintf(w, `{"mediaInfo":{"tmdbId":42,"mediaType":%q,"requests":[{"id":18,"status":2,"requestedBy":{"id":%d}}]}}`, strings.Split(r.URL.Path, "/")[3], tc.owner)
				default:
					_, _ = fmt.Fprint(w, `{}`)
				}
			}))
			defer srv.Close()
			c := conn(t, "main", srv.URL, false)
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: tc.media, ExternalIds: map[string]string{"tmdb": "42"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "one", ConnectionId: c.Id, VariantId: "standard"}}}
			plan, err := New().Plan(t.Context(), req)
			if err != nil || len(plan.GetJobs()) != 1 {
				t.Fatal(plan, err)
			}
			sub, err := New().Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{{TargetId: "7", OperationKey: "order", Job: plan.Jobs[0]}}})
			if err != nil || len(sub.GetResults()) != 1 || posts.Load() != 1 {
				t.Fatal(sub, err, posts.Load())
			}
			got := sub.Results[0]
			if got.Outcome != tc.want || (tc.want == accepted && got.ExternalId != "18") || (tc.want != accepted && got.ExternalId != "") || (tc.want == rejected && got.GetDiagnostic().GetCode() != "duplicate") {
				t.Fatal(got)
			}
		})
	}
}
