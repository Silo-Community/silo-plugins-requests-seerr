package seerr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// getFixture serves testdata/name as GET /api/v1/request/{id} and decodes it
// through GetRequest, the same path used when polling an order.
func getFixture(t *testing.T, name string, id int) *MediaRequest {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/request/"+strconv.Itoa(id) {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	mr, err := GetRequest(context.Background(), httpclient.New(srv.URL, "k", nil), id)
	if err != nil {
		t.Fatalf("GetRequest: %v", err)
	}
	return mr
}

func TestDownloadProgress(t *testing.T) {
	for _, tc := range []struct {
		file        string
		id          int
		done, total int64
	}{
		// Read only the requested version and round fractional bytes.
		{"request_movie.json", 12, 3221225472, 4294967296},
		{"request_movie_4k.json", 13, 16106127360, 64424509440},
		// Count each pack once even if it has no download ID yet.
		{"request_tv_season_pack.json", 21, 9000000000, 13500000000},
		{"request_tv_held_back_pack.json", 22, 1000000000, 10500000000},
	} {
		t.Run(tc.file, func(t *testing.T) {
			mr := getFixture(t, tc.file, tc.id)
			if done, total := mr.DownloadProgress(); done != tc.done || total != tc.total {
				t.Fatalf("got %d/%d, want %d/%d", done, total, tc.done, tc.total)
			}
		})
	}
}

func TestProgressRequiresKnownSizesAndBounds(t *testing.T) {
	var request MediaRequest
	request.Media.DownloadStatus = []DownloadItem{{Size: 100, SizeLeft: 120}, {Size: 200, SizeLeft: -5}}
	if done, total := request.DownloadProgress(); done != 200 || total != 300 {
		t.Fatalf("expected remaining sizes clamped per file, got %d/%d", done, total)
	}
	request.Media.DownloadStatus = append(request.Media.DownloadStatus, DownloadItem{Size: 0})
	if done, total := request.DownloadProgress(); done != 0 || total != 0 {
		t.Fatalf("reported progress without a known total: %d/%d", done, total)
	}
}
