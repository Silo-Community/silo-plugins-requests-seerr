package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestMappedApprovalIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		auto, missing, explicitServer bool
		permissions                   int
		wantHeader, wantStatus        string
	}{
		{name: "pending", permissions: 32, wantHeader: "7", wantStatus: "queued"},
		{name: "auto approved", auto: true, permissions: 32, wantStatus: "queued"},
		{name: "unmapped fails closed", missing: true},
		{name: "explicit server needs permission", permissions: 32, explicitServer: true, wantStatus: "failed"},
		{name: "explicit server allowed", permissions: 32 | 8192, explicitServer: true, wantHeader: "7", wantStatus: "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posted := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "k" {
					t.Error("missing API key")
				}
				switch r.URL.Path {
				case "/api/v1/user":
					if r.Header.Get("X-API-User") != "" {
						t.Error("user lookup must use admin")
					}
					fmt.Fprintf(w, `{"results":[{"id":7,"email":"bob@example.com","permissions":%d}]}`, tc.permissions)
				case "/api/v1/service/radarr":
					fmt.Fprint(w, `[{"id":0,"name":"HD","is4k":false}]`)
				case "/api/v1/request":
					posted = true
					if got := r.Header.Get("X-API-User"); got != tc.wantHeader {
						t.Errorf("header = %q, want %q", got, tc.wantHeader)
					}
					var body map[string]any
					json.NewDecoder(r.Body).Decode(&body)
					if tc.auto {
						if body["userId"] != float64(7) {
							t.Errorf("admin attribution: %v", body)
						}
					} else if _, ok := body["userId"]; ok {
						t.Error("impersonated request must omit userId")
					}
					fmt.Fprint(w, `{"id":55,"status":1,"media":{"status":2}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			config := map[string]any{"requester_mode": "mapped", "auto_approve": tc.auto}
			if tc.explicitServer {
				config["radarr_server_id"] = "0"
			}
			cfg, _ := structpb.NewStruct(config)
			email := "bob@example.com"
			if tc.missing {
				email = ""
			}
			resp, err := New().Fulfill(context.Background(), &pluginv1.FulfillRequest{
				Request:     &pluginv1.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: email},
				Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
				Connections: []*pluginv1.RouterConnection{{Id: "c1", BaseUrl: srv.URL, ApiKey: "k", Config: cfg}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.missing {
				if posted || (resp.GetMessage() == "" && len(resp.GetTargets()) == 0) {
					t.Fatalf("mapping failure submitted or unreported: %v", resp)
				}
				for _, target := range resp.GetTargets() {
					if target.GetStatus() != "failed" {
						t.Fatalf("mapping failure: %v", resp)
					}
				}
			} else if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetStatus() != tc.wantStatus {
				t.Fatalf("targets = %v", resp)
			}
			if tc.wantStatus == "failed" && posted {
				t.Fatal("must not submit silently to default server")
			}
		})
	}
}

// Numeric identities must be resolved on each Seerr, not copied from the first.
func TestMappedApprovalResolvesEachConnection(t *testing.T) {
	connections := []*pluginv1.RouterConnection{}
	for _, id := range []int{7, 11} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/user":
				fmt.Fprintf(w, `{"results":[{"id":%d,"email":"bob@example.com","permissions":32}]}`, id)
			case "/api/v1/request":
				if r.Header.Get("X-API-User") != fmt.Sprint(id) {
					t.Errorf("wrong identity for instance %d: %s", id, r.Header.Get("X-API-User"))
				}
				fmt.Fprintf(w, `{"id":%d,"status":1,"media":{"status":2}}`, id)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		cfg, _ := structpb.NewStruct(map[string]any{"requester_mode": "mapped", "auto_approve": false})
		connections = append(connections, &pluginv1.RouterConnection{Id: fmt.Sprint(id), BaseUrl: srv.URL, ApiKey: "k", Config: cfg})
	}
	resp, err := New().Fulfill(t.Context(), &pluginv1.FulfillRequest{
		Request:     &pluginv1.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tmdb": "42"}, RequesterEmail: "bob@example.com"},
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
		Connections: connections,
	})
	if err != nil || len(resp.GetTargets()) != 2 {
		t.Fatalf("targets: %v %v", resp, err)
	}
	for _, target := range resp.GetTargets() {
		if target.GetStatus() != "queued" {
			t.Fatalf("target: %v", target)
		}
	}
}
