package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type testOwnerStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *testOwnerStore) ReadInstanceState(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.data[key]
	return raw, ok, nil
}

func (s *testOwnerStore) UpdateInstanceState(_ context.Context, key string, update func([]byte, bool) ([]byte, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = map[string][]byte{}
	}
	raw, ok := s.data[key]
	v, err := update(raw, ok)
	if err == nil {
		s.data[key] = v
	}
	return err
}

func mappedOrder(t *testing.T, s *Server, url string, required bool) *pb.SubmitRequest {
	t.Helper()
	c := conn(t, "one", url, false)
	c.Config.Fields["requester_mode"] = structpb.NewStringValue("mapped")
	c.Config.Fields["require_mapped_user"] = structpb.NewBoolValue(required)
	// The host may supply the email only when an order is dispatched.
	sub := resultSubmit(t, s, resultPlan(t, c, "movie"))
	sub.Request.RequesterEmail = " viewer@example.test "
	return sub
}

func submitResults(t *testing.T, s *Server, sub *pb.SubmitRequest) []*pb.FulfillmentResult {
	t.Helper()
	got, err := s.Submit(t.Context(), sub)
	if err != nil || fulfillment.ValidateSubmitResults(sub.Operations, got) != nil {
		t.Fatalf("invalid submission reply: %v, %v", got, err)
	}
	return got.Results
}

func TestMappedOrderRecovery(t *testing.T) {
	var posts, lookups, visibleOwner atomic.Int32
	store := &testOwnerStore{}
	s := &Server{owners: store}
	var sub *pb.SubmitRequest
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/user":
			lookups.Add(1)
			fmt.Fprint(w, `{"results":[{"id":7,"email":"Viewer@example.test"}]}`)
		case r.Method == http.MethodPost:
			posts.Add(1)
			var body seerr.CreateRequestBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UserID != 7 || s.savedOwner(r.Context(), sub.Operations[0]) != 7 {
				t.Error("order sent before persisting the effective account")
			}
			http.Error(w, "lost reply", http.StatusBadGateway)
		case r.URL.Path == "/api/v1/movie/42":
			fmt.Fprintf(w, `{"mediaInfo":{"mediaType":"movie","tmdbId":42,"requests":[{"id":12,"status":2,"requestedBy":{"id":%d}}]}}`, visibleOwner.Load())
		case r.URL.Path == "/api/v1/request/12":
			fmt.Fprintf(w, `{"id":12,"status":2,"requestedBy":{"id":%d},"media":{"tmdbId":42,"mediaType":"movie"}}`, visibleOwner.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	sub = mappedOrder(t, s, up.URL, true)
	if len(store.data) != 0 || lookups.Load() != 0 {
		t.Fatal("planning provisioned a user or wrote state")
	}
	// Simultaneous dispatch and a restart must leave a single uncertain write.
	other := proto.CloneOf(sub)
	var wg sync.WaitGroup
	var uncertain atomic.Int32
	for _, request := range []*pb.SubmitRequest{sub, other} {
		wg.Go(func() {
			resp, err := s.Submit(t.Context(), request)
			if err != nil || fulfillment.ValidateSubmitResults(request.Operations, resp) != nil {
				t.Errorf("concurrent submission: %v, %v", resp, err)
			}
			for _, result := range resp.GetResults() {
				if result.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN || result.NoWrite {
					t.Errorf("unsafe result %v", result)
				}
				uncertain.Add(1)
			}
		})
	}
	wg.Wait()
	restarted := &Server{owners: store}
	if got := submitResults(t, restarted, sub); len(got) != 0 || uncertain.Load() != 1 {
		t.Fatal("repeated an uncertain operation")
	}
	for _, raw := range store.data {
		if bytes.Contains(raw, []byte("example.test")) || bytes.Contains(raw, []byte(up.URL)) {
			t.Fatal("saved personal or connection data")
		}
	}
	sub.Request.RequesterEmail = "changed@example.test"
	poll := &pb.GetStatusRequest{CapabilityId: sub.CapabilityId, RequestId: sub.RequestId, Operations: sub.Operations, Request: sub.Request, Connections: sub.Connections}
	for _, external := range []string{"", "12"} {
		poll.Operations[0].ExternalId = external
		for _, owner := range []int32{98, 7} {
			visibleOwner.Store(owner)
			res, err := restarted.GetStatus(t.Context(), poll)
			if err != nil || fulfillment.ValidateResults(poll.Operations, res.GetResults()) != nil || (len(res.Results) == 1) != (owner == 7) || len(res.Results) > 0 && res.Results[0].ExternalId != "12" {
				t.Fatalf("owner %d, external %q: %v, %v", owner, external, res, err)
			}
		}
	}
	if posts.Load() != 1 || lookups.Load() != 1 {
		t.Fatalf("orders=%d mapping lookups=%d", posts.Load(), lookups.Load())
	}
}

func TestMappedAccountProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		emailEnabled, optional bool
		createStatus           int
		created                string
		wantOwner              int
	}{
		{"strict without mail", false, false, 0, "", 0},
		{"allowed fallback", false, true, 0, "", 1},
		{"account created concurrently", true, false, 409, `{}`, 7},
		{"lost account reply", true, false, 502, `{}`, 7},
		{"contradictory account", true, false, 201, `{"id":8,"email":"other@example.test"}`, 0},
		{"private email", true, false, 201, `{"id":7}`, 7},
		{"unconfirmed account write", true, false, 500, `{}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var creates, orders atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/settings/public":
					fmt.Fprintf(w, `{"emailEnabled":%t}`, tc.emailEnabled)
				case r.URL.Path == "/api/v1/auth/me":
					fmt.Fprint(w, `{"id":1}`)
				case r.URL.Path == "/api/v1/user" && r.Method == "GET":
					if creates.Load() > 0 && tc.wantOwner == 7 {
						fmt.Fprint(w, `{"results":[{"id":7,"email":"viewer@example.test"}]}`)
					} else {
						fmt.Fprint(w, `{"results":[]}`)
					}
				case r.URL.Path == "/api/v1/user" && r.Method == "POST":
					creates.Add(1)
					if tc.createStatus == 0 {
						t.Error("attempted registration without email delivery")
						http.Error(w, "mail disabled", 500)
						return
					}
					w.WriteHeader(tc.createStatus)
					fmt.Fprint(w, tc.created)
				case r.URL.Path == "/api/v1/request" && r.Method == "POST":
					orders.Add(1)
					var body seerr.CreateRequestBody
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UserID != tc.wantOwner && !(tc.wantOwner == 1 && body.UserID == 0) {
						t.Errorf("order owner %d, want %d", body.UserID, tc.wantOwner)
					}
					fmt.Fprintf(w, `{"id":8,"status":2,"media":{"tmdbId":42,"mediaType":"movie"},"requestedBy":{"id":%d}}`, tc.wantOwner)
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()
			s := &Server{owners: &testOwnerStore{}}
			sub := mappedOrder(t, s, up.URL, !tc.optional)
			got := submitResults(t, s, sub)
			switch {
			case tc.wantOwner != 0:
				if orders.Load() != 1 || len(got) != 1 || got[0].ExternalId != "8" || s.savedOwner(t.Context(), sub.Operations[0]) != tc.wantOwner {
					t.Fatalf("wrong account or no verified receipt: %v", got)
				}
			case tc.createStatus != 0:
				if orders.Load() != 0 || len(got) != 0 || len(submitResults(t, s, sub)) != 0 {
					t.Fatalf("unsafe order or claim after registration: %v", got)
				}
			default:
				if orders.Load() != 0 || len(got) != 1 || !got[0].NoWrite || got[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED {
					t.Fatalf("missing refusal before attempted provision: %v", got)
				}
			}
			if (creates.Load() == 1) != (tc.createStatus != 0) {
				t.Fatalf("%d user creations", creates.Load())
			}
		})
	}
}

func TestMappedOrderRetry(t *testing.T) {
	var posts, owner atomic.Int32
	owner.Store(7)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			if owner.Load() == 0 {
				http.Error(w, "unavailable", 503)
				return
			}
			fmt.Fprintf(w, `{"results":[{"id":%d,"email":"viewer@example.test"}]}`, owner.Load())
		case "/api/v1/request":
			fmt.Fprintf(w, `{"id":%d,"status":2,"media":{"tmdbId":42,"mediaType":"movie"},"requestedBy":{"id":7}}`, posts.Add(1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := &Server{owners: &testOwnerStore{}}
	sub := mappedOrder(t, s, up.URL, true)
	first := submitResults(t, s, sub)
	if len(first) != 1 || first[0].ExternalId != "1" {
		t.Fatalf("first: %v", first)
	}
	op := sub.Operations[0]
	op.ExternalId = "1"
	check := &pb.GetStatusRequest{CapabilityId: sub.CapabilityId, RequestId: sub.RequestId, Connections: sub.Connections, Request: sub.Request, Operations: sub.Operations}
	got, err := s.GetStatus(t.Context(), check)
	if err != nil || len(got.GetResults()) != 1 || got.Results[0].Status != "failed" {
		t.Fatal(got, err)
	}
	op.ExternalId = ""
	next := proto.CloneOf(sub)
	next.Operations[0].OperationKey = "authorized-retry"
	for _, user := range []int32{0, 99} {
		owner.Store(user)
		retry := submitResults(t, s, next)
		if len(retry) != 1 || !retry[0].NoWrite || posts.Load() != 1 {
			t.Fatalf("unsafe retry for %d: %v", user, retry)
		}
	}
	owner.Store(7)
	if retry := submitResults(t, s, next); len(retry) != 1 || retry[0].ExternalId != "2" {
		t.Fatalf("new operation refused: %v", retry)
	}
	if stale := submitResults(t, s, sub); len(stale) != 0 || posts.Load() != 2 || s.savedOwner(t.Context(), op) != 0 {
		t.Fatalf("stale attempt restored: %v", stale)
	}
}

func TestMappedOrderNeedsWriteEvidence(t *testing.T) {
	s := &Server{owners: &testOwnerStore{}}
	sub := mappedOrder(t, s, "", true)
	sub.Request.RequesterEmail = ""
	sub.AcceptsNoWrite = false
	if got := submitResults(t, s, sub); len(got) > 0 {
		t.Fatal(got)
	}
	sub.AcceptsNoWrite = true
	if got := submitResults(t, s, sub); len(got) != 1 || !got[0].NoWrite || got[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED {
		t.Fatal(got)
	}
	s.owners = &testOwnerStore{data: map[string][]byte{ownerBucket(sub.Operations[0].Job): []byte("invalid")}}
	if got := submitResults(t, s, sub); len(got) > 0 {
		t.Fatalf("made a claim using corrupt state: %v", got)
	}
}
