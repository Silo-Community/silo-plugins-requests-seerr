package router

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/structpb"
)

// Profile IDs are local to one service. Resolve even an implicit default
// when a choice is offered, so a changed default cannot silently take it.
func choiceServer(ctx context.Context, l *serverLister, c Connection, media string, uhd bool) (int, error) {
	id, err := resolveServer(ctx, l, c, media, uhd)
	if err != nil {
		return 0, err
	}
	if id != nil {
		return *id, nil
	}
	f := serverFieldFor(media, uhd)
	servers, err := l.list(ctx, f.Kind)
	if err != nil {
		return 0, err
	}
	for _, s := range servers {
		if s.IsDefault && s.Is4K == uhd {
			return s.ID, nil
		}
	}
	return 0, errors.New("no default server for this tier")
}

func choiceRevision(f serverField, id int) string {
	return "1:" + f.Key + ":" + itoa(id)
}

// Seerr returns names and IDs without quality membership. Exclude only
// complete, conventional names for the opposite tier. Custom and mixed
// profiles remain available, and a name is never evidence of delivery.
func selectableProfile(name string, uhd bool) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("-_+/", r)
	})
	var high, standard bool
	for i := 0; i < len(words); i++ {
		word := words[i]
		if (word == "ultra" || word == "full") && i+1 < len(words) && words[i+1] == "hd" {
			word += "hd"
			i++
		}
		switch word {
		case "4k", "uhd", "ultrahd", "2160p":
			high = true
		case "sd", "hd", "fullhd", "480p", "576p", "720p", "1080p":
			standard = true
		case "bluray", "remux", "web":
			// Source names alone don't identify a tier.
		default:
			return true
		}
	}
	if uhd {
		return high || !standard
	}
	return standard || !high
}

func describeRequestFields(ctx context.Context, req *pb.DescribeConnectionRequest, c Connection, d *pb.DescribeConnectionResponse) {
	profile := &pb.AdminFormField{Key: "profile_id", Label: "Quality profile", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Required: true}
	folder := &pb.AdminFormField{Key: "root_folder", Label: "Library folder", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Required: true}
	d.RequesterFields = []*pb.AdminFormField{profile, folder}
	d.ApproverFields = d.RequesterFields
	a := req.GetAction()
	if a == nil {
		return
	}
	media := seerrMedia(req.MediaType)
	uhd := a.VariantId == "uhd"
	if media == "" || (uhd && !c.Supports4K) || (a.GetConnectionId() != "" && a.ConnectionId != c.ID) || (!uhd && a.VariantId != "" && a.VariantId != "standard") {
		d.Diagnostics = append(d.Diagnostics, &pb.FulfillmentDiagnostic{Code: "destination", Message: "Choose a matching destination."})
		return
	}
	f := serverFieldFor(media, uhd)
	overrides := a.Overrides.AsMap()
	if selected, ok := overrides[f.Key]; ok {
		c.Servers[f.Key] = selected
	}
	ctx, cancel := serverLookupContext(ctx)
	defer cancel()
	l := newServerLister(httpclient.New(c.BaseURL, c.APIKey, nil))
	id, err := choiceServer(ctx, l, c, media, uhd)
	if err != nil {
		d.Diagnostics = append(d.Diagnostics, &pb.FulfillmentDiagnostic{Code: "server_lookup", Message: "Choose a valid server for this version.", Retryable: l.errs[f.Kind] != nil})
		return
	}
	opts, err := seerr.LoadServerOptions(ctx, l.client, f.Kind, id)
	if err != nil || opts.Server.ID != id || opts.Server.Is4K != uhd {
		d.Diagnostics = append(d.Diagnostics, &pb.FulfillmentDiagnostic{Code: "options", Message: "Could not check the server options.", Retryable: err != nil})
		return
	}
	d.Revision = choiceRevision(f, id)
	pid := &opts.Server.ActiveProfileID
	anime := media == "tv" && req.GetRequest().GetIsAnime()
	if anime && opts.Server.ActiveAnimeProfileID > 0 {
		pid = &opts.Server.ActiveAnimeProfileID
	}
	if p, ok := overrides[profile.Key]; ok {
		pid, _ = parseServerID(p)
	}
	for _, p := range opts.Profiles {
		if p.ID <= 0 || !selectableProfile(p.Name, uhd) {
			continue
		}
		profile.Options = append(profile.Options, &pb.AdminFormOption{Value: itoa(p.ID), Label: strings.TrimSpace(p.Name)})
		if pid != nil && p.ID == *pid {
			profile.DefaultValue = structpb.NewStringValue(itoa(p.ID))
		}
	}
	path := opts.Server.ActiveDirectory
	if anime && opts.Server.ActiveAnimeDirectory != "" {
		path = opts.Server.ActiveAnimeDirectory
	}
	if v, ok := overrides[folder.Key]; ok {
		path, _ = v.(string)
	}
	for i, root := range opts.RootFolders {
		if strings.TrimSpace(root.Path) == "" {
			continue
		}
		folder.Options = append(folder.Options, &pb.AdminFormOption{Value: root.Path, Label: "Folder " + itoa(i+1)})
		if root.Path == path {
			folder.DefaultValue = structpb.NewStringValue(path)
		}
	}
}
