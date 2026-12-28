package requests

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Server) Act(ctx context.Context, req *v1.RequestActionRequest) (*v1.RequestActionResponse, error) {
	host := s.host()
	if host == nil {
		return nil, errors.New("Silo is not connected")
	}
	if req.GetKind() == create {
		return s.createRequest(ctx, host, req)
	}
	records, err := host.GetRecords(ctx, []string{req.GetRecordId()})
	if err != nil {
		return nil, err
	}
	// Progress updates may have advanced the revision. Check that the
	// action is still offered. Silo checks the last decision at commit.
	if len(records) == 0 || !slices.ContainsFunc(records[0].GetActions(), func(a *v1.RequestAction) bool {
		return a.GetKind() == req.GetKind() && a.GetId() == req.GetActionId()
	}) {
		return staleAction(req.GetRecordId()), nil
	}
	r := records[0]
	if req.GetPreview() {
		if req.GetKind() == decline {
			return actionForm(&v1.RequestForm{Title: "Decline request", SubmitLabel: "Decline", Fields: []*v1.RequestField{
				{Id: "reason", Type: "text", Label: "Reason", Help: "Shown to the requester."},
			}}), nil
		}
		return actionForm(&v1.RequestForm{Title: "Change request"}), nil
	}
	o, err := readOrder(r)
	if err != nil {
		return nil, err
	}
	switch req.GetKind() {
	case approve, retry:
		// A previous attempt may have reached Seerr. In that case a retry
		// must look on the original server, even after a rule change.
		if o.ExternalID == "" {
			cfg := s.settings.Load()
			server, err := cfg.route(r.GetTitle().GetMediaType(), is4K(r), req.GetRules())
			if !o.Attempted {
				if err != nil || server == "" {
					return noRoute(), nil
				}
				o.Endpoint, o.ServerID = cfg.endpoint(), server
			} else {
				o.RetryServerID = ""
				if cfg.endpoint() == o.Endpoint {
					o.RetryServerID = server
				}
			}
		}
		r.Phase, r.Label, r.Reason, r.DueAt = waiting, "", "", timestamppb.Now()
	case decline:
		reason := strings.TrimSpace(req.GetValues().GetFields()["reason"].GetStringValue())
		if len([]rune(reason)) > requestsystem.MaxTextRunes || strings.ContainsRune(reason, 0) {
			return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Invalid{Invalid: &v1.RequestInvalid{FieldErrors: map[string]string{"reason": "Use up to 500 characters."}}}}, nil
		}
		r.Phase, r.Label, r.Reason, r.DueAt = ended, "", reason, nil
	case cancel:
		r.Phase, r.Label, r.Reason, r.DueAt, r.Parts = ended, "Cancelled", "", nil, nil
		if o.Attempted {
			r.Detail = "This request was already sent and may still download."
		}
	default:
		return staleAction(r.Id), nil
	}
	return o.saveAction(ctx, host, req, r, false)
}

func (s *Server) createRequest(ctx context.Context, host Host, req *v1.RequestActionRequest) (*v1.RequestActionResponse, error) {
	title := req.GetTitle()
	media := title.GetMediaType()
	id, err := strconv.Atoi(title.GetExternalIds()["tmdb"])
	if err != nil || id <= 0 || (media != requestsystem.MediaMovie && media != requestsystem.MediaSeries) {
		return refuseAction("unknown_title", "This title cannot be requested."), nil
	}
	if len(req.GetSeasons()) != 0 || req.GetValues().GetFields()["seasons"] != nil {
		return refuseAction("unsupported", "Only full series can be requested."), nil
	}
	cfg := s.settings.Load()
	viewer := req.GetViewer()
	standard, err := cfg.route(media, false, req.GetRules())
	if err != nil || standard == "" {
		return noRoute(), nil
	}
	uhd, err := cfg.route(media, true, req.GetRules())
	if err != nil {
		return noRoute(), nil
	}
	anyResolution := !cfg.offers4K()
	with4K := uhd != "" && grantLevel(viewer, requestsystem.Permission4K) >= v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	choice := req.GetValues().GetFields()["version"]
	facts, err := host.LibraryFactsFor(ctx, viewer.GetAccountId(), viewer.GetProfileId(), []*v1.RequestTitle{title})
	if err != nil {
		return nil, err
	}
	if len(facts) != 1 {
		return nil, errors.New("missing library facts")
	}
	if req.GetPreview() || req.GetInteractive() && with4K && choice == nil {
		form := &v1.RequestForm{Title: "Request movie", SubmitLabel: "Request"}
		if media == requestsystem.MediaSeries {
			form.Title = "Request entire series"
		}
		if with4K {
			versions := &v1.RequestField{Id: "version", Label: "Version", Type: "select", Required: true, Options: []*v1.RequestFieldOption{
				{Value: "standard", Label: "Standard"},
				{Value: "4k", Label: "4K", Permission: requestsystem.Permission4K},
			}}
			for _, option := range versions.Options {
				if available(facts[0], media, option.Value == "4k", anyResolution) {
					option.DisabledReason = "Already in your library"
				} else if versions.DefaultValue == nil {
					versions.DefaultValue = structpb.NewStringValue(option.Value)
				}
			}
			if versions.DefaultValue == nil {
				return alreadyAvailable(), nil
			}
			form.Fields = []*v1.RequestField{versions}
		} else if available(facts[0], media, false, anyResolution) {
			return alreadyAvailable(), nil
		}
		return actionForm(form), nil
	}
	if choice != nil && choice.GetStringValue() != "standard" && choice.GetStringValue() != "4k" {
		return refuseAction("invalid_version", "Choose a version."), nil
	}
	version := "standard"
	server := standard
	r := &v1.RequestRecord{Title: title, Phase: waiting, DueAt: timestamppb.Now(), Detail: "Standard"}
	const approval = v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	needsApproval := grantLevel(viewer, requestsystem.PermissionRequest) == approval
	if choice.GetStringValue() == "4k" {
		if !with4K {
			return refuseAction("not_allowed", "4K is unavailable for this request."), nil
		}
		server, version, r.Detail = uhd, "4k", "4K"
		r.Permissions = []string{requestsystem.Permission4K}
		needsApproval = needsApproval || grantLevel(viewer, requestsystem.Permission4K) == approval
	}
	if available(facts[0], media, is4K(r), anyResolution) {
		return alreadyAvailable(), nil
	}
	r.UniqueKeys = []string{media + ":tmdb:" + strconv.Itoa(id) + ":" + version}
	o := order{Endpoint: cfg.endpoint(), ServerID: server, Watchlist: req.GetOrigin() == "watchlist", AnyResolution: anyResolution}
	return o.saveAction(ctx, host, req, r, needsApproval)
}

func (o order) saveAction(ctx context.Context, host Host, req *v1.RequestActionRequest, r *v1.RequestRecord, needsApproval bool) (*v1.RequestActionResponse, error) {
	saved, p, err := o.commit(ctx, host, r, needsApproval, req.GetActToken())
	if err != nil {
		return nil, err
	}
	switch p.GetCode() {
	case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED:
		switch {
		case req.GetKind() == decline:
			notify(ctx, host, saved, "requester", "declined", "was declined.")
		case saved.GetApproval() == pending && saved.Phase == waiting:
			notify(ctx, host, saved, "approvers", "submitted", "is waiting for approval.")
		case req.GetKind() == approve:
			notify(ctx, host, saved, "requester", "approved", "was approved.")
		}
		return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Done{Done: &v1.RequestDone{RecordIds: []string{saved.GetId()}}}}, nil
	case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE:
		return staleAction(req.GetRecordId()), nil
	case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE:
		return refuseAction(requestsystem.RefusedRequested, "This version has already been requested."), nil
	case v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT:
		return refuseAction("limit", "You have reached your request limit."), nil
	default:
		return refuseAction("not_allowed", "This action is no longer allowed."), nil
	}
}

func grantLevel(v *v1.RequestViewer, key string) v1.RequestPermissionLevel {
	for _, grant := range v.GetGrants() {
		if grant.GetKey() == key {
			return grant.GetLevel()
		}
	}
	return v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_OFF
}

func actionForm(form *v1.RequestForm) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Form{Form: form}}
}

func staleAction(id string) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Stale{Stale: &v1.RequestStale{RecordId: id}}}
}

func refuseAction(code, message string) *v1.RequestActionResponse {
	return &v1.RequestActionResponse{Result: &v1.RequestActionResponse_Refused{Refused: &v1.RequestRefused{Code: code, Message: message}}}
}

func noRoute() *v1.RequestActionResponse {
	return refuseAction("not_configured", "Ask an administrator to check the server for this version.")
}

func alreadyAvailable() *v1.RequestActionResponse {
	return refuseAction(requestsystem.RefusedAvailable, "This version is already in your library.")
}
