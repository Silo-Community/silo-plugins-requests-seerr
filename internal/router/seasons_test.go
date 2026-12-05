package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func seriesDescriptor(seasons ...int32) *pluginv1.RequestDescriptor {
	return &pluginv1.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tmdb": "42"}, Seasons: seasons}
}

func fulfillSeries(t *testing.T, url string, d *pluginv1.RequestDescriptor) *pluginv1.FulfillResponse {
	t.Helper()
	resp, err := New().Fulfill(context.Background(), &pluginv1.FulfillRequest{
		Request:     d,
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
		Connections: []*pluginv1.RouterConnection{conn(t, "c1", url, false)},
	})
	if err != nil {
		t.Fatalf("Fulfill: %v", err)
	}
	return resp
}

// A series request for some seasons asks Seerr for exactly those seasons,
// sorted and without duplicates.
func TestFulfillSeriesSendsRequestedSeasons(t *testing.T) {
	stub := &seerrStub{}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	resp := fulfillSeries(t, srv.URL, seriesDescriptor(3, 1, 3))
	if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetStatus() != "queued" {
		t.Fatalf("want one queued target, got %+v msg=%q", resp.GetTargets(), resp.GetMessage())
	}
	if got := stub.bodies[0]["seasons"]; !reflect.DeepEqual(got, []any{float64(1), float64(3)}) {
		t.Fatalf("seasons: want [1 3], got %#v", got)
	}
	if stub.bodies[0]["mediaType"] != "tv" {
		t.Fatalf("mediaType: want tv, got %v", stub.bodies[0]["mediaType"])
	}
}

// A series request without seasons still means the whole series.
func TestFulfillSeriesWithoutSeasonsSendsAll(t *testing.T) {
	stub := &seerrStub{}
	srv := httptest.NewServer(stub.handler(t))
	defer srv.Close()

	fulfillSeries(t, srv.URL, seriesDescriptor())
	if got := stub.bodies[0]["seasons"]; got != "all" {
		t.Fatalf("seasons: want \"all\", got %#v", got)
	}
}

// Seerr answers a request for seasons that are already requested with a 2xx
// and no id. The recovered request must be one that covers the requested
// season, even when a newer request for another season exists.
func TestFulfillSeasonsAlreadyRequestedRecoversMatchingRequest(t *testing.T) {
	var mu sync.Mutex
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/request":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&posted)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"message":"No seasons available to request"}`))
		case r.URL.Path == "/api/v1/tv/42":
			w.Write([]byte(`{"mediaInfo":{"status":4,"tmdbId":42,"mediaType":"tv",
				"seasons":[{"seasonNumber":1,"status":1},{"seasonNumber":3,"status":3}],
				"requests":[
					{"id":8,"status":2,"is4k":false,"seasons":[{"seasonNumber":3}]},
					{"id":9,"status":2,"is4k":false,"seasons":[{"seasonNumber":1}]}
				]}}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	resp := fulfillSeries(t, srv.URL, seriesDescriptor(3))
	if len(resp.GetTargets()) != 1 {
		t.Fatalf("want 1 target, got %d msg=%q", len(resp.GetTargets()), resp.GetMessage())
	}
	tgt := resp.GetTargets()[0]
	if tgt.GetStatus() != "queued" || tgt.GetExternalId() != "8" {
		t.Fatalf("want queued request 8 (the season 3 request), got %+v", tgt)
	}
	// Season 3 is processing; the series as a whole is only partly available.
	if tgt.GetExternalStatus() != "3" {
		t.Fatalf("external status: want 3 (processing, season 3 only), got %s", tgt.GetExternalStatus())
	}
}

// A season-only request follows its own seasons: season 3 is available, so it
// is completed even though Seerr has the series as partly available. The same
// Seerr request read for the whole series stays downloading, and only the
// requested season's downloads count towards progress.
func TestCheckStatusFollowsRequestedSeasons(t *testing.T) {
	const body = `{"id":5,"status":2,"is4k":false,"seasons":[{"seasonNumber":2},{"seasonNumber":3}],
		"media":{"status":4,"tmdbId":42,"mediaType":"tv",
			"seasons":[{"seasonNumber":1,"status":1},{"seasonNumber":2,"status":3},{"seasonNumber":3,"status":5}],
			"downloadStatus":[
				{"size":1000,"sizeLeft":400,"status":"downloading","downloadId":"s2","episode":{"seasonNumber":2}},
				{"size":9000,"sizeLeft":9000,"status":"downloading","downloadId":"s1","episode":{"seasonNumber":1}}
			]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/request/5" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()

	check := func(d *pluginv1.RequestDescriptor) *pluginv1.TargetStatus {
		t.Helper()
		resp, err := New().CheckStatus(context.Background(), &pluginv1.CheckStatusRequest{
			Request:     d,
			Targets:     []*pluginv1.TargetRef{{Quality: "1080p", ConnectionId: "c1", ExternalId: "5"}},
			Connections: []*pluginv1.RouterConnection{conn(t, "c1", srv.URL, false)},
		})
		if err != nil || len(resp.GetStatuses()) != 1 {
			t.Fatalf("CheckStatus: err=%v statuses=%d", err, len(resp.GetStatuses()))
		}
		return resp.GetStatuses()[0]
	}

	if st := check(seriesDescriptor(3)); st.GetStatus() != "completed" || st.GetExternalStatus() != "5" || st.GetProgress() != nil {
		t.Fatalf("season 3: want completed/5 without progress, got %s/%s %+v", st.GetStatus(), st.GetExternalStatus(), st.GetProgress())
	}
	st := check(seriesDescriptor(2, 3))
	if st.GetStatus() != "downloading" || st.GetExternalStatus() != "4" {
		t.Fatalf("seasons 2-3: want downloading/4, got %s/%s", st.GetStatus(), st.GetExternalStatus())
	}
	if p := st.GetProgress(); p == nil || p.GetBytesTotal() != 1000 || p.GetBytesLeft() != 400 || p.GetDownloads() != 1 {
		t.Fatalf("seasons 2-3: want only the season 2 download (400/1000), got %+v", p)
	}
	if st := check(seriesDescriptor()); st.GetStatus() != "downloading" || st.GetExternalStatus() != "4" {
		t.Fatalf("whole series: want downloading/4, got %s/%s", st.GetStatus(), st.GetExternalStatus())
	}
	if p := check(seriesDescriptor()).GetProgress(); p == nil || p.GetDownloads() != 2 {
		t.Fatalf("whole series: want both downloads, got %+v", p)
	}
}
