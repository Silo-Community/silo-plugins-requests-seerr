// Package router implements the request_router.v1 RPCs over a Seerr
// (Overseerr/Jellyseerr) backend. Every call carries its own credentials.
package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
)

// Server implements the request router and its fulfillment companion.
type Server struct {
	pluginv1.UnimplementedRequestFulfillmentServer
	pluginv1.UnimplementedRequestRouterServer
	owners ownerStore
}

// New returns a ready-to-serve request router.
func New() *Server { return &Server{} }

// mediaTypeAndID translates the Silo descriptor into Seerr's mediaType + TMDB
// id. Seerr uses "tv" for series and identifies media by TMDB id only.
func mediaTypeAndID(d *pluginv1.RequestDescriptor) (mediaType string, tmdbID int, err error) {
	mediaType = seerrMedia(d.GetMediaType())
	if mediaType == "" {
		return "", 0, errors.New("Seerr requires a movie or series")
	}
	if mediaType != "tv" && len(d.GetSeasons()) > 0 {
		return "", 0, errors.New("seasons can only be requested for a series")
	}
	raw := d.GetExternalIds()["tmdb"]
	tmdbID, convErr := strconv.Atoi(raw)
	if raw == "" || convErr != nil || tmdbID <= 0 {
		return "", 0, errors.New("request has no TMDB id; Seerr requires a TMDB id")
	}
	return mediaType, tmdbID, nil
}

// userPermissions requests the permissions for this connection's validated
// destinations. The Seerr installation controls permissions on new accounts.
func userPermissions(conn Connection, requestHas4K bool) int {
	bits := seerr.PermRequest
	if requestHas4K {
		bits |= seerr.PermRequest4K
	}
	if conn.AutoApprove {
		bits |= seerr.PermAutoApprove
		if requestHas4K {
			bits |= seerr.PermAutoApprove4K
		}
	}
	return bits
}

// resolveRequesterUserID returns the Seerr user id to attribute the request to.
// mapFailed is true only in mapped mode when no user could be resolved/created
// (missing email or a lookup/create error); the caller decides whether that means
// admin fallback (userID 0) or a hard request failure. IDs are local to one Seerr instance.
func resolveRequesterUserID(ctx context.Context, client *httpclient.Client, conn Connection, email string, requestHas4K bool) (userID int, mapFailed bool) {
	if !conn.Mapped {
		return 0, false
	}
	id, _, err := mappedUser(ctx, client, conn, email, requestHas4K)
	return id, err != nil
}

var errMappingUnavailable = errors.New("a Seerr account is required")

// A conflict or lost create response can mean another request provisioned
// the account. Check the original address once without sending a second invite.
func mappedUser(ctx context.Context, client *httpclient.Client, conn Connection, email string, requestHas4K bool) (id int, wrote bool, err error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return 0, false, errMappingUnavailable
	}
	user, err := seerr.FindUserByEmail(ctx, client, email)
	if err != nil {
		return 0, false, err
	}
	if user == nil {
		settings, err := seerr.Settings(ctx, client)
		if err != nil {
			return 0, false, err
		}
		if settings.EmailEnabled != nil && !*settings.EmailEnabled {
			return 0, false, errMappingUnavailable
		}
		wrote = true
		user, err = seerr.CreateUser(ctx, client, email, userPermissions(conn, requestHas4K))
		if err != nil || user.ID <= 0 {
			user, err = seerr.FindUserByEmail(ctx, client, email)
			if err != nil || user == nil {
				return 0, true, errOwnerUnknown
			}
		}
	}
	if user.ID <= 0 || user.Email != "" && !strings.EqualFold(strings.TrimSpace(user.Email), email) {
		return 0, wrote, errOwnerUnknown
	}
	return user.ID, wrote, nil
}

func checkSpecials(ctx context.Context, client *httpclient.Client, seasons []int32) error {
	if !slices.Contains(seasons, 0) {
		return nil
	}
	settings, err := seerr.Settings(ctx, client)
	if err != nil {
		return err
	}
	if settings.SpecialsEnabled != nil && !*settings.SpecialsEnabled {
		return errSpecialsDisabled
	}
	return nil
}

var errSpecialsDisabled = errors.New("special episodes are disabled in Seerr")

// Fulfill submits one Seerr request per requested quality (is4k from the tier),
// returning one FulfillmentTarget each. Per-target containment: one failing
// quality/connection never aborts the others.
func (s *Server) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	d := req.GetRequest()
	mediaType, tmdbID, idErr := mediaTypeAndID(d)
	if idErr != nil {
		// One request-level failure, not N identical per-target failures.
		return &pluginv1.FulfillResponse{Message: idErr.Error()}, nil
	}

	order := seerr.CreateRequestBody{MediaType: mediaType, MediaID: tmdbID}
	if mediaType == "tv" {
		seasons, err := seerr.RequestSeasons(d.GetSeasons())
		if err != nil {
			return &pluginv1.FulfillResponse{Message: err.Error()}, nil
		}
		order.Seasons = seasons
	}

	var targets []*pluginv1.FulfillmentTarget
	for _, c := range req.GetConnections() {
		conn := connectionFromRouter(c)
		client := httpclient.New(conn.BaseURL, conn.APIKey, nil)
		servers := newServerLister(client)
		// Validate every tier before provisioning an account. Only a usable
		// 4K destination on this Seerr can call for 4K permissions here.
		type destination struct {
			target *pluginv1.FulfillmentTarget
			body   seerr.CreateRequestBody
		}
		var pending []destination
		requestHas4K := false
		for _, q := range req.GetQualities() {
			if q.GetIs4K() && !conn.Supports4K {
				continue
			}
			t := &pluginv1.FulfillmentTarget{Quality: q.GetId(), ConnectionId: conn.ID}
			targets = append(targets, t)
			serverID, err := resolveServer(ctx, servers, conn, mediaType, q.GetIs4K())
			if err != nil {
				t.Status, t.Message = "failed", err.Error()
				continue
			}
			body := order
			body.Is4K, body.ServerID = q.GetIs4K(), serverID
			pending = append(pending, destination{t, body})
			requestHas4K = requestHas4K || body.Is4K
		}
		if len(pending) == 0 {
			continue
		}

		if err := checkSpecials(ctx, client, d.GetSeasons()); err != nil {
			for _, dst := range pending {
				dst.target.Status, dst.target.Message = "failed", "Could not verify that Seerr accepts special episodes."
			}
			continue
		}
		userID, failed := resolveRequesterUserID(ctx, client, conn, d.GetRequesterEmail(), requestHas4K)
		if failed && conn.RequireMappedUser {
			const message = "could not map requester to a Seerr user"
			if len(req.GetConnections()) == 1 && len(pending) == len(targets) {
				return &pluginv1.FulfillResponse{Message: message}, nil
			}
			for _, dst := range pending {
				dst.target.Status, dst.target.Message = "failed", message
			}
			continue
		}
		for _, dst := range pending {
			dst.body.UserID = userID
			fulfillOne(ctx, client, dst.target, dst.body)
		}
	}
	if len(targets) == 0 {
		return &pluginv1.FulfillResponse{Message: "no Seerr connection fulfills the requested quality"}, nil
	}
	return &pluginv1.FulfillResponse{Targets: targets}, nil
}

// Older Seerr versions can return only an ID. Reject any conflicting
// identity fields and always require an explicit season set to match.
func matchesLegacyCreate(mr *seerr.MediaRequest, body seerr.CreateRequestBody) bool {
	return mr.ID > 0 && mr.MatchesSeasons(body) &&
		(mr.Media.TMDBID == 0 || mr.Media.TMDBID == body.MediaID) &&
		(mr.Media.MediaType == "" || mr.Media.MediaType == body.MediaType) &&
		(mr.TierOmitted || mr.Is4K == body.Is4K) &&
		(body.UserID == 0 || mr.RequestedBy.ID == 0 || body.UserID == mr.RequestedBy.ID) &&
		(body.ServerID == nil || mr.ServerID == nil || *body.ServerID == *mr.ServerID) &&
		(body.ProfileID == nil || mr.ProfileID == nil || *body.ProfileID == *mr.ProfileID) &&
		(body.RootFolder == "" || mr.RootFolder == "" || body.RootFolder == mr.RootFolder)
}

// fulfillOne submits a single (connection, quality) target.
func fulfillOne(ctx context.Context, client *httpclient.Client, t *pluginv1.FulfillmentTarget, body seerr.CreateRequestBody) {
	created, err := seerr.CreateRequest(ctx, client, body)
	se, isStatusError := errors.AsType[*httpclient.StatusError](err)
	switch {
	case err == nil && created.ID > 0:
		if !matchesLegacyCreate(created, body) {
			t.Status, t.Message = "failed", "Seerr did not confirm the requested title, version, and seasons"
			return
		}
		t.Status = "queued"
		t.ExternalId = itoa(created.ID)
		t.ExternalStatus = itoa(created.MediaStatus())
	case err == nil:
		recoverExisting(ctx, client, t, body, created.Message == "No seasons available to request")
	case isStatusError && se.StatusCode == http.StatusConflict:
		recoverExisting(ctx, client, t, body, true)
	case isStatusError:
		t.Status, t.Message = "failed", fmt.Sprintf("Seerr returned HTTP %d", se.StatusCode)
	default:
		t.Status, t.Message = "failed", "could not confirm the request in Seerr"
	}
}

// recoverExisting resolves a duplicate or an empty create response. A mapped
// user or an explicit season selection always requires an exact owner match.
func recoverExisting(ctx context.Context, client *httpclient.Client, t *pluginv1.FulfillmentTarget, body seerr.CreateRequestBody, duplicate bool) {
	var found *seerr.MediaRequest
	var err error
	if _, scoped := body.Seasons.([]int32); scoped || body.UserID > 0 {
		found, err = seerr.RecoverRequest(ctx, client, body)
	} else {
		found, err = seerr.FindExistingRequest(ctx, client, body.MediaType, body.MediaID, body.Is4K, body.ServerID)
	}
	if err == nil && found != nil {
		t.Status = "queued"
		t.ExternalId = itoa(found.ID)
		t.ExternalStatus = itoa(found.MediaStatus())
		if duplicate {
			t.Message = "already requested in Seerr"
		} else {
			t.Message = "created in Seerr"
		}
		return
	}
	t.Status = "failed"
	if body.ServerID != nil {
		t.Message = fmt.Sprintf("could not find the Seerr request on selected server id %d; an existing request may use a different or unspecified server", *body.ServerID)
	} else if duplicate {
		t.Message = "already requested in Seerr but its request id could not be resolved"
	} else {
		t.Message = "request created in Seerr but its id could not be resolved"
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// CheckStatus probes each target's Seerr request id and maps the status back.
// Queued and downloading targets also carry the download progress Seerr last
// read from its Radarr/Sonarr queue. Targets whose connection is missing, or
// whose probe errors, are skipped so one unreachable connection does not blank
// the whole response.
func (s *Server) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	d := req.GetRequest()
	kind, mediaID, err := mediaTypeAndID(d)
	order := seerr.CreateRequestBody{MediaType: kind, MediaID: mediaID}
	if len(d.GetSeasons()) > 0 {
		seasons, scopeErr := seerr.RequestSeasons(d.GetSeasons())
		if err != nil || scopeErr != nil {
			return &pluginv1.CheckStatusResponse{}, nil
		}
		order.Seasons = seasons
	}

	// Build one Seerr client per connection up front; the target loop reuses it.
	byID := make(map[string]*httpclient.Client, len(req.GetConnections()))
	for _, c := range req.GetConnections() {
		conn := connectionFromRouter(c)
		byID[conn.ID] = httpclient.New(conn.BaseURL, conn.APIKey, nil)
	}

	var statuses []*pluginv1.TargetStatus
	for _, tref := range req.GetTargets() {
		client, ok := byID[tref.GetConnectionId()]
		if !ok {
			continue
		}
		id, err := strconv.Atoi(tref.GetExternalId())
		if err != nil || id <= 0 || itoa(id) != tref.GetExternalId() {
			continue
		}
		mr, err := seerr.GetRequest(ctx, client, id)
		if err != nil {
			var se *httpclient.StatusError
			if errors.As(err, &se) && se.StatusCode == http.StatusNotFound {
				// Deleted in Seerr: 404s forever. Map to a terminal failed
				// status so the target stops sticking queued.
				statuses = append(statuses, &pluginv1.TargetStatus{
					Quality:      tref.GetQuality(),
					ConnectionId: tref.GetConnectionId(),
					Status:       "failed",
					Message:      "request no longer present in Seerr",
				})
			}
			continue // transient errors: skip, retry next cycle
		}
		if mr.ID != id || order.MediaID != 0 && mr.Media.TMDBID != 0 && order.MediaID != mr.Media.TMDBID ||
			order.MediaType != "" && mr.Media.MediaType != "" && order.MediaType != mr.Media.MediaType {
			continue
		}
		mr.LimitLegacySeasons(order)
		if order.Seasons != nil && (mr.Media.TMDBID != order.MediaID || mr.Media.MediaType != order.MediaType || !mr.MatchesSeasons(order)) {
			continue
		}
		st := observeRequestFor(mr, order)
		st.Quality = tref.GetQuality()
		st.ConnectionId = tref.GetConnectionId()
		statuses = append(statuses, st)
	}
	return &pluginv1.CheckStatusResponse{Statuses: statuses}, nil
}

func observeRequestFor(mr *seerr.MediaRequest, order seerr.CreateRequestBody) *pluginv1.TargetStatus {
	st := &pluginv1.TargetStatus{Status: mr.StatusFor(order), ExternalStatus: itoa(mr.MediaStatus())}
	if st.Status != "queued" {
		return st
	}
	st.Progress = downloadProgress(seerr.EvaluateProgress(mr.DownloadsFor(order)))
	switch {
	case st.Progress.GetPhase() == seerr.PhaseDownloading:
		st.Status = "downloading"
	case mr.Status == seerr.StatusRequestPending:
		st.Message = "Awaiting approval"
	case mr.MediaStatus() == seerr.MediaStatusPartiallyAvailable:
		st.Message = "Partially available"
	case mr.MediaStatus() == seerr.MediaStatusProcessing:
		st.Message = "Waiting for download"
	}
	return st
}

// downloadProgress converts the aggregate to the wire message. Nil stays nil,
// which tells the host nothing is in flight.
func downloadProgress(p *seerr.Progress) *pluginv1.DownloadProgress {
	if p == nil {
		return nil
	}
	out := &pluginv1.DownloadProgress{
		Phase:      p.Phase,
		BytesTotal: p.BytesTotal,
		BytesLeft:  p.BytesLeft,
		Downloads:  int32(p.Downloads),
	}
	if p.EstimatedCompletion != nil {
		out.EstimatedCompletion = timestamppb.New(*p.EstimatedCompletion)
	}
	return out
}

// TestConnection verifies the base URL + API key by calling /auth/me, then
// checks any configured Radarr/Sonarr servers against Seerr's. Never returns a
// gRPC error; failure is Ok:false + message.
func (s *Server) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	conn := connectionFromRouter(req.GetConnection())
	client := httpclient.New(conn.BaseURL, conn.APIKey, nil)
	if err := seerr.Me(ctx, client); err != nil {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: err.Error()}, nil
	}
	fieldErrs, unreachable := configuredServerErrors(ctx, newServerLister(client), conn, true)
	if msgs := sortedMessages(fieldErrs); len(msgs) > 0 {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: strings.Join(msgs, "; ")}, nil
	}
	if len(unreachable) > 0 {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: "connected, but could not list Seerr's servers to check " + strings.Join(unreachable, ", ")}, nil
	}
	return &pluginv1.TestConnectionResponse{Ok: true, Message: "connection successful"}, nil
}

// ListConfigOptions fills the Radarr/Sonarr server selects from Seerr's own
// server lists. A Seerr that cannot be reached gets no options, and the form
// falls back to each field's static "Seerr default" option.
func (s *Server) ListConfigOptions(ctx context.Context, req *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	conn := connectionFromRouter(req.GetConnection())
	if strings.TrimSpace(conn.BaseURL) == "" {
		return &pluginv1.ListConfigOptionsResponse{}, nil
	}
	client := httpclient.New(conn.BaseURL, conn.APIKey, nil)
	ctx, cancel := serverLookupContext(ctx)
	defer cancel()
	return &pluginv1.ListConfigOptionsResponse{OptionsByField: serverOptions(ctx, newServerLister(client))}, nil
}

// Validate checks the server selects at save time: a value must be a server
// id, and when Seerr can be reached it must name a server of the field's kind
// and tier. An unreachable Seerr does not block the save; Fulfill and
// TestConnection check again.
func (s *Server) Validate(ctx context.Context, req *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	ctx, cancel := serverLookupContext(ctx)
	defer cancel()
	conn := connectionFromRouter(req.GetConnection())
	checkSeerr := strings.TrimSpace(conn.BaseURL) != ""
	var lister *serverLister
	if checkSeerr {
		lister = newServerLister(httpclient.New(conn.BaseURL, conn.APIKey, nil))
	}
	fieldErrs, _ := configuredServerErrors(ctx, lister, conn, checkSeerr)
	if len(fieldErrs) == 0 {
		return &pluginv1.ValidateResponse{}, nil
	}
	return &pluginv1.ValidateResponse{FieldErrors: fieldErrs}, nil
}

// sortedMessages returns the messages of fieldErrs in server-field order.
func sortedMessages(fieldErrs map[string]string) []string {
	var out []string
	for _, f := range serverFields {
		if m, ok := fieldErrs[f.Key]; ok {
			out = append(out, m)
		}
	}
	return out
}
