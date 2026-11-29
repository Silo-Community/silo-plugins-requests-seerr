package seerr

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// NewRequesterClient uses the mapped user's permissions only when submitting.
// Lookup, recovery and polling keep admin access. No shared client is mutated.
func NewRequesterClient(baseURL, apiKey string, userID int) *httpclient.Client {
	return httpclient.New(baseURL, apiKey, &http.Client{
		Timeout:   2 * time.Minute,
		Transport: requesterTransport{userID: userID},
	})
}

type requesterTransport struct{ userID int }

func (t requesterTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/api/v1/request") {
		req = req.Clone(req.Context())
		req.Header.Set("X-API-User", strconv.Itoa(t.userID))
	}
	return http.DefaultTransport.RoundTrip(req)
}
