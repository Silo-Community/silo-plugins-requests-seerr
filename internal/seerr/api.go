package seerr

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Older servers may omit either setting or the endpoint itself.
type PublicSettings struct {
	EmailEnabled    *bool `json:"emailEnabled"`
	SpecialsEnabled *bool `json:"enableSpecialEpisodes"`
}

func Settings(ctx context.Context, c *httpclient.Client) (PublicSettings, error) {
	var out PublicSettings
	err := c.GetJSON(ctx, "/api/v1/settings/public", &out)
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok && (se.StatusCode == http.StatusNotFound || se.StatusCode == http.StatusMethodNotAllowed) {
		return PublicSettings{}, nil
	}
	return out, err
}

// WholeSeries checks the initial receipt for an "all" order. A 201 may
// include just the seasons which another user has not already requested.
func WholeSeries(ctx context.Context, c *httpclient.Client, order CreateRequestBody, r *MediaRequest) bool {
	var details struct {
		Seasons []seasonDetail `json:"seasons"`
	}
	if err := c.GetJSON(ctx, fmt.Sprintf("/api/v1/tv/%d", order.MediaID), &details); err != nil {
		return false
	}
	order.Seasons = regularSeasons(details.Seasons)
	return r.MatchesSeasons(order)
}

// CreateRequest submits a new media request. A 409 surfaces as a
// *httpclient.StatusError{StatusCode: 409}; an empty 2xx body yields a
// MediaRequest without an ID and a nil error.
func CreateRequest(ctx context.Context, c *httpclient.Client, body CreateRequestBody) (*MediaRequest, error) {
	var out struct {
		MediaRequest
		Is4K *bool `json:"is4k"`
	}
	if err := c.PostJSON(ctx, "/api/v1/request", body, &out); err != nil {
		return nil, err
	}
	if out.Is4K != nil {
		out.MediaRequest.Is4K = *out.Is4K
	} else {
		out.MediaRequest.TierOmitted = true
	}
	return &out.MediaRequest, nil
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
// An explicit server ID requires a matching stored selection; a legacy default
// cannot establish which server the request was sent to.
func FindExistingRequest(ctx context.Context, c *httpclient.Client, mediaType string, tmdbID int, is4k bool, serverID *int) (*MediaRequest, error) {
	// Some older installations omit requestedBy entirely. When Seerr
	// provides owners, never take the newest request from another user.
	owner := 0
	return findRequest(ctx, c, mediaType, tmdbID, func(requests []MediaRequest, _ []seasonDetail) (*MediaRequest, error) {
		for i := range requests {
			r := &requests[i]
			if owner == 0 && r.Media.TMDBID == tmdbID && r.Media.MediaType == mediaType && r.Is4K == is4k && r.RequestedBy.ID > 0 {
				id, err := AuthenticatedUserID(ctx, c)
				if err != nil {
					return nil, err
				}
				owner = id
				break
			}
		}
		return selectExistingRequest(requests, mediaType, tmdbID, is4k, serverID, owner), nil
	})
}

// RecoverRequest is read-only. After a lost response, taking the newest
// matching record can link an order to somebody else's request.
func RecoverRequest(ctx context.Context, c *httpclient.Client, order CreateRequestBody) (*MediaRequest, error) {
	// A POST without a user override belongs to the API-key owner.
	// Unknown ownership must never match an arbitrary user's order.
	if order.UserID == 0 {
		id, err := AuthenticatedUserID(ctx, c)
		if err != nil {
			return nil, err
		}
		order.UserID = id
	}
	return findRequest(ctx, c, order.MediaType, order.MediaID, func(requests []MediaRequest, seasons []seasonDetail) (*MediaRequest, error) {
		scope := order
		if order.RequireWholeSeries && order.MediaType == "tv" && order.Seasons == "all" {
			regular := regularSeasons(seasons)
			if len(regular) == 0 {
				return nil, ErrNotFound
			}
			scope.Seasons = regular
		}
		var found *MediaRequest
		for i := range requests {
			r := &requests[i]
			if r.ID <= 0 || r.Media.TMDBID != order.MediaID || r.Media.MediaType != order.MediaType || r.Is4K != order.Is4K {
				continue
			}
			if r.MediaStatus() == MediaStatusBlocklisted || r.MediaStatus() == MediaStatusDeleted || !r.MatchesSeasons(scope) {
				continue
			}
			if order.UserID != r.RequestedBy.ID {
				continue
			}
			if r.Status != StatusRequestPending && r.Status != StatusRequestApproved && r.Status != StatusRequestCompleted {
				continue
			}
			if (order.ServerID == nil) != (r.ServerID == nil) || (order.ServerID != nil && *r.ServerID != *order.ServerID) {
				continue
			}
			if order.ProfileID != nil && (r.ProfileID == nil || *r.ProfileID != *order.ProfileID) || order.RootFolder != "" && r.RootFolder != order.RootFolder {
				continue
			}
			if found != nil && found.ID != r.ID {
				return nil, fmt.Errorf("seerr: multiple matching requests")
			}
			found = r
		}
		return found, nil
	})
}

func findRequest(ctx context.Context, c *httpclient.Client, mediaType string, tmdbID int, match func([]MediaRequest, []seasonDetail) (*MediaRequest, error)) (*MediaRequest, error) {
	var details struct {
		Seasons   []seasonDetail `json:"seasons"`
		MediaInfo struct {
			MediaInfo
			Requests []MediaRequest `json:"requests"`
		} `json:"mediaInfo"`
	}
	if err := c.GetJSON(ctx, fmt.Sprintf("/api/v1/%s/%d", mediaType, tmdbID), &details); err == nil {
		// Nested requests can omit their media back-reference. The enclosing
		// record supplies the identity and the status of each quality tier.
		for i := range details.MediaInfo.Requests {
			details.MediaInfo.Requests[i].Media = details.MediaInfo.MediaInfo
		}
		if found, err := match(details.MediaInfo.Requests, details.Seasons); found != nil || err != nil {
			return found, err
		}
	}

	var page requestPage
	if err := c.GetJSON(ctx, "/api/v1/request?take=100&sort=added", &page); err != nil {
		return nil, err
	}
	if found, err := match(page.Results, nil); found != nil || err != nil {
		return found, err
	}
	return nil, ErrNotFound
}

func selectExistingRequest(requests []MediaRequest, mediaType string, tmdbID int, is4k bool, serverID *int, owner int) *MediaRequest {
	var best *MediaRequest
	for i := range requests {
		r := &requests[i]
		if r.ID <= 0 || r.Media.TMDBID != tmdbID || r.Media.MediaType != mediaType || r.Is4K != is4k {
			continue
		}
		if r.MediaStatus() == MediaStatusBlocklisted || r.MediaStatus() == MediaStatusDeleted || r.RequestedBy.ID != owner {
			continue
		}
		if serverID != nil && (r.ServerID == nil || *r.ServerID != *serverID) {
			continue
		}
		if best == nil || requestPriority(r.Status) > requestPriority(best.Status) ||
			(requestPriority(r.Status) == requestPriority(best.Status) && r.ID > best.ID) {
			best = r
		}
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
	_, err := AuthenticatedUserID(ctx, c)
	return err
}

// AuthenticatedUserID identifies the API-key owner for requests sent without a user override.
func AuthenticatedUserID(ctx context.Context, c *httpclient.Client) (int, error) {
	var me struct {
		ID int `json:"id"`
	}
	if err := c.GetJSON(ctx, "/api/v1/auth/me", &me); err != nil {
		return 0, err
	}
	if me.ID <= 0 {
		return 0, fmt.Errorf("seerr: /auth/me did not return an authenticated user")
	}
	return me.ID, nil
}
