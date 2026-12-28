package requests

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
)

func (s *Server) Handle(ctx context.Context, req *v1.HandleRequestEventsRequest) (*v1.HandleRequestEventsResponse, error) {
	host := s.host()
	if host == nil {
		return nil, errors.New("Silo is not connected")
	}
	out := &v1.HandleRequestEventsResponse{}
	var failed error
	for _, evt := range req.GetEvents() {
		// Leave enough time to return partial acknowledgements. Unstarted
		// work comes back after the host's claim expires.
		deadline, bounded := ctx.Deadline()
		if ctx.Err() != nil || bounded && len(out.HandledIds) > 0 && time.Until(deadline) < 40*time.Second {
			break
		}
		if err := s.handle(ctx, host, evt); err != nil {
			failed = err
			continue
		}
		out.HandledIds = append(out.HandledIds, evt.GetId())
	}
	if len(out.HandledIds) == 0 && failed != nil {
		return nil, failed
	}
	return out, nil
}

func (s *Server) handle(ctx context.Context, h Host, event *v1.RequestEvent) error {
	var records []*v1.RequestRecord
	var err error
	switch e := event.GetEvent().(type) {
	case *v1.RequestEvent_RecordDue:
		records, err = h.GetRecords(ctx, []string{e.RecordDue.GetId()})
	case *v1.RequestEvent_LibraryChanged:
		records, err = h.FindRecordsByTitle(ctx, e.LibraryChanged, false)
	case *v1.RequestEvent_WatchlistRemoved:
		records, err = h.FindRecordsByTitle(ctx, e.WatchlistRemoved.GetTitle(), true)
	default:
		// Removed people have no remaining records. No orders to recall.
		return nil
	}
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.Phase == ended {
			continue
		}
		o, err := readOrder(r)
		if err != nil {
			return err
		}
		if w := event.GetWatchlistRemoved(); w != nil {
			if o.Watchlist && !o.Attempted && w.GetAccountId() == r.AccountId && w.GetProfileId() == r.ProfileId {
				r.Phase, r.Label, r.DueAt = ended, "Cancelled", nil
				if err := o.save(ctx, h, r); err != nil {
					return err
				}
			}
			continue
		}
		if err := o.advance(ctx, h, s.settings.Load(), r, event); err != nil {
			return err
		}
	}
	return nil
}

func canApprove(actions []*v1.RequestAction) bool {
	return slices.ContainsFunc(actions, func(a *v1.RequestAction) bool { return a.Kind == approve })
}

func (o order) save(ctx context.Context, h Host, r *v1.RequestRecord) error {
	actions := r.Actions
	saved, p, err := o.commit(ctx, h, r, r.Approval == pending, "")
	// The host can require approval at creation after grants were read.
	// If it rejects the arrival, leave the approver a decision to make.
	if err == nil && r.Phase == done && r.Approval == pending && p.GetCode() == v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL {
		if canApprove(actions) {
			return nil
		}
		r.Phase = waiting
		saved, p, err = o.commit(ctx, h, r, true, "")
	}
	if err != nil {
		return err
	}
	if p != nil {
		return fmt.Errorf("saving request: %s", p.GetCode())
	}
	switch saved.Phase {
	case done:
		notify(ctx, h, saved, "requester", "available", "is available.")
	case attention:
		notify(ctx, h, saved, "approvers", "failed", "needs attention.")
	case ended:
		if saved.Failed {
			notify(ctx, h, saved, "requester", "failed", "could not be fulfilled.")
		}
	}
	return nil
}

func notify(ctx context.Context, h Host, r *v1.RequestRecord, audience, kind, message string) {
	text := "“" + r.GetTitle().GetName() + "” " + message
	if len([]rune(text)) > requestsystem.MaxTextRunes {
		text = "Your request " + message
	}
	if err := h.Notify(ctx, &v1.NotifyRequestRequest{RecordId: r.Id, Audience: audience, Kind: kind, DedupeKey: kind, Text: text}); err != nil {
		slog.WarnContext(ctx, "could not send a request notification", "kind", kind)
	}
}

func (o order) advance(ctx context.Context, h Host, cfg *settings, r *v1.RequestRecord, event *v1.RequestEvent) error {
	switch r.Approval {
	case pending, v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED, v1.RequestApproval_REQUEST_APPROVAL_GRANTED:
	default:
		return nil
	}
	titles := []*v1.RequestTitle{r.Title}
	facts, err := h.LibraryFacts(ctx, titles)
	if err != nil {
		return err
	}
	if len(facts) != 1 {
		return errors.New("missing library facts")
	}
	media := r.Title.GetMediaType()
	if r.Phase == done {
		// Future episodes appearing in the catalog cannot undo a delivery.
		if !facts[0].GetSettling() && !hasCopy(facts[0], media, is4K(r), o.AnyResolution) {
			r.Phase, r.DueAt = removed, nil
			return o.save(ctx, h, r)
		}
		return nil
	}
	// Silo can confirm an independent arrival without approval only for
	// requests using the base permission. A 4K request still needs approval.
	if (r.Approval != pending || !is4K(r)) && available(facts[0], media, is4K(r), o.AnyResolution) {
		seen, err := h.LibraryFactsFor(ctx, r.AccountId, r.ProfileId, titles)
		if err != nil {
			return err
		}
		if len(seen) != 1 {
			return errors.New("missing requester library facts")
		}
		switch {
		case available(seen[0], media, is4K(r), o.AnyResolution):
			r.Phase, r.Label, r.Reason, r.DueAt, r.Parts = done, "", "", nil, nil
			return o.save(ctx, h, r)
		case r.Phase != removed && r.Approval != pending:
			return o.pause(ctx, h, r, checkRequest)
		}
	}
	if r.Approval == pending {
		if !canApprove(r.Actions) {
			r.Phase, r.Label, r.DueAt = waiting, "", nil
			if err := o.save(ctx, h, r); err != nil {
				return err
			}
			notify(ctx, h, r, "approvers", "submitted", "is waiting for approval.")
		}
		return nil
	}
	// Library changes can only update availability. They cannot place orders
	// or retry an order while the original HTTP call may still be in flight.
	if event.GetRecordDue() == nil || !requestsystem.OpenPhase(r.Phase) || r.Phase == attention {
		return nil
	}
	if r.DueAt == nil || event.GetRecordDue().GetRevision() != r.Revision && time.Until(r.DueAt.AsTime()) > time.Second {
		return nil
	}
	return o.dispatch(ctx, h, cfg, r, event.GetRequesterEmail())
}

func (o order) dispatch(ctx context.Context, h Host, cfg *settings, r *v1.RequestRecord, email string) error {
	media := r.Title.GetMediaType()
	if !cfg.ready() || cfg.endpoint() != o.Endpoint {
		return o.pause(ctx, h, r, checkRequest)
	}
	client := httpclient.New(cfg.address, cfg.apiKey, nil)
	if o.ExternalID != "" {
		return o.poll(ctx, h, r, client)
	}
	if !slices.Contains(cfg.mediaTypes(), media) || is4K(r) && !cfg.offers4K() {
		return o.pause(ctx, h, r, checkRequest)
	}
	tmdb, err := strconv.Atoi(r.Title.GetExternalIds()["tmdb"])
	if err != nil || tmdb <= 0 {
		return o.pause(ctx, h, r, checkRequest)
	}
	body := seerr.CreateRequestBody{MediaType: media, MediaID: tmdb, Is4K: is4K(r)}
	if media == requestsystem.MediaSeries {
		body.MediaType, body.Seasons = "tv", "all"
	}
	intent := o
	if o.Attempted {
		// An earlier worker may have crashed after Seerr accepted the request.
		// Only an explicit retry can resubmit after a negative lookup.
		probe, stop := context.WithTimeout(ctx, 10*time.Second)
		existing, err := seerr.FindExistingRequest(probe, client, body.MediaType, tmdb, body.Is4K, o.serverID())
		stop()
		switch {
		case existing != nil && !o.canRecover(existing):
			// History alone cannot establish whether the new order was
			// accepted. Even a retry must first resolve that uncertainty.
			return o.pause(ctx, h, r, "Ask an administrator to check the previous request on the server before trying again.")
		case existing != nil:
			o.ExternalID = strconv.Itoa(existing.ID)
			return o.poll(ctx, h, r, client)
		case !errors.Is(err, seerr.ErrNotFound):
			r.Label, r.DueAt = "Waiting for server", nextCheck(time.Minute)
			return o.save(ctx, h, r)
		case r.Phase != waiting || o.RetryServerID == "":
			return o.pause(ctx, h, r, checkRequest)
		default:
			intent.ServerID, intent.RetryServerID = o.RetryServerID, ""
		}
	}
	mapped := cfg.config["requester_mode"] == "mapped"
	if mapped && strings.TrimSpace(email) == "" {
		return o.pause(ctx, h, r, "Ask an administrator to check that this account has an email address and that Silo can share it.")
	}
	// Silo checks permissions and approval on this transition. Persist the
	// recovery target before any write, including creation of a mapped user.
	r.Phase, r.Label, r.DueAt = working, "Submitting", nextCheck(time.Minute)
	intent.Attempted = true
	saved, p, err := intent.commit(ctx, h, r, false, "")
	if err != nil {
		return err
	}
	if p != nil {
		// Re-entering WAITING lets the host apply a new approval requirement.
		if p.GetCode() == v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL {
			r.Phase, r.Label, r.DueAt = waiting, "", timestamppb.Now()
			r.Approval = pending
			if err := o.save(ctx, h, r); err != nil {
				return err
			}
			notify(ctx, h, r, "approvers", "submitted", "is waiting for approval.")
			return nil
		}
		if p.GetCode() == v1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION {
			return o.fail(ctx, h, r, "Stopped")
		}
		return fmt.Errorf("starting request: %s", p.GetCode())
	}
	call, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	// Seerr may silently substitute its default if a chosen server is gone.
	// A failed check or mapping cannot have placed a media order.
	body.ServerID = intent.serverID()
	if body.ServerID != nil {
		servers, err := seerr.ListServers(call, client, serviceKind(media))
		if err != nil || !slices.ContainsFunc(servers, func(s seerr.Server) bool {
			return s.ID == *body.ServerID && s.Is4K == body.Is4K
		}) {
			intent.Attempted = false
			return intent.pause(ctx, h, saved, checkRequest)
		}
	}
	if mapped {
		body.UserID = seerr.RequesterID(call, client, email, body.Is4K, cfg.config["auto_approve"] == true)
		if body.UserID == 0 && cfg.config["require_mapped_user"] == true {
			intent.Attempted = false
			return intent.pause(ctx, h, saved, checkRequest)
		}
	}
	created, err := seerr.CreateRequest(call, client, body)
	if err != nil || created.ID <= 0 {
		// A conflict, empty reply or lost response all take the same recovery
		// path on the next due event. Never save a remote error body.
		return nil
	}
	intent.ExternalID = strconv.Itoa(created.ID)
	saved.Label, saved.DueAt = "Queued", nextCheck(time.Minute)
	return intent.save(ctx, h, saved)
}

func nextCheck(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(time.Now().Add(d)) }

const checkRequest = "Ask an administrator to check this request."

func (o order) fail(ctx context.Context, h Host, r *v1.RequestRecord, label string) error {
	r.Phase, r.Label, r.Failed, r.DueAt, r.Parts = ended, label, true, nil, nil
	return o.save(ctx, h, r)
}

func (o order) pause(ctx context.Context, h Host, r *v1.RequestRecord, reason string) error {
	r.Phase, r.Label, r.Reason, r.DueAt, r.Parts = attention, "", reason, nil, nil
	return o.save(ctx, h, r)
}

// Server IDs are validated when an order is created and on every read.
func (o order) serverID() *int {
	if o.ServerID == seerrDefault {
		return nil
	}
	id, _ := strconv.Atoi(o.ServerID)
	return &id
}

func (o order) canRecover(existing *seerr.MediaRequest) bool {
	if o.ServerID != seerrDefault && (existing.ServerID == nil || strconv.Itoa(*existing.ServerID) != o.ServerID) {
		return false
	}
	if existing.Media.MediaType == "tv" && !existing.CoversSeries {
		return false
	}
	switch existing.Status {
	case seerr.StatusRequestDeclined, seerr.StatusRequestFailed:
		return false
	case seerr.StatusRequestCompleted:
		return existing.MediaStatus() == seerr.MediaStatusAvailable
	default:
		// Some compatible servers omit the request status.
		return true
	}
}

func (o order) poll(ctx context.Context, h Host, r *v1.RequestRecord, client *httpclient.Client) error {
	id, err := strconv.Atoi(o.ExternalID)
	if err != nil || id <= 0 {
		return o.pause(ctx, h, r, checkRequest)
	}
	call, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	current, err := seerr.GetRequest(call, client, id)
	r.Phase, r.Label, r.Parts, r.DueAt = working, "Waiting for server", nil, nextCheck(time.Minute)
	if err != nil {
		if status, ok := errors.AsType[*httpclient.StatusError](err); ok && status.StatusCode == http.StatusNotFound {
			return o.fail(ctx, h, r, "Request failed")
		}
		return o.save(ctx, h, r)
	}
	switch seerr.MapStatus(current.Status, current.MediaStatus()) {
	case "failed":
		return o.fail(ctx, h, r, "Request failed")
	case "completed":
		// Only a library scan can establish availability for this profile.
		r.Label, r.DueAt = "Waiting for library", nextCheck(5*time.Minute)
	case "queued":
		r.Label = "Queued"
	case "downloading":
		r.Label = "Downloading"
	}
	if done, total := current.DownloadProgress(); total > 0 {
		r.Parts = []*v1.RequestPart{{Label: r.Detail, Phase: working, Done: done, Total: total}}
	}
	return o.save(ctx, h, r)
}
