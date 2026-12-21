package router

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Validate the entire negotiated envelope before any account or order write.
// A missing observation leaves only that target awaiting confirmation.
func (s *Server) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	if req.GetHost() != nil || req.GetAcceptsNoWrite() || slices.ContainsFunc(req.GetOperations(), func(op *pb.FulfillmentOperation) bool {
		return fulfillment.UsesResults(op.GetJob())
	}) {
		if err := fulfillment.ValidateSubmission(req); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	out := &pb.SubmitResponse{}
	users := map[string]int{}
	for _, op := range req.GetOperations() {
		j := op.GetJob()
		c := findConnection(req.Connections, j.GetConnectionId())
		body, err := orderFor(req.Request, j)
		if c == nil || err != nil || j.GetConnectionId() == "" || op.GetOperationKey() == "" || op.GetTargetId() == "" || op.GetExternalId() != "" || !validJob(c, req.RequestId, req.Request, j) {
			if req.Host == nil {
				out.Results = append(out.Results, failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "invalid", "Check the planned order."))
			}
			continue
		}
		result := s.submitOne(ctx, req, op, c, body, users)
		if result == nil || result.NoWrite && !req.AcceptsNoWrite {
			continue
		}
		out.Results = append(out.Results, result)
	}
	return out, nil
}

func preflight(ctx context.Context, req *pb.SubmitRequest, op *pb.FulfillmentOperation, c *pb.RouterConnection) *pb.FulfillmentResult {
	j := op.Job
	a := &pb.FulfillmentAction{ConnectionId: c.Id, VariantId: j.VariantId, Overrides: j.Settings}
	if req.Host != nil {
		a.ResultId, a.Attributes = j.ResultId, j.Attributes
	}
	v, err := validateDestination(ctx, &pb.ValidateDestinationRequest{Connection: c, MediaType: req.Request.MediaType, Action: a, Host: req.Host}, true)
	if err != nil || len(v.GetDiagnostics()) > 0 {
		return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, "server_lookup", "Could not verify the selected server.")
	}
	if len(v.GetFieldErrors()) > 0 {
		if v.FieldErrors["profile_id"] != "" || v.FieldErrors["root_folder"] != "" {
			return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "choices", "The selected quality profile or library folder is no longer available.")
		}
		return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "destination", "The selected server is no longer available.")
	}
	return nil
}

func (s *Server) submitOne(ctx context.Context, req *pb.SubmitRequest, op *pb.FulfillmentOperation, c *pb.RouterConnection, body seerr.CreateRequestBody, users map[string]int) *pb.FulfillmentResult {
	conn := connectionFromRouter(c)
	client := httpclient.New(conn.BaseURL, conn.APIKey, nil)
	rejected := preflight(ctx, req, op, c)
	if rejected == nil {
		if err := checkSpecials(ctx, client, req.Request.Seasons); errors.Is(err, errSpecialsDisabled) {
			rejected = failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "scope", "Seerr does not accept special episodes.")
		} else if err != nil {
			rejected = failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, "settings", "Could not check the special episode setting.")
		}
	}
	if req.Host == nil {
		if rejected != nil {
			return rejected
		}
		user, ok := users[c.Id]
		if !ok {
			var failed bool
			user, failed = resolveRequesterUserID(ctx, client, conn, req.Request.RequesterEmail, body.Is4K)
			if failed && conn.RequireMappedUser {
				user = -1
			}
			users[c.Id] = user
		}
		if user < 0 {
			return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "mapping", "Could not map the requester.")
		}
		body.UserID = user
		return submitOrder(ctx, client, op, body, 0)
	}

	owner := adminOwner(op.Job)
	if conn.Mapped {
		return s.submitMapped(ctx, req, op, client, conn, body, rejected)
	}
	if owner <= 0 {
		return nil
	}
	if id, err := seerr.AuthenticatedUserID(ctx, client); err != nil || id != owner {
		// A replacement credential does not authorize a different account.
		return nil
	}
	if rejected != nil {
		return boundResult(op, rejected)
	}
	return boundResult(op, submitOrder(ctx, client, op, body, owner))
}

func boundResult(op *pb.FulfillmentOperation, result *pb.FulfillmentResult) *pb.FulfillmentResult {
	result.OwnerBinding = op.Job.GetRecovery().GetOwnerBinding()
	return result
}

// Only a fresh, exclusive claim can prove no write before resolving the
// requester. Never make that assertion after an account creation attempt.
func (s *Server) submitMapped(ctx context.Context, req *pb.SubmitRequest, op *pb.FulfillmentOperation, client *httpclient.Client, conn Connection, body seerr.CreateRequestBody, rejected *pb.FulfillmentResult) *pb.FulfillmentResult {
	claim, err := s.claimMapped(ctx, op)
	if err != nil {
		return nil
	}
	var wrote bool
	if rejected == nil {
		wrote, err = claim.resolve(ctx, client, conn, req.Request.RequesterEmail, body.Is4K)
		if err != nil {
			outcome := pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE
			if errors.Is(err, errMappingUnavailable) {
				outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			}
			rejected = failure(op, outcome, "mapping", "Could not establish the original Seerr account.")
		}
	}
	if rejected != nil {
		if wrote || claim.release(ctx) != nil {
			return nil
		}
		rejected.NoWrite = true
		return rejected
	}
	if claim.record.AsUser {
		body.UserID = claim.record.ID
	}
	return boundResult(op, submitOrder(ctx, client, op, body, claim.record.ID))
}

// Seerr may return a request for another account or only a subset of TV
// seasons. A successful HTTP response alone is insufficient proof.
func matchesOrder(mr *seerr.MediaRequest, body seerr.CreateRequestBody, owner int) bool {
	if mr.ID <= 0 || mr.Media.TMDBID != body.MediaID || mr.Media.MediaType != body.MediaType || mr.Is4K != body.Is4K || !mr.MatchesSeasons(body) {
		return false
	}
	if body.ServerID != nil && (mr.ServerID == nil || *mr.ServerID != *body.ServerID) {
		return false
	}
	if owner == 0 {
		return matchesLegacyCreate(mr, body)
	}
	return mr.RequestedBy.ID == owner && (body.ServerID == nil) == (mr.ServerID == nil) &&
		(body.ProfileID == nil || mr.ProfileID != nil && *mr.ProfileID == *body.ProfileID) &&
		(body.RootFolder == "" || mr.RootFolder == body.RootFolder)
}

func submitOrder(ctx context.Context, client *httpclient.Client, op *pb.FulfillmentOperation, body seerr.CreateRequestBody, owner int) *pb.FulfillmentResult {
	mr, err := seerr.CreateRequest(ctx, client, body)
	if err == nil && mr.ID > 0 {
		match := matchesLegacyCreate(mr, body)
		if owner != 0 {
			match = matchesOrder(mr, body, owner)
			if !match {
				// Some versions return only the request ID. Confirm that
				// specific ID before associating it with this order.
				id := mr.ID
				mr, err = seerr.GetRequest(ctx, client, id)
				match = err == nil && mr.ID == id && matchesOrder(mr, body, owner)
			}
		}
		if match && (!body.RequireWholeSeries || seerr.WholeSeries(ctx, client, body, mr)) {
			return observed(op, mr, body)
		}
		return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN, "unconfirmed", "Could not verify the submitted Seerr request.")
	}
	duplicate := err == nil && body.MediaType == "tv" && mr.Message == "No seasons available to request"
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok {
		duplicate = se.StatusCode == http.StatusConflict
		if se.StatusCode >= 400 && se.StatusCode < 500 && !duplicate && se.StatusCode != http.StatusRequestTimeout && se.StatusCode != http.StatusTooManyRequests {
			return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "rejected", "Seerr rejected the order.")
		}
	}
	if owner != 0 {
		body.UserID = owner
	}
	if mr, err = seerr.RecoverRequest(ctx, client, body); err == nil {
		result := observed(op, mr, body)
		if duplicate && owner != 0 {
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT
		}
		return result
	}
	if duplicate && (owner == 0 || errors.Is(err, seerr.ErrNotFound)) {
		return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "duplicate", "Already requested in Seerr.")
	}
	return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN, "uncertain", "Could not confirm acceptance in Seerr.")
}

func (s *Server) GetStatus(ctx context.Context, req *pb.GetStatusRequest) (*pb.GetStatusResponse, error) {
	out := &pb.GetStatusResponse{}
	for _, op := range req.GetOperations() {
		j := op.GetJob()
		c := findConnection(req.Connections, j.GetConnectionId())
		body, err := orderFor(req.GetRequest(), j)
		if c == nil || err != nil || j.GetConnectionId() == "" || op.GetTargetId() == "" || !validJob(c, req.RequestId, req.Request, j) {
			continue
		}
		var owner int
		if fulfillment.UsesResults(j) {
			owner = s.savedOwner(ctx, op)
			if owner <= 0 {
				continue
			}
			body.UserID = owner
		}
		result := lookupOrder(ctx, req, op, c, body, owner)
		if result != nil {
			out.Results = append(out.Results, boundResult(op, result))
		}
	}
	return out, nil
}

func lookupOrder(ctx context.Context, req *pb.GetStatusRequest, op *pb.FulfillmentOperation, c *pb.RouterConnection, body seerr.CreateRequestBody, owner int) *pb.FulfillmentResult {
	client := httpclient.New(c.BaseUrl, c.ApiKey, nil)
	if op.ExternalId == "" {
		if conn := connectionFromRouter(c); owner == 0 && conn.Mapped {
			// Compatibility with jobs saved before the provider could bind
			// the original mapping. Never create a user during a lookup.
			email := req.GetRequest().GetRequesterEmail()
			if strings.TrimSpace(email) != "" || conn.RequireMappedUser {
				u, err := seerr.FindUserByEmail(ctx, client, email)
				if err != nil || u == nil || u.ID <= 0 {
					return nil
				}
				body.UserID = u.ID
			}
		}
		mr, err := seerr.RecoverRequest(ctx, client, body)
		if err != nil {
			return nil
		}
		return observed(op, mr, body)
	}
	id, e := strconv.Atoi(op.ExternalId)
	if e != nil || id <= 0 || itoa(id) != op.ExternalId {
		return nil
	}
	mr, err := seerr.GetRequest(ctx, client, id)
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok && se.StatusCode == http.StatusNotFound {
		return &pb.FulfillmentResult{TargetId: op.TargetId, ExternalId: op.ExternalId, Outcome: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, Status: "failed", Wording: &pb.RequestStatusWording{Label: "Removed from Seerr"}}
	}
	if err != nil || mr.ID != id {
		return nil
	}
	if owner == 0 {
		mr.LimitLegacySeasons(body)
	}
	if !matchesOrder(mr, body, owner) {
		return nil
	}
	return observed(op, mr, body)
}
