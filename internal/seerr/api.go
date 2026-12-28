package seerr

import (
	"context"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// CreateRequest submits a new media request. A 409 surfaces as a
// *httpclient.StatusError{StatusCode: 409}; an empty 2xx body yields a
// zero-value MediaRequest (ID 0) with nil error.
func CreateRequest(ctx context.Context, c *httpclient.Client, body CreateRequestBody) (*MediaRequest, error) {
	var out MediaRequest
	if err := c.PostJSON(ctx, "/api/v1/request", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetRequest fetches a single request by its Seerr id.
func GetRequest(ctx context.Context, c *httpclient.Client, id int) (*MediaRequest, error) {
	var out MediaRequest
	if err := c.GetJSON(ctx, fmt.Sprintf("/api/v1/request/%d", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FindExistingRequest looks up the title's requests, regardless of their age.
// If the detail endpoint fails or has no match, fall back to the recent list.
// Prefer the selected server. Return a conflicting match too: the caller must
// pause when it cannot verify the destination, never assume nothing was sent.
func FindExistingRequest(ctx context.Context, c *httpclient.Client, mediaType string, tmdbID int, is4k bool, serverID *int) (*MediaRequest, error) {
	var details struct {
		ID        int      `json:"id"`
		Seasons   []season `json:"seasons"`
		MediaInfo *struct {
			MediaInfo
			Requests []MediaRequest `json:"requests"`
		} `json:"mediaInfo"`
	}
	detailErr := c.GetJSON(ctx, fmt.Sprintf("/api/v1/%s/%d", mediaType, tmdbID), &details)
	// A title with no media record hasn't been requested. Once a media
	// record exists, only a complete history can establish absence.
	info := details.MediaInfo
	confirmed := details.ID == tmdbID && info == nil
	if detailErr == nil && info != nil && info.TMDBID == tmdbID && info.MediaType == mediaType {
		confirmed = info.Requests != nil
		// Nested requests can omit their media back-reference. The enclosing
		// record supplies the identity and the status of each quality tier.
		for i := range info.Requests {
			info.Requests[i].Media = info.MediaInfo
			if info.Requests[i].ID <= 0 {
				confirmed = false
			}
		}
		if found := selectExistingRequest(info.Requests, mediaType, tmdbID, is4k, serverID); found != nil {
			found.CoversSeries = coversSeries(details.Seasons, found.Seasons)
			return found, nil
		}
	}

	var page requestPage
	if err := c.GetJSON(ctx, "/api/v1/request?take=100&sort=added", &page); err != nil {
		return nil, err
	}
	if found := selectExistingRequest(page.Results, mediaType, tmdbID, is4k, serverID); found != nil {
		return found, nil
	}
	// A recent page can confirm an order but cannot establish that no
	// order exists when the full title lookup was unavailable.
	if detailErr != nil {
		return nil, detailErr
	}
	if !confirmed {
		return nil, fmt.Errorf("seerr: incomplete request history")
	}
	return nil, ErrNotFound
}

// Missing season data is inconclusive. Keep the matching order visible to
// callers so a retry cannot mistake an uncertain match for a missing order.
func coversSeries(catalog, ordered []season) bool {
	regular := false
	for _, s := range catalog {
		if s.Number <= 0 {
			continue
		}
		regular = true
		if !slices.Contains(ordered, s) {
			return false
		}
	}
	return regular
}

func selectExistingRequest(requests []MediaRequest, mediaType string, tmdbID int, is4k bool, serverID *int) *MediaRequest {
	var best, conflict *MediaRequest
	for i := range requests {
		r := &requests[i]
		if r.ID <= 0 || r.Media.TMDBID != tmdbID || r.Media.MediaType != mediaType || r.Is4K != is4k {
			continue
		}
		if serverID != nil && (r.ServerID == nil || *r.ServerID != *serverID) {
			conflict = r
			continue
		}
		if best == nil || requestPriority(r.Status) > requestPriority(best.Status) ||
			(requestPriority(r.Status) == requestPriority(best.Status) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return conflict
	}
	return best
}

// Prefer active requests over terminal ones, then the newest ID within a state.
func requestPriority(status int) int {
	switch status {
	case StatusRequestPending, StatusRequestApproved:
		return 3
	case StatusRequestCompleted:
		return 2
	case StatusRequestFailed:
		return 1
	default:
		return 0
	}
}

// Me validates the base URL + API key by calling the authenticated /auth/me and
// confirming it returns a real user (a 200 from a login wall / proxy with a
// non-user body must NOT pass).
func Me(ctx context.Context, c *httpclient.Client) error {
	var me struct {
		ID int `json:"id"`
	}
	if err := c.GetJSON(ctx, "/api/v1/auth/me", &me); err != nil {
		return err
	}
	if me.ID <= 0 {
		return fmt.Errorf("seerr: /auth/me did not return an authenticated user")
	}
	return nil
}
