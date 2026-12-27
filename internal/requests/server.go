// Package requests runs a Seerr request system. Silo owns approval and storage.
// Only a due event can order, using the same router as built-in requests.
package requests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
)

type Host interface {
	GetRecords(context.Context, []string) ([]*v1.RequestRecord, error)
	FindRecordsByTitle(context.Context, *v1.RequestTitle, bool) ([]*v1.RequestRecord, error)
	Commit(context.Context, []*v1.RequestRecordWrite, string) ([]*v1.RequestRecord, *v1.RequestCommitProblem, error)
	LibraryFacts(context.Context, []*v1.RequestTitle) ([]*v1.LibraryTitleFacts, error)
	LibraryFactsFor(context.Context, string, string, []*v1.RequestTitle) ([]*v1.LibraryTitleFacts, error)
	Notify(context.Context, *v1.NotifyRequestRequest) error
}

type Server struct {
	v1.UnimplementedRequestSystemServer
	v1.UnimplementedRequestRulesServer
	v1.UnimplementedRequestImportServer
	host     func() Host
	settings atomic.Pointer[settings]
}

func New(host func() Host) *Server {
	if host == nil {
		host = func() Host { return nil }
	}
	s := &Server{host: host}
	s.settings.Store(&settings{})
	return s
}

func (s *Server) Describe(context.Context, *v1.DescribeRequestSystemRequest) (*v1.DescribeRequestSystemResponse, error) {
	cfg := s.settings.Load()
	out := &v1.DescribeRequestSystemResponse{MediaTypes: cfg.mediaTypes(), Ready: cfg.ready()}
	if !out.Ready {
		out.Problem = "Add a Seerr server in Settings > Requests."
	}
	if cfg.offers4K() {
		out.Permissions = []*v1.RequestPermission{{
			Key: requestsystem.Permission4K, Name: "Request 4K", Description: "Request the 4K version.",
			MediaTypes: out.MediaTypes, Suggested: v1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL,
		}}
	}
	return out, nil
}

const (
	waiting   = v1.RequestPhase_REQUEST_PHASE_WAITING
	working   = v1.RequestPhase_REQUEST_PHASE_WORKING
	attention = v1.RequestPhase_REQUEST_PHASE_ATTENTION
	done      = v1.RequestPhase_REQUEST_PHASE_DONE
	ended     = v1.RequestPhase_REQUEST_PHASE_ENDED
	removed   = v1.RequestPhase_REQUEST_PHASE_REMOVED
	pending   = v1.RequestApproval_REQUEST_APPROVAL_PENDING

	create  = v1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	approve = v1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	decline = v1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	cancel  = v1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	retry   = v1.RequestActionKind_REQUEST_ACTION_KIND_RETRY
)

// An order pins a single version to its destination. Credentials and the
// requester's address exist only during a call, never in a record.
type order struct {
	Connection string
	Endpoint   string
	ServerID   string
	// Only used if a retry finds no previous order on the same endpoint.
	RetryServerID string
	// Preserve the tiers offered when the person chose this version.
	AnyResolution bool
	Attempted     bool
	ExternalID    string
	Watchlist     bool
}

func readOrder(r *v1.RequestRecord) (order, error) {
	var o order
	if err := json.Unmarshal(r.GetData(), &o); err != nil || o.Connection == "" || o.Endpoint == "" {
		return order{}, errors.New("invalid Seerr order")
	}
	return o, nil
}

func endpoint(c *v1.RouterConnection) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(c.GetBaseUrl())))
}

func is4K(r *v1.RequestRecord) bool {
	return slices.Contains(r.GetPermissions(), requestsystem.Permission4K)
}

func (o *order) target(r *v1.RequestRecord, c *v1.RouterConnection) {
	id := c.GetConfig().GetFields()[serverKey(r.GetTitle().GetMediaType(), is4K(r))].GetStringValue()
	if !o.Attempted {
		o.Connection, o.Endpoint, o.ServerID = c.GetId(), endpoint(c), id
		return
	}
	o.RetryServerID = ""
	if c != nil && endpoint(c) == o.Endpoint {
		o.RetryServerID = id
	}
}

func (o order) commit(ctx context.Context, host Host, r *v1.RequestRecord, needsApproval bool, token string) (*v1.RequestRecord, *v1.RequestCommitProblem, error) {
	data, err := json.Marshal(o)
	if err != nil {
		return nil, nil, err
	}
	r.Data = data
	r.Actions = nil
	if requestsystem.OpenPhase(r.Phase) {
		if needsApproval {
			r.Actions = append(r.Actions,
				&v1.RequestAction{Id: "approve", Kind: approve, Style: "primary"},
				&v1.RequestAction{Id: "decline", Kind: decline, Style: "danger", NeedsInput: true})
		} else if r.Phase == attention {
			r.Actions = append(r.Actions, &v1.RequestAction{Id: "retry", Kind: retry, Style: "primary"})
		}
		r.Actions = append(r.Actions, &v1.RequestAction{Id: "cancel", Kind: cancel, Style: "danger", ConfirmText: "Cancel this request?"})
	}
	write := &v1.RequestRecordWrite{Write: &v1.RequestRecordWrite_Update{Update: r}}
	if r.Id == "" {
		write.Write = &v1.RequestRecordWrite_Create{Create: r}
	}
	records, problem, err := host.Commit(ctx, []*v1.RequestRecordWrite{write}, token)
	if err != nil || problem != nil {
		return nil, problem, err
	}
	if len(records) != 1 {
		return nil, nil, errors.New("Silo did not return the saved request")
	}
	return records[0], nil, nil
}
