package requests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Only the record and host decisions are simulated. The plugin uses its real
// Seerr client over HTTP and is recreated between calls to exercise recovery.
type testHost struct {
	t              *testing.T
	record         *v1.RequestRecord
	facts, visible v1.LibraryTitleFacts
	notices        []string
	approval       v1.RequestApproval
	rejectStart    v1.RequestCommitProblemCode
}

func (h *testHost) GetRecords(_ context.Context, ids []string) ([]*v1.RequestRecord, error) {
	if h.record == nil || !slices.Contains(ids, h.record.Id) {
		return nil, nil
	}
	return []*v1.RequestRecord{proto.CloneOf(h.record)}, nil
}

func (h *testHost) FindRecordsByTitle(_ context.Context, _ *v1.RequestTitle, openOnly bool) ([]*v1.RequestRecord, error) {
	if h.record == nil || openOnly && !requestsystem.OpenPhase(h.record.Phase) {
		return nil, nil
	}
	return []*v1.RequestRecord{proto.CloneOf(h.record)}, nil
}

func (h *testHost) LibraryFacts(context.Context, []*v1.RequestTitle) ([]*v1.LibraryTitleFacts, error) {
	return []*v1.LibraryTitleFacts{&h.facts}, nil
}

func (h *testHost) LibraryFactsFor(_ context.Context, account, profile string, _ []*v1.RequestTitle) ([]*v1.LibraryTitleFacts, error) {
	if account != "1" || profile != "home" {
		h.t.Fatal("looked up the wrong person's holdings")
	}
	return []*v1.LibraryTitleFacts{&h.visible}, nil
}

func (h *testHost) Notify(_ context.Context, n *v1.NotifyRequestRequest) error {
	h.notices = append(h.notices, n.Kind)
	return requestsystem.ValidateNotification(n)
}

func (h *testHost) Commit(_ context.Context, writes []*v1.RequestRecordWrite, token string) ([]*v1.RequestRecord, *v1.RequestCommitProblem, error) {
	w := writes[0]
	if err := requestsystem.ValidateRecordWrite(w); err != nil {
		h.t.Fatalf("record: %v", err)
	}
	r := proto.CloneOf(w.GetUpdate())
	if r == nil {
		if token == "" {
			h.t.Fatal("create without token")
		}
		if h.record != nil && slices.Equal(w.GetCreate().UniqueKeys, h.record.UniqueKeys) {
			return nil, &v1.RequestCommitProblem{Code: v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE}, nil
		}
		r = proto.CloneOf(w.GetCreate())
		r.Id, r.AccountId, r.ProfileId, r.Approval = "one", "1", "home", h.approval
	} else if token == "approve" {
		r.Approval = v1.RequestApproval_REQUEST_APPROVAL_GRANTED
	} else if token == "decline" {
		r.Approval = v1.RequestApproval_REQUEST_APPROVAL_DECLINED
	}
	if r.Phase == done && h.record.GetApproval() == pending {
		if r.Approval != pending || !slices.Equal(h.record.Permissions, r.Permissions) {
			h.t.Fatal("plugin changed approval or permissions to claim delivery")
		}
		if is4K(h.record) || h.rejectStart != 0 {
			return nil, &v1.RequestCommitProblem{Code: v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL}, nil
		}
		r.Approval = v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED
	}
	if r.Phase == working {
		if r.Approval == pending {
			h.t.Fatal("work before approval")
		}
		if h.rejectStart != 0 {
			return nil, &v1.RequestCommitProblem{Code: h.rejectStart}, nil
		}
	}
	if strings.Contains(string(r.Data), "test-secret") || strings.Contains(string(r.Data), "@") || strings.Contains(string(r.Data), "http:") {
		h.t.Fatal("saved a key, address or personal data")
	}
	r.Revision++
	h.record = r
	return []*v1.RequestRecord{proto.CloneOf(r)}, nil, nil
}

func (h *testHost) server(url string, mapped bool) *Server {
	s := New(func() Host { return h })
	config := map[string]any{"url": url, "api_key": "test-secret", "supports_4k": true}
	if mapped {
		config["requester_mode"] = "mapped"
		config["require_mapped_user"] = true
	}
	if err := s.Configure(h.t.Context(), []*v1.ConfigEntry{{Key: slot, Value: fieldsForTest(h.t, config)}}); err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (h *testHost) act(s *Server, a *v1.RequestActionRequest) *v1.RequestActionResponse {
	h.t.Helper()
	out, err := s.Act(h.t.Context(), a)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := requestsystem.ValidateActionResponse(out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *testHost) event(s *Server, e *v1.RequestEvent) {
	h.t.Helper()
	e.Id = "e"
	if e.GetRecordDue() != nil && h.record.DueAt != nil {
		h.record.DueAt = timestamppb.Now()
	}
	out, err := s.Handle(h.t.Context(), &v1.HandleRequestEventsRequest{Events: []*v1.RequestEvent{e}})
	if err != nil || !slices.Contains(out.GetHandledIds(), e.Id) {
		h.t.Fatalf("not handled: %v %v", out, err)
	}
}

func dueEvent(email string) *v1.RequestEvent {
	return &v1.RequestEvent{RequesterEmail: email, Event: &v1.RequestEvent_RecordDue{RecordDue: &v1.RequestRecordRef{Id: "one"}}}
}

func newAction(media string) *v1.RequestActionRequest {
	return &v1.RequestActionRequest{
		Kind: create, ActionId: "create", ActToken: "create",
		Title:  &v1.RequestTitle{Name: "Test title", MediaType: media, ExternalIds: map[string]string{"tmdb": "42"}},
		Viewer: &v1.RequestViewer{AccountId: "1", ProfileId: "home"},
	}
}

func TestApprovalRoutesTheChosenVersionOnBehalfOfTheOriginalRequester(t *testing.T) {
	h := &testHost{t: t, approval: pending}
	const email = "viewer@example.invalid"
	var posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":7,"email":"viewer@example.invalid","permissions":32}]}`)
	})
	mux.HandleFunc("GET /api/v1/service/radarr", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":1,"is4k":true},{"id":2,"is4k":true}]`)
	})
	mux.HandleFunc("POST /api/v1/request", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["serverId"] != float64(2) || body["mediaId"] != float64(42) || body["is4k"] != true || body["userId"] != float64(7) {
			t.Errorf("wrong order: %v", body)
		}
		posts.Add(1)
		// Lost response. A restarted plugin must find this order.
		http.Error(w, "upstream response unavailable", 502)
	})
	mux.HandleFunc("GET /api/v1/movie/42", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":321,"status":2,"is4k":true,"serverId":2}]}}`)
	})
	mux.HandleFunc("GET /api/v1/request/321", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":321,"status":2,"is4k":true,"serverId":2,"media":{"status4k":3,"downloadStatus4k":[{"size":100,"sizeLeft":20,"status":"downloading"}]}}`)
	})
	api := httptest.NewServer(mux)
	defer api.Close()
	s := h.server(api.URL, true)
	req := newAction("movie")
	req.Viewer.Email = email
	req.Values = fieldsForTest(t, map[string]any{"version": "4k"})
	if h.act(s, req).GetRefused() == nil {
		t.Fatal("accepted forbidden 4K")
	}
	req.Viewer.Grants = []*v1.RequestGrant{{Key: requestsystem.Permission4K, Level: v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL}}
	req.Preview = true
	if len(h.act(s, req).GetForm().GetFields()) != 1 || h.record != nil {
		t.Fatal("preview must only show version choices")
	}
	req.Preview = false
	rule := func(id string) []*v1.RequestRule {
		return []*v1.RequestRule{{Values: fieldsForTest(t, map[string]any{"radarr_4k_server_id": id})}}
	}
	req.Rules = rule("1")
	if h.act(s, req).GetDone() == nil || !is4K(h.record) {
		t.Fatal("missing 4K permission")
	}
	if h.act(s, req).GetRefused().GetCode() != requestsystem.RefusedRequested {
		t.Fatal("duplicate request accepted")
	}
	h.facts.Files = []*v1.LibraryFileFacts{{Height: 2160}}
	h.visible.Files = h.facts.Files
	h.event(s, dueEvent(email))
	if posts.Load() != 0 || h.record.Phase != waiting || h.record.Approval != pending || slices.Contains(h.notices, "available") {
		t.Fatal("4K bypassed approval")
	}
	h.facts.Files, h.visible.Files = nil, nil
	change := &v1.RequestActionRequest{Kind: approve, ActionId: "approve", ActToken: "approve", RecordId: "one", RecordRevision: h.record.Revision, Rules: rule("2"), Viewer: &v1.RequestViewer{Email: "moderator@example.invalid"}}
	if h.act(s, change).GetDone() == nil || posts.Load() != 0 {
		t.Fatal("order must wait for a due event")
	}
	h.event(s, dueEvent(email))
	if h.record.Phase != working || h.record.DueAt == nil || posts.Load() != 1 {
		t.Fatal("missing saved intent")
	}
	h.event(h.server(api.URL, true), dueEvent(email))
	if posts.Load() != 1 || len(h.record.Parts) != 1 || h.record.Parts[0].Done != 80 {
		t.Fatalf("recovery lost the order or its progress: %v", h.record)
	}
	h.facts.Files = []*v1.LibraryFileFacts{{Height: 1080}}
	h.event(s, dueEvent(email))
	if h.record.Phase == done {
		t.Fatal("Standard completed 4K")
	}
	h.facts.Files[0].Height = 2160
	library := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: req.Title}}
	h.event(s, library)
	if h.record.Phase == done || slices.Contains(h.notices, "available") {
		t.Fatal("unavailable library exposed")
	}
	h.visible.Files = h.facts.Files
	h.event(s, library)
	if h.record.Phase != done || !slices.Contains(h.notices, "available") {
		t.Fatal("not delivered")
	}
	h.facts.Settling = true
	h.facts.Files = nil
	h.event(s, library)
	if h.record.Phase != done {
		t.Fatal("removed during replacement")
	}
	h.facts.Settling = false
	h.event(s, library)
	h.event(s, library)
	if h.record.Phase != removed || posts.Load() != 1 {
		t.Fatal("missing file must never reorder")
	}
}

func TestArrivalWhileAwaitingApproval(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted Seerr while waiting for approval")
	}))
	defer api.Close()
	h := &testHost{t: t, approval: pending}
	s := h.server(api.URL, false)
	req := newAction("movie")
	req.Viewer.Grants = []*v1.RequestGrant{{Key: requestsystem.PermissionRequest, Level: v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL}}
	h.act(s, req)
	library := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: req.Title}}
	h.facts.Files = []*v1.LibraryFileFacts{{Height: 1080}}
	h.event(s, dueEvent(""))
	if h.record.Phase != waiting || !slices.Equal(h.notices, []string{"submitted"}) {
		t.Fatal("hidden copy changed a pending request")
	}
	h.visible.Files = h.facts.Files
	h.rejectStart = v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL
	h.event(s, library)
	if h.record.Approval != pending || h.record.Phase != waiting || !slices.Equal(h.notices, []string{"submitted"}) {
		t.Fatal("delivery without host confirmation")
	}
	h.rejectStart = 0
	h.event(s, library)
	if h.record.Phase != done || h.record.Approval == pending || len(h.record.Actions) != 0 || !slices.Equal(h.notices, []string{"submitted", "available"}) {
		t.Fatal("visible Standard arrival left pending")
	}
}

func TestRefusedArrivalKeepsApprovalActions(t *testing.T) {
	// The host required approval at commit, after the plugin read the grants.
	h := &testHost{t: t, approval: pending}
	s := h.server("https://provider.example", false)
	h.act(s, newAction("movie"))
	h.facts.Files = []*v1.LibraryFileFacts{{Height: 1080}}
	h.visible.Files = h.facts.Files
	h.rejectStart = v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL
	h.event(s, dueEvent(""))
	if h.record.Phase != waiting || !slices.ContainsFunc(h.record.Actions, func(a *v1.RequestAction) bool { return a.Kind == approve }) || !slices.Equal(h.notices, []string{"submitted"}) {
		t.Fatalf("no approval after a rejected delivery: %v, %v", h.record.Actions, h.notices)
	}
}

func TestWholeSeriesWaitsForEpisodeMetadata(t *testing.T) {
	h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	s := h.server("https://example.invalid", false)
	req := newAction("series")
	h.facts.Seasons = []*v1.LibrarySeasonFacts{{Number: 1, Episodes: []*v1.LibraryEpisodeFacts{
		{Number: 1, AirDate: "2020-01-01", Files: []*v1.LibraryFileFacts{{Height: 1080}}},
	}}}
	h.visible.Seasons = h.facts.Seasons
	h.facts.EpisodeMetadataIncomplete, h.visible.EpisodeMetadataIncomplete = true, true
	req.Preview = true
	if h.act(s, req).GetForm() == nil {
		t.Error("hid the request form for a series missing episode metadata")
	}
	req.Preview = false
	if h.act(s, req).GetDone() == nil {
		t.Fatal("refused a series missing episode metadata")
	}
	library := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: req.Title}}
	h.event(s, library)
	if h.record.Phase != waiting || slices.Contains(h.notices, "available") {
		t.Fatal("delivered a series missing episode metadata")
	}
	h.facts.EpisodeMetadataIncomplete, h.visible.EpisodeMetadataIncomplete = false, false
	h.event(s, library)
	if h.record.Phase != done || !slices.Equal(h.notices, []string{"available"}) {
		t.Fatal("did not deliver after metadata was repaired")
	}
}

func TestWholeSeriesAndSavedDestination(t *testing.T) {
	var posts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["seasons"] != "all" || body["mediaType"] != "tv" || body["is4k"] != false {
			t.Errorf("wrong order: %v", body)
		}
		posts.Add(1)
		fmt.Fprint(w, `{"id":102,"status":2}`)
	}))
	defer api.Close()
	h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	s := h.server(api.URL, false)
	req := newAction("series")
	req.Seasons = []int32{1}
	if h.act(s, req).GetRefused() == nil {
		t.Fatal("single season upgraded to whole series")
	}
	req.Seasons = nil
	h.act(s, req)
	h.event(s, dueEvent(""))
	if h.record.Label != "Queued" || posts.Load() != 1 {
		t.Fatal("whole series not queued")
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("called replacement endpoint") }))
	defer other.Close()
	h.event(h.server(other.URL, false), dueEvent(""))
	if h.record.Phase != attention {
		t.Fatal("changed endpoint silently adopted")
	}
	episodes := []*v1.LibraryEpisodeFacts{
		{Number: 1, AirDate: "2020-01-01", Files: []*v1.LibraryFileFacts{{Height: 1080}}},
		{Number: 2, AirDate: "2020-01-08"},
		{Number: 3}, // no known air date
	}
	h.facts.Seasons = []*v1.LibrarySeasonFacts{{Number: 1, Episodes: episodes}}
	h.visible.Seasons = h.facts.Seasons
	lib := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: req.Title}}
	h.event(s, lib)
	if h.record.Phase == done {
		t.Fatal("partial series marked available")
	}
	episodes[1].Files = episodes[0].Files
	h.event(s, lib)
	if h.record.Phase != done || !slices.Contains(h.notices, "available") {
		t.Fatal("undated episode blocked availability of all aired episodes")
	}
}

func TestNoOrderWithoutApprovalOrRequesterIdentity(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("contacted Seerr without approval or identity: %s", r.URL.Path)
	}))
	defer api.Close()
	for _, tc := range []struct {
		name   string
		mapped bool
		reject v1.RequestCommitProblemCode
		phase  v1.RequestPhase
	}{
		{"missing consent", true, 0, attention},
		{"permission revoked", false, v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION, ended},
		{"approval now required", false, v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL, waiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED, rejectStart: tc.reject}
			s := h.server(api.URL, tc.mapped)
			req := newAction("movie")
			req.Viewer.Email = "before@example.invalid"
			h.act(s, req)
			h.event(s, dueEvent(""))
			if h.record.Phase != tc.phase || h.record.Failed != (tc.phase == ended) {
				t.Fatalf("phase %v, failed %v, want %v", h.record.Phase, h.record.Failed, tc.phase)
			}
			if tc.mapped && !strings.Contains(strings.ToLower(h.record.Reason), "email") {
				t.Fatal("missing email pause needs a reason")
			}
			if tc.phase == waiting && !slices.ContainsFunc(h.record.Actions, func(a *v1.RequestAction) bool { return a.Kind == approve }) {
				t.Fatal("no way to give new approval")
			}
		})
	}
}

func TestDecisionsBeforeDispatch(t *testing.T) {
	for _, decision := range []string{"cancel", "decline", "withdraw"} {
		t.Run(decision, func(t *testing.T) {
			h := &testHost{t: t, approval: pending}
			s := h.server("https://example.invalid", false)
			req := newAction("movie")
			req.Viewer.Grants = []*v1.RequestGrant{{Key: requestsystem.PermissionRequest, Level: v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL}}
			if decision == "withdraw" {
				req.Origin = "watchlist"
			}
			h.act(s, req)
			if decision == "withdraw" {
				h.event(s, &v1.RequestEvent{Event: &v1.RequestEvent_WatchlistRemoved{WatchlistRemoved: &v1.RequestWatchlistRemoved{AccountId: "1", ProfileId: "home", Title: req.Title}}})
			} else {
				action := &v1.RequestActionRequest{ActionId: decision, ActToken: decision, Kind: cancel, RecordId: "one", RecordRevision: h.record.Revision}
				if decision == "decline" {
					action.Kind = decline
					action.Values = fieldsForTest(t, map[string]any{"reason": "Unavailable"})
				}
				h.act(s, action)
				if decision == "decline" && (h.record.Reason != "Unavailable" || !slices.Contains(h.notices, "declined")) {
					t.Fatal("decline reason or notification missing")
				}
				if h.act(s, action).GetStale() == nil {
					t.Fatal("old decision replayed")
				}
			}
			h.event(s, dueEvent(""))
			if h.record.Phase != ended || h.record.Failed || len(h.record.Actions) > 0 || h.record.DueAt != nil {
				t.Fatal("ended request left active")
			}
		})
	}
}

func TestFailedRequiredMappingCannotAdoptSomeoneElsesOrder(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/user" {
			t.Errorf("unexpected downstream action: %s", r.URL.Path)
		}
		http.Error(w, "upstream failure", 503)
	}))
	defer api.Close()
	h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	s := h.server(api.URL, true)
	h.act(s, newAction("movie"))
	h.event(s, dueEvent("viewer@example.invalid"))
	o, err := readOrder(h.record)
	if err != nil || o.Attempted || h.record.Phase != attention || h.record.DueAt != nil {
		t.Fatalf("mapping failure left an order to recover: %v, %v", h.record, err)
	}
}

func TestRecoveryDoesNotAdoptHistoricalFailuresOrDeletedMedia(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		createStatus, orderStatus, mediaStatus int
	}{
		{"declined", 502, 3, 1},
		{"failed", http.StatusConflict, 4, 3},
		{"completed then deleted", http.StatusCreated, 5, 6},
		{"completed without media", 502, 5, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "POST" && r.URL.Path == "/api/v1/request":
					posts.Add(1)
					w.WriteHeader(tc.createStatus)
				case r.URL.Path == "/api/v1/movie/42":
					fmt.Fprintf(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","status":%d,"requests":[{"id":321,"status":%d}]}}`, tc.mediaStatus, tc.orderStatus)
				default:
					t.Errorf("unexpected call to historical order: %s", r.URL.Path)
				}
			}))
			defer api.Close()
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
			s := h.server(api.URL, false)
			h.act(s, newAction("movie"))
			h.event(s, dueEvent(""))
			h.event(s, dueEvent(""))
			if h.record.Phase != attention {
				t.Fatalf("expected pause, got %s", h.record.Phase)
			}
			h.act(s, &v1.RequestActionRequest{ActionId: "retry", Kind: retry, ActToken: "retry", RecordId: "one", RecordRevision: h.record.Revision})
			h.event(s, dueEvent(""))
			o, err := readOrder(h.record)
			if err != nil || o.ExternalID != "" || posts.Load() != 1 || h.record.Phase != attention {
				t.Fatal("retry adopted or duplicated an order with ambiguous history")
			}
		})
	}
}

func TestRetryChecksOriginalOrderBeforeApplyingChangedRoute(t *testing.T) {
	for _, state := range []string{"absent", "original", "unknown destination", "unavailable", "empty reply", "wrong title", "incomplete history", "new endpoint"} {
		t.Run(state, func(t *testing.T) {
			var probe atomic.Int32
			var posts atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/service/radarr":
					fmt.Fprint(w, `[{"id":1},{"id":2}]`)
				case r.Method == "POST" && r.URL.Path == "/api/v1/request":
					var body struct {
						ServerID int `json:"serverId"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if n := posts.Add(1); int(n) != body.ServerID {
						t.Errorf("order %d sent to %d", n, body.ServerID)
					}
					if body.ServerID == 1 {
						w.WriteHeader(http.StatusBadGateway)
					} else {
						fmt.Fprint(w, `{"id":53}`)
					}
				case r.URL.Path == "/api/v1/movie/42":
					if probe.Add(1) > 1 {
						switch state {
						case "original":
							fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":52,"serverId":1,"status":2}]}}`)
							return
						case "unknown destination":
							fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[{"id":51,"status":2}]}}`)
							return
						case "unavailable":
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						case "empty reply":
							w.WriteHeader(http.StatusNoContent)
							return
						case "wrong title":
							fmt.Fprint(w, `{"mediaInfo":{"tmdbId":99,"mediaType":"movie","requests":[]}}`)
							return
						case "incomplete history":
							fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie"}}`)
							return
						}
					}
					fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","requests":[]}}`)
				case r.URL.Path == "/api/v1/request":
					fmt.Fprint(w, `{"results":[]}`)
				case r.URL.Path == "/api/v1/request/52":
					fmt.Fprint(w, `{"id":52,"status":2}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer api.Close()
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
			s := h.server(api.URL, false)
			rule := func(id string) []*v1.RequestRule {
				return []*v1.RequestRule{{Values: fieldsForTest(t, map[string]any{"radarr_server_id": id})}}
			}
			request := newAction("movie")
			request.Rules = rule("1")
			h.act(s, request)
			h.event(s, dueEvent(""))
			h.event(s, dueEvent(""))
			if posts.Load() != 1 || h.record.Phase != attention {
				t.Fatal("missing order did not pause")
			}
			if state == "new endpoint" {
				replacement := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("equated distinct Seerr endpoints") }))
				defer replacement.Close()
				s = h.server(replacement.URL, false)
			}
			h.act(s, &v1.RequestActionRequest{Kind: retry, ActionId: "retry", ActToken: "retry", RecordId: h.record.Id, RecordRevision: h.record.Revision, Rules: rule("2")})
			h.event(s, dueEvent(""))
			o, err := readOrder(h.record)
			if err != nil {
				t.Fatal(err)
			}
			switch state {
			case "absent":
				if posts.Load() != 2 || o.ServerID != "2" || o.ExternalID != "53" {
					t.Fatalf("retry did not use corrected rule: %+v", o)
				}
			case "original":
				if posts.Load() != 1 || o.ServerID != "1" || o.ExternalID != "52" {
					t.Fatal("did not recover original order")
				}
			default:
				if posts.Load() != 1 || o.ExternalID != "" {
					t.Fatal("could not establish absence of original order")
				}
			}
		})
	}
}

func TestStandardRetainsItsOriginalResolutionPolicy(t *testing.T) {
	h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	s := h.server("https://example.invalid", false)
	single := func() {
		s.Configure(t.Context(), []*v1.ConfigEntry{{Key: slot, Value: fieldsForTest(t, map[string]any{"url": "https://example.invalid", "api_key": "test-secret"})}})
	}
	single()
	h.visible.Files = []*v1.LibraryFileFacts{{Height: 2160}}
	req := newAction("movie")
	if h.act(s, req).GetRefused().GetCode() != requestsystem.RefusedAvailable {
		t.Fatal("single-tier setup requested an existing 4K movie")
	}
	h.visible.Files = nil
	h.act(s, req)
	h.visible.Files = []*v1.LibraryFileFacts{{Height: 2160}}
	h.facts.Files = h.visible.Files
	s = h.server("https://example.invalid", false)
	library := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: req.Title}}
	h.event(s, library)
	h.event(s, library)
	if h.record.Phase != done {
		t.Fatal("a new 4K tier invalidated an earlier Standard request")
	}
	h.record = nil
	if h.act(s, req).GetDone() == nil {
		t.Fatal("two-tier setup confused 4K for Standard")
	}
	single()
	h.event(s, library)
	if h.record.Phase == done {
		t.Fatal("removing the 4K tier silently changed an earlier Standard request")
	}
}

func TestCancelAfterProgressChanged(t *testing.T) {
	h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
	s := h.server("https://example.invalid", false)
	h.act(s, newAction("movie"))
	action := &v1.RequestActionRequest{Kind: cancel, ActionId: "cancel", RecordId: h.record.Id, Preview: true}
	if h.act(s, action).GetForm() == nil {
		t.Fatal("preview without a revision was rejected")
	}
	action.Preview = false
	action.ActToken = "cancel"
	action.RecordRevision = h.record.Revision
	h.record.Revision++ // A status poll changed progress but left cancellation available.
	if h.act(s, action).GetDone() == nil || h.record.Phase != ended {
		t.Fatal("progress-only change blocked cancellation")
	}
	if h.act(s, action).GetStale() == nil {
		t.Fatal("cancelled twice")
	}
}

func TestWholeSeriesRecoveryRequiresAllRegularSeasons(t *testing.T) {
	const catalog = `[{"seasonNumber":0},{"seasonNumber":1},{"seasonNumber":2}]`
	const all = `[{"seasonNumber":2},{"seasonNumber":1}]`
	const partial = `[{"seasonNumber":1}]`
	for _, tc := range []struct {
		name                     string
		status                   int
		catalog, ordered, wantID string
	}{
		{"lost reply", http.StatusBadGateway, catalog, partial, ""},
		{"duplicate", http.StatusConflict, catalog, partial, ""},
		{"missing order seasons", http.StatusCreated, catalog, "null", ""},
		{"missing catalog", http.StatusBadGateway, "null", all, ""},
		{"all except specials", http.StatusBadGateway, catalog, all, "321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/request":
					posts.Add(1)
					w.WriteHeader(tc.status)
				case "/api/v1/tv/42":
					fmt.Fprintf(w, `{"seasons":%s,"mediaInfo":{"mediaType":"tv","tmdbId":42,"requests":[{"id":321,"status":2,"seasons":%s}]}}`, tc.catalog, tc.ordered)
				case "/api/v1/request/321":
					fmt.Fprint(w, `{"id":321,"status":2}`)
				default:
					t.Errorf("unexpected call to %s", r.URL.Path)
				}
			}))
			defer api.Close()
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
			s := h.server(api.URL, false)
			h.act(s, newAction("series"))
			h.event(s, dueEvent(""))
			h.event(s, dueEvent(""))
			o, err := readOrder(h.record)
			if err != nil || posts.Load() != 1 || o.ExternalID != tc.wantID || (h.record.Phase == attention) != (tc.wantID == "") {
				t.Fatalf("got id %q, phase %s, submissions %d, err %v", o.ExternalID, h.record.Phase, posts.Load(), err)
			}
		})
	}
}

func TestUnairedSeriesNeedsAllDatedEpisodes(t *testing.T) {
	episodes := []*v1.LibraryEpisodeFacts{
		{Number: 1, AirDate: "2999-01-01", Files: []*v1.LibraryFileFacts{{Height: 1080}}},
		{Number: 2, AirDate: "2999-01-08"},
		{Number: 3},
	}
	facts := &v1.LibraryTitleFacts{Seasons: []*v1.LibrarySeasonFacts{{Number: 1, Episodes: episodes}}}
	if available(facts, "series", false, false) {
		t.Fatal("one early file marked the series available")
	}
	episodes[1].Files = episodes[0].Files
	if !available(facts, "series", false, false) {
		t.Fatal("all dated episodes are present")
	}
	episodes[0].AirDate = "2020-01-01"
	episodes[1].Files = nil
	if !available(facts, "series", false, false) {
		t.Fatal("upcoming episodes blocked an aired series")
	}
}

func TestUnavailableDestinationDoesNotPlaceOrRecoverAnOrder(t *testing.T) {
	for _, servers := range []string{`[]`, `[{"id":0,"is4k":true}]`, ""} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/service/sonarr" {
				t.Errorf("unexpected call %s", r.URL.Path)
				return
			}
			if servers == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, servers)
		}))
		t.Cleanup(api.Close)
		h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
		s := h.server(api.URL, false)
		req := newAction("series")
		req.Rules = []*v1.RequestRule{{Values: fieldsForTest(t, map[string]any{"sonarr_server_id": "0"})}}
		h.act(s, req)
		h.event(s, dueEvent(""))
		o, err := readOrder(h.record)
		if err != nil || o.Attempted || h.record.Phase != attention {
			t.Fatalf("unconfirmed destination left an order to recover: %+v, %v", o, err)
		}
	}
}

// The selected server may be 0. A newer order for the same title on another
// server must not divert recovery, even on a duplicate or an empty reply.
func TestRecoverSelectedServerAndPollWithoutResubmitting(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusCreated} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var posts, queries atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/service/sonarr", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"id":0},{"id":1}]`)
			})
			mux.HandleFunc("POST /api/v1/request", func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["serverId"] != float64(0) || body["seasons"] != "all" || body["userId"] != nil {
					t.Errorf("incorrect request: %v, %v", body, err)
				}
				w.WriteHeader(code)
			})
			mux.HandleFunc("GET /api/v1/tv/42", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"seasons":[{"seasonNumber":1}],"mediaInfo":{"mediaType":"tv","tmdbId":42,"requests":[
					{"id":12,"status":2,"serverId":0,"seasons":[{"seasonNumber":1}]},
					{"id":13,"status":2,"serverId":1,"seasons":[{"seasonNumber":1}]}
				]}}`)
			})
			mux.HandleFunc("GET /api/v1/request/12", func(w http.ResponseWriter, r *http.Request) {
				if queries.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else if code == http.StatusCreated {
					_, _ = fmt.Fprint(w, `{"id":12,"status":4}`)
				} else {
					w.WriteHeader(http.StatusNotFound)
				}
			})
			api := httptest.NewServer(mux)
			defer api.Close()
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
			s := h.server(api.URL, false)
			req := newAction("series")
			req.Rules = []*v1.RequestRule{{Values: fieldsForTest(t, map[string]any{"sonarr_server_id": "0"})}}
			h.act(s, req)
			h.event(s, dueEvent(""))
			h.event(s, dueEvent(""))
			o, err := readOrder(h.record)
			if err != nil || o.ExternalID != "12" || h.record.Phase != working || h.record.DueAt == nil {
				t.Fatalf("recovery lost the selected server or stopped after a transient outage: %+v, %v", o, err)
			}
			h.event(s, dueEvent(""))
			if h.record.Phase != ended || !h.record.Failed || h.record.DueAt != nil || posts.Load() != 1 || !slices.Equal(h.notices, []string{"failed"}) {
				t.Fatalf("lost or duplicated Seerr failure: %s, %v, %d posts", h.record.Phase, h.record.Failed, posts.Load())
			}
		})
	}
}

func TestMappedUserCreationAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name                string
		auto, uhd, required bool
		permissions, userID int
	}{
		{"manual approval", false, false, true, 32, 8},
		{"auto approved 4K", true, true, true, 32 | 128 | 1024 | 32768, 8},
		{"optional mapping", true, false, false, 32 | 128, 0},
		{"required mapping", true, false, true, 32 | 128, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/user", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"results":[]}`)
			})
			mux.HandleFunc("POST /api/v1/user", func(w http.ResponseWriter, r *http.Request) {
				var user struct{ Permissions int }
				if err := json.NewDecoder(r.Body).Decode(&user); err != nil || user.Permissions != tc.permissions {
					t.Errorf("wrong account permissions: %d, %v", user.Permissions, err)
				}
				fmt.Fprintf(w, `{"id":%d}`, tc.userID)
			})
			mux.HandleFunc("POST /api/v1/request", func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["is4k"] != tc.uhd || body["serverId"] != nil || body["seasons"] != nil {
					t.Errorf("incorrect movie order: %v, %v", body, err)
				}
				if tc.userID == 0 && body["userId"] != nil || tc.userID != 0 && body["userId"] != float64(tc.userID) {
					t.Errorf("incorrect attribution: %v", body["userId"])
				}
				fmt.Fprint(w, `{"id":42}`)
			})
			api := httptest.NewServer(mux)
			defer api.Close()
			h := &testHost{t: t, approval: v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED}
			s := h.server(api.URL, true)
			cfg := s.settings.Load()
			cfg.config["auto_approve"], cfg.config["require_mapped_user"] = tc.auto, tc.required
			req := newAction("movie")
			if tc.uhd {
				req.Values = fieldsForTest(t, map[string]any{"version": "4k"})
				req.Viewer.Grants = []*v1.RequestGrant{{Key: requestsystem.Permission4K, Level: v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED}}
			}
			h.act(s, req)
			h.event(s, dueEvent("viewer@example.invalid"))
			if tc.userID == 0 && tc.required {
				if h.record.Phase != attention || posts.Load() != 0 {
					t.Fatal("required mapping fell back to the key owner")
				}
			} else if posts.Load() != 1 || h.record.Phase != working {
				t.Fatal("expected one order")
			}
		})
	}
}
