package seerr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequesterClientScopesIdentityToSubmission(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if r.Method == http.MethodPost {
			want = "11"
		}
		if got := r.Header.Get("X-API-User"); got != want {
			t.Errorf("%s %s identity=%q, want %q", r.Method, r.URL.Path, got, want)
		}
		if r.Header.Get("X-Api-Key") != "key" {
			t.Error("missing admin API credential")
		}
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"id":149,"status":1,"media":{"status":2}}`)
		} else {
			fmt.Fprint(w, `{"id":149,"status":3,"media":{"status":2}}`)
		}
	}))
	defer srv.Close()
	client := NewRequesterClient(srv.URL+"/prefix", "key", 11)
	mr, err := CreateRequest(t.Context(), client, CreateRequestBody{MediaType: "tv", MediaID: 42, Is4K: true, Seasons: "all"})
	if err != nil || mr.Status != StatusRequestPending {
		t.Fatalf("pending request: %v %v", mr, err)
	}
	mr, err = GetRequest(t.Context(), client, 149)
	if err != nil || MapStatus(mr.Status, mr.MediaStatus()) != "failed" {
		t.Fatalf("declined request: %v %v", mr, err)
	}
}
