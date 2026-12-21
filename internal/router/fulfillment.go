package router

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/structpb"
)

func (*Server) DescribeConnection(ctx context.Context, req *pb.DescribeConnectionRequest) (*pb.DescribeConnectionResponse, error) {
	c := connectionFromRouter(req.GetConnection())
	negotiated := req.GetHost() != nil
	d := &pb.DescribeConnectionResponse{
		DisplayName: "Seerr", Revision: "1", MediaTypes: []string{"movie", "series"}, RequiredIds: []string{"tmdb"},
		Variants: []*pb.FulfillmentVariant{variant(false, negotiated)}, SupportsSeasons: negotiated, SupportsDelegation: !negotiated,
	}
	if c.Supports4K {
		d.Variants = append(d.Variants, variant(true, negotiated))
	}
	if negotiated {
		d.FieldRoles = map[string]string{"profile_id": fulfillment.FieldRoleProfile, "root_folder": fulfillment.FieldRoleFolder}
		if fulfillment.CheckEvidence(req.Host, d.Variants[0].Attributes) != nil {
			return &pb.DescribeConnectionResponse{Diagnostics: []*pb.FulfillmentDiagnostic{{Code: "evidence", Message: "The host cannot verify the requested resolution."}}}, nil
		}
	}
	if req.GetAction() != nil && !matchesOffer(req.Host, req.Action, c) {
		return &pb.DescribeConnectionResponse{Diagnostics: []*pb.FulfillmentDiagnostic{{Code: "version", Message: "The requested version has changed."}}}, nil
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
	if !matchesOffer(req.GetHost(), action, c) {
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
	owners := make(map[string]int)
	seen := map[string]bool{}
	// Two connections can address the same upstream. An optional alias
	// must never consume the only order for a required action.
	actions := slices.Clone(req.GetActions())
	sort.SliceStable(actions, func(i, j int) bool { return actions[i].GetRequired() && !actions[j].GetRequired() })
	for _, a := range actions {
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
		if _, err := seerr.RequestSeasons(req.Request.Seasons); err != nil ||
			req.ExactSeasons && (req.Host == nil || len(req.Request.Seasons) == 0) ||
			req.Request.MediaType != "series" && len(req.Request.Seasons) > 0 {
			omit("scope", "Choose valid seasons for this series.")
			continue
		}
		v, err := s.ValidateDestination(ctx, &pb.ValidateDestinationRequest{Connection: c, MediaType: req.GetRequest().GetMediaType(), Action: a, Host: req.Host})
		if err != nil {
			return nil, err
		}
		if len(v.Diagnostics) > 0 {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.GetId(), Reason: v.Diagnostics[0]})
			continue
		}
		if len(v.FieldErrors) > 0 {
			first := slices.Sorted(maps.Keys(v.FieldErrors))[0]
			omit("destination", v.FieldErrors[first])
			continue
		}
		offered := variant(a.GetVariantId() == "uhd", req.Host != nil)
		key := serviceAddress(c) + ":" + offered.Id
		if seen[key] {
			omit("duplicate", "This connection already has an order for that version.")
			continue
		}
		job := fulfillment.SingleJob(a, offered)
		job.ConnectionId, job.Key, job.Settings = c.Id, c.Id+":"+offered.Id, v.Settings
		if req.Host != nil {
			job.Key = orderKey(c, req.RequestId, req.Request, offered.Id)
			job.Recovery, err = planOwner(ctx, c, job, owners)
			if err != nil {
				omit("owner", "Could not establish the Seerr account for this order.")
				continue
			}
		}
		seen[key] = true
		p.Jobs = append(p.Jobs, job)
	}
	// The host can claim and dispatch each job separately. For a newly
	// mapped user submit the 4K job first, so only a validated 4K submission
	// asks for those permissions. Keep other connections in their own slots.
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

func observed(op *pb.FulfillmentOperation, mr *seerr.MediaRequest, body seerr.CreateRequestBody) *pb.FulfillmentResult {
	st := observeRequestFor(mr, body)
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
		body.Seasons, err = seerr.RequestSeasons(d.GetSeasons())
		if err != nil {
			return body, err
		}
		body.RequireWholeSeries = fulfillment.UsesResults(j) && len(d.GetSeasons()) == 0
	} else if len(d.GetSeasons()) > 0 {
		return body, errors.New("unexpected seasons for movie")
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
