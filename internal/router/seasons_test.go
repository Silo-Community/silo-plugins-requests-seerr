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
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
)

func TestFulfillSelectedSeasons(t *testing.T) {
	for _, tc := range []struct {
		name             string
		numbers          []int32
		status           int
		response, wantID string
	}{
		{"explicit specials", []int32{2, 0, 2}, 201, `{"id":5,"status":2,"requestedBy":{"id":7},"media":{"mediaType":"tv","tmdbId":42},"seasons":[{"seasonNumber":2},{"seasonNumber":0}]}`, "5"},
		{"partially accepted", []int32{0, 2}, 201, `{"id":5,"status":2,"requestedBy":{"id":7},"media":{"mediaType":"tv","tmdbId":42},"seasons":[{"seasonNumber":2}]}`, ""},
		{"wrong title", []int32{0, 2}, 201, `{"id":5,"status":2,"media":{"mediaType":"tv","tmdbId":77},"seasons":[{"seasonNumber":0},{"seasonNumber":2}]}`, ""},
		{"already requested", []int32{0, 2}, 202, `{"message":"No seasons available to request"}`, "8"},
		{"conflict", []int32{0, 2}, 409, `{}`, "8"},
		{"invalid scope", []int32{-1, 2}, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "POST" && r.URL.Path == "/api/v1/request":
					writes.Add(1)
					var body struct {
						Seasons []int32 `json:"seasons"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !slices.Equal(body.Seasons, []int32{0, 2}) {
						t.Errorf("expected only Specials and season 2, got %+v, %v", body, err)
					}
					if tc.status == 0 {
						http.Error(w, "unexpected write", 400)
						return
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.response)
				case r.URL.Path == "/api/v1/auth/me":
					fmt.Fprint(w, `{"id":7}`)
				case r.URL.Path == "/api/v1/tv/42":
					fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"tv","status":3,"requests":[
						{"id":8,"status":2,"requestedBy":{"id":7},"seasons":[{"seasonNumber":0},{"seasonNumber":2}]},
						{"id":9,"status":2,"requestedBy":{"id":7},"seasons":[{"seasonNumber":1}]},
						{"id":10,"status":2,"requestedBy":{"id":11},"seasons":[{"seasonNumber":0},{"seasonNumber":2}]}
					]}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			req := &pb.FulfillRequest{
				Request:     &pb.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tmdb": "42"}, Seasons: tc.numbers},
				Qualities:   []*pb.RequestedQuality{{Id: "standard"}},
				Connections: []*pb.RouterConnection{conn(t, "c", srv.URL, false)},
			}
			resp, err := New().Fulfill(t.Context(), req)
			if tc.status == 0 {
				if err != nil || writes.Load() != 0 || resp.GetMessage() == "" || len(resp.GetTargets()) != 0 {
					t.Fatalf("invalid scope must be rejected before posting, got %v, %v", resp, err)
				}
				return
			}
			if err != nil || writes.Load() != 1 || len(resp.GetTargets()) != 1 {
				t.Fatalf("expected one request, got %v, %v", resp, err)
			}
			target := resp.Targets[0]
			if target.ExternalId != tc.wantID || (tc.wantID == "" && target.Status != "failed") || (tc.wantID != "" && target.Status != "queued") {
				t.Fatalf("unexpected target: %v", target)
			}
		})
	}
}

func TestOlderWholeSeriesWithNewSeasons(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/request/31":
			fmt.Fprint(w, `{"id":31,"is4k":false,"status":2,"requestedBy":{"id":2},
				"media":{"tmdbId":42,"mediaType":"tv","status":3,"downloadStatus":[{"size":100,"sizeLeft":20,"status":"downloading","episode":{"seasonNumber":2}}]},
				"seasons":[{"seasonNumber":1,"status":5},{"seasonNumber":2,"status":2}]}`)
		case "/api/v1/auth/me":
			fmt.Fprint(w, `{"id":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	c := conn(t, "one", up.URL, false)
	s := New()
	sub := resultSubmit(t, s, resultPlan(t, c, "series", 1))
	sub.Operations[0].ExternalId = "31"
	poll := &pb.GetStatusRequest{RequestId: sub.RequestId, Request: sub.Request, Connections: sub.Connections, Operations: sub.Operations}
	if got, err := s.GetStatus(t.Context(), poll); err != nil || len(got.GetResults()) != 0 {
		t.Fatalf("negotiated order accepted extra seasons: %v %v", got, err)
	}
	// Before negotiation, the plugin sent "all" for an automatic request
	// even when the host listed only the seasons already airing.
	settings, _ := structpb.NewStruct(map[string]any{"sonarr_server_id": "default"})
	poll.Operations[0].Job = &pb.FulfillmentJob{Key: "one:standard", ConnectionId: c.Id, VariantId: "standard", Settings: settings}
	if got, err := s.GetStatus(t.Context(), poll); err != nil || len(got.GetResults()) != 1 || got.Results[0].Status != "completed" || got.Results[0].Progress != nil {
		t.Errorf("earlier plan lost season 1 or counted season 2: %v %v", got, err)
	}
	legacy := &pb.CheckStatusRequest{Request: sub.Request, Connections: sub.Connections, Targets: []*pb.TargetRef{{ConnectionId: c.Id, ExternalId: "31"}}}
	if got, err := s.CheckStatus(t.Context(), legacy); err != nil || len(got.GetStatuses()) != 1 || got.Statuses[0].Status != "completed" || got.Statuses[0].Progress != nil {
		t.Errorf("earlier direct order lost season 1 or counted season 2: %v %v", got, err)
	}
}

func TestCheckStatusSelectedSeasons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/request/5":
			fmt.Fprint(w, `{"id":5,"status":2,"is4k":true,"seasons":[{"seasonNumber":0},{"seasonNumber":2}],"media":{"mediaType":"tv","tmdbId":42,"status":5,"status4k":3,"downloadStatus4k":[
				{"size":100,"sizeLeft":20,"status":"downloading","downloadId":"included","episode":{"seasonNumber":0}},
				{"size":200,"sizeLeft":50,"status":"downloading","downloadId":"other","episode":{"seasonNumber":1}},
				{"size":300,"sizeLeft":70,"status":"downloading","downloadId":"unspecified","episode":{}},
				{"size":400,"sizeLeft":90,"status":"downloading","downloadId":"unknown"}
			]}}`)
		case "/api/v1/request/6":
			fmt.Fprint(w, `{"id":6,"status":5,"seasons":[{"seasonNumber":0}],"media":{"mediaType":"tv","tmdbId":42,"status":5}}`)
		case "/api/v1/request/7":
			fmt.Fprint(w, `{"id":8,"status":5,"seasons":[{"seasonNumber":0},{"seasonNumber":2}],"media":{"mediaType":"tv","tmdbId":42,"status":5}}`)
		case "/api/v1/request/8":
			// Regular seasons are available, but Specials are still pending.
			fmt.Fprint(w, `{"id":8,"status":2,"seasons":[{"seasonNumber":0,"status":2},{"seasonNumber":2,"status":5}],"media":{"mediaType":"tv","tmdbId":42,"status":5}}`)
		case "/api/v1/request/9":
			// Seasons outside the selection are missing.
			fmt.Fprint(w, `{"id":9,"status":2,"seasons":[{"seasonNumber":0,"status":5},{"seasonNumber":2,"status":5}],"media":{"mediaType":"tv","tmdbId":42,"status":4}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	resp, err := New().CheckStatus(t.Context(), &pb.CheckStatusRequest{
		Request: &pb.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tmdb": "42"}, Seasons: []int32{0, 2}},
		Targets: []*pb.TargetRef{
			{Quality: "uhd", ConnectionId: "c", ExternalId: "5"},
			{Quality: "partial", ConnectionId: "c", ExternalId: "6"},
			{Quality: "unrelated", ConnectionId: "c", ExternalId: "7"},
			{Quality: "waiting", ConnectionId: "c", ExternalId: "8"},
			{Quality: "ready", ConnectionId: "c", ExternalId: "9"},
		},
		Connections: []*pb.RouterConnection{conn(t, "c", srv.URL, true)},
	})
	if err != nil || len(resp.GetStatuses()) != 3 {
		t.Fatalf("expected only exact matches, got %v, %v", resp, err)
	}
	statuses := make(map[string]*pb.TargetStatus)
	for _, s := range resp.GetStatuses() {
		statuses[s.Quality] = s
	}
	if statuses["waiting"].GetStatus() != "queued" || statuses["ready"].GetStatus() != "completed" {
		t.Fatalf("expected status for selected seasons, got %v", resp)
	}
	p := statuses["uhd"].GetProgress()
	if p.GetDownloads() != 1 || p.GetBytesTotal() != 100 || p.GetBytesLeft() != 20 {
		t.Fatalf("expected only downloads for selected seasons, got %+v", p)
	}
}

func TestFulfillMapsAccountsAndPermissionsPerConnection(t *testing.T) {
	var connections []*pb.RouterConnection
	for _, scope := range []struct {
		id  int
		uhd bool
	}{
		{7, false}, {19, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v1/user" && r.Method == "GET":
				fmt.Fprint(w, `{"results":[]}`)
			case r.URL.Path == "/api/v1/user" && r.Method == "POST":
				var user seerr.User
				if err := json.NewDecoder(r.Body).Decode(&user); err != nil || (user.Permissions&seerr.PermRequest4K != 0) != scope.uhd {
					t.Errorf("incorrect permissions for connection %d, got %d, %v", scope.id, user.Permissions, err)
				}
				fmt.Fprintf(w, `{"id":%d}`, scope.id)
			case r.URL.Path == "/api/v1/request" && r.Method == "POST":
				var body seerr.CreateRequestBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UserID != scope.id {
					t.Errorf("expected local user %d, got %d, %v", scope.id, body.UserID, err)
				}
				fmt.Fprintf(w, `{"id":5,"status":2,"requestedBy":{"id":%d},"is4k":%t,"media":{"mediaType":"movie","tmdbId":42}}`, scope.id, body.Is4K)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		cfg, _ := structpb.NewStruct(map[string]any{"requester_mode": "mapped", "require_mapped_user": true, "supports_4k": scope.uhd})
		connections = append(connections, &pb.RouterConnection{Id: itoa(scope.id), BaseUrl: srv.URL, ApiKey: "k", Config: cfg})
	}
	resp, err := New().Fulfill(t.Context(), &pb.FulfillRequest{
		Request:   &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: "example@example.com"},
		Qualities: hdUHD, Connections: connections,
	})
	if err != nil || len(resp.GetTargets()) != 3 {
		t.Fatalf("unexpected results %v, %v", resp, err)
	}
}
