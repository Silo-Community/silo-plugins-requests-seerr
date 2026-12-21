package seerr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

func TestRecoverRequestChecksSeasonSet(t *testing.T) {
	for _, test := range []struct {
		name        string
		seasonRows  string
		mediaStatus int
		want        bool
	}{
		{"unordered match", `[{"seasonNumber":2},{"seasonNumber":0}]`, 3, true},
		{"subset", `[{"seasonNumber":2}]`, 3, false},
		{"superset", `[{"seasonNumber":2},{"seasonNumber":1},{"seasonNumber":0}]`, 3, false},
		{"duplicate hides missing season", `[{"seasonNumber":2},{"seasonNumber":2}]`, 3, false},
		{"missing number is not specials", `[{"seasonNumber":2},{}]`, 3, false},
		{"missing seasons", `null`, 3, false},
		{"blocklisted", `[{"seasonNumber":2},{"seasonNumber":0}]`, 6, false},
		{"deleted", `[{"seasonNumber":2},{"seasonNumber":0}]`, 7, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/tv/42" {
					fmt.Fprintf(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"tv","status":%d,"requests":[
						{"id":1,"requestedBy":{"id":7},"status":2,"seasons":%s},
						{"id":2,"requestedBy":{"id":8},"status":2,"seasons":[{"seasonNumber":0},{"seasonNumber":2}]}
					]}}`, test.mediaStatus, test.seasonRows)
					return
				}
				fmt.Fprint(w, `{"results":[]}`)
			}))
			defer srv.Close()
			got, err := RecoverRequest(t.Context(), httpclient.New(srv.URL, "k", nil), CreateRequestBody{MediaType: "tv", MediaID: 42, UserID: 7, Seasons: []int32{0, 2}})
			if test.want && (err != nil || got == nil || got.ID != 1) || !test.want && (err == nil || got != nil) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestRecoverWholeSeriesRequiresTVDetails(t *testing.T) {
	const seasonList = `[{"seasonNumber":0,"episodeCount":2},{"seasonNumber":1,"episodeCount":10},{"seasonNumber":2,"episodeCount":1},{"seasonNumber":3,"episodeCount":0}]`
	const all = `[{"seasonNumber":2},{"seasonNumber":1}]`
	const subset = `[{"seasonNumber":1}]`
	for _, tc := range []struct {
		name, seasons, requested string
		want                     bool
	}{
		{"regular seasons only", seasonList, all, true},
		{"partial request", seasonList, subset, false},
		{"missing season list", "null", subset, false},
		{"malformed detail", `[{"seasonNumber":1,"episodeCount":5},{"seasonNumber":2}]`, subset, false},
		{"only specials", `[{"seasonNumber":0,"episodeCount":5}]`, "[]", false},
		{"unexpected specials", seasonList, `[{"seasonNumber":0},{"seasonNumber":1},{"seasonNumber":2}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/tv/42" {
					fmt.Fprintf(w, `{"seasons":%s,"mediaInfo":{"tmdbId":42,"mediaType":"tv","status":3,"requests":[{"id":7,"requestedBy":{"id":1},"status":2,"seasons":%s}]}}`, tc.seasons, tc.requested)
					return
				}
				// A recent list cannot independently establish the entire series.
				fmt.Fprintf(w, `{"results":[{"id":9,"requestedBy":{"id":1},"status":2,"media":{"tmdbId":42,"mediaType":"tv","status":3},"seasons":%s}]}`, all)
			}))
			defer srv.Close()
			got, err := RecoverRequest(t.Context(), httpclient.New(srv.URL, "k", nil), CreateRequestBody{MediaType: "tv", MediaID: 42, UserID: 1, Seasons: "all", RequireWholeSeries: true})
			if tc.want && (err != nil || got == nil || got.ID != 7) || !tc.want && (err == nil || got != nil) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestLegacyRecoveryAvoidsUnrelatedAccounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			fmt.Fprint(w, `{"id":3}`)
		case "/api/v1/movie/42":
			fmt.Fprint(w, `{"mediaInfo":{"tmdbId":42,"mediaType":"movie","status":3,"requests":[
				{"id":7,"requestedBy":{"id":3},"status":2},
				{"id":8,"requestedBy":{"id":4},"status":2}
			]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	got, err := FindExistingRequest(t.Context(), httpclient.New(srv.URL, "k", nil), "movie", 42, false, nil)
	if err != nil || got == nil || got.ID != 7 {
		t.Fatalf("got %+v, %v", got, err)
	}
}
