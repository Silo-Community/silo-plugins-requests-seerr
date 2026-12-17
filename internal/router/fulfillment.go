package router

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/structpb"
)

func (*Server) DescribeConnection(ctx context.Context, req *pb.DescribeConnectionRequest) (*pb.DescribeConnectionResponse, error) {
	c := connectionFromRouter(req.GetConnection())
	d := &pb.DescribeConnectionResponse{DisplayName: "Seerr", Revision: "1", MediaTypes: []string{"movie", "series"}, RequiredIds: []string{"tmdb"}, Variants: []*pb.FulfillmentVariant{{Id: "standard", Label: "Standard", IsDefault: true}}, SupportsDelegation: true}
	if c.Supports4K {
		d.Variants = append(d.Variants, &pb.FulfillmentVariant{Id: "uhd", Label: "4K", Is_4K: true})
	}
	media := seerrMedia(req.GetMediaType())
	var fields []serverField
	for _, f := range serverFields {
		if media != "" && f.Kind != serverFieldFor(media, f.Is4K).Kind {
			continue
		}
		if f.Is4K && !c.Supports4K {
			continue
		}
		fields = append(fields, f)
		label := kindLabel(f.Kind)
		if f.Is4K {
			label += " 4K"
		}
		d.RouteFields = append(d.RouteFields, &pb.AdminFormField{Key: f.Key, Label: label + " server", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, DynamicOptions: true})
	}
	if req.GetProbe() {
		ctx, cancel := serverLookupContext(ctx)
		defer cancel()
		l := newServerLister(httpclient.New(c.BaseURL, c.APIKey, nil))
		options := serverOptionsForFields(ctx, l, fields)
		for _, f := range d.RouteFields {
			opts := options[f.Key]
			if opts == nil {
				d.Diagnostics = append(d.Diagnostics, &pb.FulfillmentDiagnostic{Code: "server_lookup", Field: f.Key, Message: "Could not list Seerr servers.", Retryable: true})
				continue
			}
			for _, o := range opts.Options {
				f.Options = append(f.Options, &pb.AdminFormOption{Value: o.Value, Label: o.Label})
			}
		}
	}
	d.RouteFields = append(d.RouteFields, &pb.AdminFormField{Key: "profile_id", Label: "Quality profile", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_NUMBER}, &pb.AdminFormField{Key: "root_folder", Label: "Root folder", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_TEXT})
	describeRequestFields(ctx, req, c, d)
	return d, nil
}

func seerrMedia(kind string) string {
	switch kind {
	case "movie":
		return "movie"
	case "series":
		return "tv"
	}
	return ""
}

func (*Server) ValidateDestination(ctx context.Context, req *pb.ValidateDestinationRequest) (*pb.ValidateDestinationResponse, error) {
	return validateDestination(ctx, req, false)
}

// A late rename can invalidate a selected profile without invalidating
// a locked preset. This job setting is private to the plugin.
const selectedProfileKey = "selected_profile"

func validateDestination(ctx context.Context, req *pb.ValidateDestinationRequest, submitting bool) (*pb.ValidateDestinationResponse, error) {
	c := connectionFromRouter(req.GetConnection())
	action := req.GetAction()
	media := seerrMedia(req.GetMediaType())
	v := &pb.ValidateDestinationResponse{FieldErrors: map[string]string{}}
	if media == "" {
		v.FieldErrors["media_type"] = "Choose a movie or series."
		return v, nil
	}
	if action.GetConnectionId() != "" && action.GetConnectionId() != c.ID {
		v.FieldErrors["connection_id"] = "Select the intended Seerr connection."
		return v, nil
	}
	uhd := action.GetVariantId() == "uhd"
	if (uhd && !c.Supports4K) || (!uhd && action.GetVariantId() != "" && action.GetVariantId() != "standard") {
		v.FieldErrors["variant_id"] = "This Seerr connection does not offer that version."
		return v, nil
	}
	f := serverFieldFor(media, uhd)
	overrides := action.GetOverrides().AsMap()
	checkProfile := submitting && overrides[selectedProfileKey] == true
	if checkProfile {
		delete(overrides, selectedProfileKey)
	}
	for k, x := range overrides {
		if k == "profile_id" || k == "root_folder" {
			continue
		}
		if k != f.Key {
			v.FieldErrors[k] = "This setting cannot be overridden for this destination."
			continue
		}
		c.Servers[k] = x
	}
	choices := action.GetChoices().AsMap()
	for k, value := range choices {
		option, ok := value.(string)
		switch {
		case !ok || option == "":
			v.FieldErrors[k] = "Choose a current value on this server."
		case k == "profile_id":
			id, err := parseServerID(option)
			if err != nil || id == nil || *id <= 0 || itoa(*id) != option {
				v.FieldErrors[k] = "Choose a valid profile."
				continue
			}
			overrides[k] = option
			checkProfile = true
		case k == "root_folder":
			overrides[k] = option
		default:
			v.FieldErrors[k] = "This setting cannot be selected."
		}
	}
	if len(v.FieldErrors) > 0 {
		return v, nil
	}
	ctx, cancel := serverLookupContext(ctx)
	defer cancel()
	l := newServerLister(httpclient.New(c.BaseURL, c.APIKey, nil))
	var id *int
	var err error
	if len(choices) > 0 {
		var selected int
		selected, err = choiceServer(ctx, l, c, media, uhd)
		if err == nil && action.DescriptionRevision != choiceRevision(f, selected) {
			v.FieldErrors[f.Key] = "The server changed. Choose the options again."
			return v, nil
		}
		id = &selected
	} else {
		id, err = resolveServer(ctx, l, c, media, uhd)
	}
	if err != nil {
		if l.errs[f.Kind] != nil {
			v.Diagnostics = append(v.Diagnostics, &pb.FulfillmentDiagnostic{Code: "server_lookup", Field: f.Key, Message: "Could not verify the selected server.", Retryable: true})
		} else {
			v.FieldErrors[f.Key] = "Choose a valid server for this version."
		}
		return v, nil
	}
	settings := map[string]any{f.Key: serverDefault}
	if id != nil {
		settings[f.Key] = itoa(*id)
	}
	profile, hasProfile := overrides["profile_id"]
	folder, hasFolder := overrides["root_folder"]
	if hasProfile || hasFolder {
		if id == nil {
			v.FieldErrors[f.Key] = "Choose a server before selecting a profile or folder."
			return v, nil
		}
		opts, err := seerr.LoadServerOptions(ctx, l.client, f.Kind, *id)
		if err != nil {
			v.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "options", Message: "Could not check the server options.", Retryable: true}}
			return v, nil
		}
		if opts.Server.ID != *id || opts.Server.Is4K != uhd {
			v.FieldErrors[f.Key] = "Check the selected server."
			return v, nil
		}
		if hasProfile {
			pid, err := parseServerID(profile)
			if err == nil && pid != nil && *pid > 0 {
				for _, p := range opts.Profiles {
					if p.ID == *pid && (!checkProfile || selectableProfile(p.Name, uhd)) {
						settings["profile_id"] = *pid
						break
					}
				}
			}
			if settings["profile_id"] == nil {
				v.FieldErrors["profile_id"] = "Select a profile on this server."
			}
		}
		if hasFolder {
			for _, root := range opts.RootFolders {
				if root.Path != "" && root.Path == folder {
					settings["root_folder"] = folder
					break
				}
			}
			if settings["root_folder"] == nil {
				v.FieldErrors["root_folder"] = "Select a folder on this server."
			}
		}
	}
	if checkProfile {
		settings[selectedProfileKey] = true
	}
	v.Settings, _ = structpb.NewStruct(settings)
	return v, nil
}

func findConnection(cs []*pb.RouterConnection, id string) *pb.RouterConnection {
	if id == "" && len(cs) == 1 {
		return cs[0]
	}
	i := slices.IndexFunc(cs, func(c *pb.RouterConnection) bool { return c.GetId() == id && id != "" })
	if i < 0 {
		return nil
	}
	return cs[i]
}

func (s *Server) Plan(ctx context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	p := &pb.PlanResponse{}
	_, _, idErr := mediaTypeAndID(req.GetRequest())
	seen := map[string]bool{}
	for _, a := range req.GetActions() {
		omit := func(code, msg string) {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.GetId(), Reason: &pb.FulfillmentDiagnostic{Code: code, Message: msg}})
		}
		c := findConnection(req.GetConnections(), a.GetConnectionId())
		if c == nil {
			omit("connection", "Choose a Seerr connection.")
			continue
		}
		if idErr != nil {
			omit("missing_id", "Seerr needs a TMDB ID.")
			continue
		}
		if req.GetExactSeasons() {
			omit("scope", "Seerr can only request a whole series.")
			continue
		}
		v, err := s.ValidateDestination(ctx, &pb.ValidateDestinationRequest{Connection: c, MediaType: req.GetRequest().GetMediaType(), Action: a})
		if err != nil {
			return nil, err
		}
		if len(v.Diagnostics) > 0 {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.GetId(), Reason: v.Diagnostics[0]})
			continue
		}
		if len(v.FieldErrors) > 0 {
			for _, msg := range v.FieldErrors {
				omit("destination", msg)
				break
			}
			continue
		}
		variant, label := "standard", "Standard"
		if a.GetVariantId() == "uhd" {
			variant, label = "uhd", "4K"
		}
		key := c.Id + ":" + variant
		if seen[key] {
			omit("duplicate", "This connection already has an order for that version.")
			continue
		}
		seen[key] = true
		p.Jobs = append(p.Jobs, &pb.FulfillmentJob{ConnectionId: c.Id, Key: key, VariantId: variant, Label: label, ActionIds: []string{a.Id}, Settings: v.Settings})
	}
	// The host can claim and dispatch each job separately. For a newly
	// mapped user submit the 4K job first, so only a validated 4K submission
	// grants those permissions. Keep other connections in their own slots.
	for i, job := range p.Jobs {
		if job.VariantId != "uhd" || !connectionFromRouter(findConnection(req.Connections, job.ConnectionId)).Mapped {
			continue
		}
		for k, other := range p.Jobs[:i] {
			if other.ConnectionId == job.ConnectionId {
				p.Jobs[k], p.Jobs[i] = job, other
				break
			}
		}
	}
	return p, nil
}

func failure(op *pb.FulfillmentOperation, outcome pb.FulfillmentOutcome, code, message string) *pb.FulfillmentResult {
	return &pb.FulfillmentResult{TargetId: op.GetTargetId(), Outcome: outcome, Diagnostic: &pb.FulfillmentDiagnostic{Code: code, Message: message, Retryable: outcome == pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE}}
}

func observed(op *pb.FulfillmentOperation, mr *seerr.MediaRequest) *pb.FulfillmentResult {
	st := observeRequest(mr)
	out := &pb.FulfillmentResult{TargetId: op.GetTargetId(), Outcome: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, ExternalId: itoa(mr.ID), Status: st.Status, Progress: st.Progress}
	if st.Message != "" {
		out.Wording = &pb.RequestStatusWording{Label: st.Message}
	}
	return out
}

func orderFor(d *pb.RequestDescriptor, j *pb.FulfillmentJob) (seerr.CreateRequestBody, error) {
	mt, id, err := mediaTypeAndID(d)
	if err != nil || seerrMedia(d.GetMediaType()) == "" || (j.GetVariantId() != "standard" && j.GetVariantId() != "uhd") {
		return seerr.CreateRequestBody{}, errors.New("invalid request")
	}
	body := seerr.CreateRequestBody{MediaType: mt, MediaID: id, Is4K: j.GetVariantId() == "uhd"}
	if mt == "tv" {
		body.Seasons = "all"
	}
	f := serverFieldFor(mt, body.Is4K)
	server, ok := j.GetSettings().AsMap()[f.Key]
	if !ok {
		return body, errors.New("missing server selection")
	}
	settings := j.GetSettings().AsMap()
	body.ProfileID, err = parseServerID(settings["profile_id"])
	if err != nil {
		return body, err
	}
	body.RootFolder, _ = settings["root_folder"].(string)
	body.ServerID, err = parseServerID(server)
	return body, err
}

func (s *Server) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	response := &pb.SubmitResponse{}
	users := map[string]int{}
	for _, op := range req.GetOperations() {
		j := op.GetJob()
		c := findConnection(req.GetConnections(), j.GetConnectionId())
		body, err := orderFor(req.GetRequest(), j)
		if c == nil || err != nil || j.GetConnectionId() == "" || op.GetOperationKey() == "" || op.GetTargetId() == "" || op.GetExternalId() != "" {
			response.Results = append(response.Results, failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "invalid", "Check the planned order."))
			continue
		}
		v, err := validateDestination(ctx, &pb.ValidateDestinationRequest{Connection: c, MediaType: req.Request.MediaType, Action: &pb.FulfillmentAction{ConnectionId: c.Id, VariantId: j.VariantId, Overrides: j.Settings}}, true)
		if err != nil || len(v.GetDiagnostics()) > 0 {
			response.Results = append(response.Results, failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, "server_lookup", "Could not verify the selected server."))
			continue
		}
		if len(v.GetFieldErrors()) > 0 {
			code, message := "destination", "The selected server is no longer available."
			if v.FieldErrors["profile_id"] != "" || v.FieldErrors["root_folder"] != "" {
				code, message = "choices", "The selected quality profile or library folder is no longer available."
			}
			response.Results = append(response.Results, failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, code, message))
			continue
		}
		conn := connectionFromRouter(c)
		client := httpclient.New(conn.BaseURL, conn.APIKey, nil)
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
			response.Results = append(response.Results, failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "mapping", "Could not map the requester."))
			continue
		}
		body.UserID = user
		response.Results = append(response.Results, submitOrder(ctx, client, op, body, conn.Mapped && user == 0))
	}
	return response, nil
}

func submitOrder(ctx context.Context, client *httpclient.Client, op *pb.FulfillmentOperation, body seerr.CreateRequestBody, adminFallback bool) *pb.FulfillmentResult {
	mr, err := seerr.CreateRequest(ctx, client, body)
	if err == nil && mr.ID > 0 {
		return observed(op, mr)
	}
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok && se.StatusCode >= 400 && se.StatusCode < 500 && se.StatusCode != 409 && se.StatusCode != 408 {
		return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED, "rejected", "Seerr rejected the order.")
	}
	if adminFallback {
		// The POST omits the user override. Only recover the API-key owner's request.
		body.UserID, err = seerr.AuthenticatedUserID(ctx, client)
		if err != nil {
			return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN, "uncertain", "Could not confirm acceptance in Seerr.")
		}
	}
	if mr, err = seerr.RecoverRequest(ctx, client, body); err == nil {
		return observed(op, mr)
	}
	return failure(op, pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN, "uncertain", "Could not confirm acceptance in Seerr.")
}

func (*Server) GetStatus(ctx context.Context, req *pb.GetStatusRequest) (*pb.GetStatusResponse, error) {
	out := &pb.GetStatusResponse{}
	for _, op := range req.GetOperations() {
		j := op.GetJob()
		c := findConnection(req.GetConnections(), j.GetConnectionId())
		body, err := orderFor(req.GetRequest(), j)
		if c == nil || err != nil || j.GetConnectionId() == "" {
			continue
		}
		client := httpclient.New(c.BaseUrl, c.ApiKey, nil)
		var mr *seerr.MediaRequest
		if op.ExternalId == "" {
			if conn := connectionFromRouter(c); conn.Mapped {
				email := req.GetRequest().GetRequesterEmail()
				// An absent email forces admin fallback at submission. A missing
				// mapping today cannot prove which account submitted the order.
				if strings.TrimSpace(email) == "" && !conn.RequireMappedUser {
					body.UserID, err = seerr.AuthenticatedUserID(ctx, client)
					if err != nil {
						continue
					}
				} else {
					u, e := seerr.FindUserByEmail(ctx, client, email)
					if e != nil || u == nil || u.ID <= 0 {
						continue
					}
					body.UserID = u.ID
				}
			}
			mr, err = seerr.RecoverRequest(ctx, client, body)
		} else {
			id, e := strconv.Atoi(op.ExternalId)
			if e != nil || id <= 0 {
				continue
			}
			mr, err = seerr.GetRequest(ctx, client, id)
			if se, ok := errors.AsType[*httpclient.StatusError](err); ok && se.StatusCode == 404 {
				out.Results = append(out.Results, &pb.FulfillmentResult{TargetId: op.TargetId, ExternalId: op.ExternalId, Outcome: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, Status: "failed", Wording: &pb.RequestStatusWording{Label: "Removed from Seerr"}})
				continue
			}
			if err == nil && (mr.ID != id || mr.Media.TMDBID != body.MediaID || mr.Media.MediaType != body.MediaType || mr.Is4K != body.Is4K || body.ServerID != nil && (mr.ServerID == nil || *mr.ServerID != *body.ServerID)) {
				continue
			}
		}
		if err == nil {
			out.Results = append(out.Results, observed(op, mr))
		}
	}
	return out, nil
}
