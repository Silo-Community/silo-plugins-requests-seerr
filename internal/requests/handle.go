package requests

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/router"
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

func (o order) save(ctx context.Context, h Host, r *v1.RequestRecord) error {
	saved, p, err := o.commit(ctx, h, r, r.Approval == pending, "")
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
		if saved.Label != "Cancelled" {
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
	if r.Approval == pending {
		if !slices.ContainsFunc(r.Actions, func(a *v1.RequestAction) bool { return a.Kind == approve }) {
			r.Phase, r.Label, r.DueAt = waiting, "", nil
			if err := o.save(ctx, h, r); err != nil {
				return err
			}
			notify(ctx, h, r, "approvers", "submitted", "is waiting for approval.")
		}
		return nil
	}
	if r.Approval != v1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED && r.Approval != v1.RequestApproval_REQUEST_APPROVAL_GRANTED {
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
	if available(facts[0], media, is4K(r), o.AnyResolution) {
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
		case r.Phase != removed:
			return o.pause(ctx, h, r, checkRequest)
		}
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
	c := cfg.connection(o.Connection)
	if c == nil || endpoint(c) != o.Endpoint {
		return o.pause(ctx, h, r, checkRequest)
	}
	if o.ExternalID != "" {
		return o.poll(ctx, h, r, c)
	}
	if !slices.Contains(cfg.mediaTypes(), media) || is4K(r) && !cfg.offers4K() {
		return o.pause(ctx, h, r, checkRequest)
	}
	intent := o
	if o.Attempted {
		// An earlier worker may have crashed after Seerr accepted the request.
		// Only an explicit retry can resubmit after a negative lookup.
		existing, err := lookup(ctx, r, c)
		switch {
		case existing != nil && (!o.matchesServer(existing) || !router.Recoverable(existing)):
			// History alone cannot establish whether the new order was
			// accepted. Even a retry must first resolve that uncertainty.
			return o.pause(ctx, h, r, "Ask an administrator to check the previous request on the server before trying again.")
		case existing != nil:
			o.ExternalID = strconv.Itoa(existing.ID)
			return o.poll(ctx, h, r, c)
		case !errors.Is(err, seerr.ErrNotFound):
			r.Label, r.DueAt = "Waiting for server", nextCheck(time.Minute)
			return o.save(ctx, h, r)
		case r.Phase != waiting || o.RetryServerID == "":
			return o.pause(ctx, h, r, checkRequest)
		default:
			intent.ServerID, intent.RetryServerID = o.RetryServerID, ""
		}
	}
	if cfg.config["requester_mode"] == "mapped" && strings.TrimSpace(email) == "" {
		return o.pause(ctx, h, r, "Ask an administrator to check that this account has an email address and that Silo can share it.")
	}
	// Silo checks permissions and approval on this transition. Persist the
	// recovery target before any write, including creation of a mapped user.
	r.Phase, r.Label, r.DueAt = working, "Submitting", nextCheck(time.Minute)
	c.Config.Fields[serverKey(media, is4K(r))] = structpb.NewStringValue(intent.ServerID)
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
			r.Phase, r.Label, r.DueAt = ended, "Stopped", nil
			return o.save(ctx, h, r)
		}
		return fmt.Errorf("starting request: %s", p.GetCode())
	}
	call, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	resp, err := router.New().Fulfill(call, &v1.FulfillRequest{
		Request:     &v1.RequestDescriptor{MediaType: media, ExternalIds: r.Title.GetExternalIds(), RequesterEmail: email},
		Connections: []*v1.RouterConnection{c},
		Qualities:   []*v1.RequestedQuality{{Id: r.Detail, Is4K: is4K(r)}},
	})
	if err == nil && len(resp.GetTargets()) == 0 {
		// A required account mapping failed before any media submission.
		// Do not adopt an unrelated order for that title on recovery.
		return o.pause(ctx, h, saved, checkRequest)
	}
	if err != nil || len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetExternalId() == "" {
		// Leave the intent due. Never persist or display a remote error body.
		return nil
	}
	intent.ExternalID = resp.GetTargets()[0].GetExternalId()
	saved.Label, saved.DueAt = "Queued", nextCheck(time.Minute)
	return intent.save(ctx, h, saved)
}

func nextCheck(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(time.Now().Add(d)) }

const checkRequest = "Ask an administrator to check this request."

func (o order) pause(ctx context.Context, h Host, r *v1.RequestRecord, reason string) error {
	r.Phase, r.Label, r.Reason, r.DueAt, r.Parts = attention, "", reason, nil, nil
	return o.save(ctx, h, r)
}

func (o order) matchesServer(existing *seerr.MediaRequest) bool {
	return o.ServerID == seerrDefault || existing.ServerID != nil && strconv.Itoa(*existing.ServerID) == o.ServerID
}

// Check the destination after lookup. Filtering out an order with a missing
// or different server ID here would turn uncertainty into permission to write.
func lookup(ctx context.Context, r *v1.RequestRecord, c *v1.RouterConnection) (*seerr.MediaRequest, error) {
	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	media := r.Title.GetMediaType()
	if media == requestsystem.MediaSeries {
		media = "tv"
	}
	tmdb, _ := strconv.Atoi(r.Title.GetExternalIds()["tmdb"])
	return seerr.FindExistingRequest(ctx, httpclient.New(c.BaseUrl, c.ApiKey, nil), media, tmdb, is4K(r), nil)
}

func (o order) poll(ctx context.Context, h Host, r *v1.RequestRecord, c *v1.RouterConnection) error {
	call, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	resp, err := router.New().CheckStatus(call, &v1.CheckStatusRequest{
		Connections: []*v1.RouterConnection{c},
		Targets:     []*v1.TargetRef{{ConnectionId: c.Id, ExternalId: o.ExternalID, Quality: r.Detail}},
	})
	if err != nil {
		return err
	}
	r.Phase, r.Label, r.Parts, r.DueAt = working, "Waiting for server", nil, nextCheck(time.Minute)
	if len(resp.GetStatuses()) == 1 {
		t := resp.GetStatuses()[0]
		switch t.GetStatus() {
		case "failed":
			r.Phase, r.Label, r.DueAt = ended, "Request failed", nil
		case "completed":
			// Only a library scan can establish availability for this profile.
			r.Label, r.DueAt = "Waiting for library", nextCheck(5*time.Minute)
		case "queued":
			r.Label = "Queued"
		case "downloading":
			r.Label = "Downloading"
		}
		if progress := t.GetProgress(); progress.GetBytesTotal() > 0 {
			r.Parts = []*v1.RequestPart{{Label: r.Detail, Phase: working, Done: progress.GetBytesTotal() - progress.GetBytesLeft(), Total: progress.GetBytesTotal()}}
		}
	}
	return o.save(ctx, h, r)
}
