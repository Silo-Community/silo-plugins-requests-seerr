package requests

import (
	"cmp"
	"context"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const later = "later"

func tierLabel(uhd bool) string {
	if uhd {
		return "4K"
	}
	return "Standard"
}

func serverLabel(id string) string {
	switch id {
	case skip4K:
		return "No 4K copy"
	case seerrDefault:
		return "Seerr default"
	default:
		return "Server " + id
	}
}

// RuleForm shows only the two server picks relevant to this media type.
func (s *Server) RuleForm(ctx context.Context, req *v1.RequestRuleFormRequest) (*v1.RequestRuleFormResponse, error) {
	current := s.settings.Load()
	media := req.GetMediaType()
	if !slices.Contains(current.mediaTypes(), media) {
		return nil, status.Error(codes.InvalidArgument, "Seerr does not handle this type of request.")
	}
	options := current.choices(ctx)
	out := &v1.RequestRuleFormResponse{Form: &v1.RequestForm{}, FieldErrors: map[string]string{}}
	decides := false
	for _, uhd := range []bool{false, true} {
		key := serverKey(media, uhd)
		value := cmp.Or(req.GetValues().GetFields()[key].GetStringValue(), later)
		if uhd && !current.offers4K() && value == later {
			continue
		}
		field := &v1.RequestField{
			Id: key, Type: "select", Label: tierLabel(uhd) + " server",
			Help:    "The first matching rule that chooses a server for this version wins.",
			Options: []*v1.RequestFieldOption{{Value: later, Label: "Leave to later rules"}},
		}
		out.Form.Fields = append(out.Form.Fields, field)
		choices := options[key].GetOptions()
		if len(choices) == 0 {
			choices = []*v1.ConfigOption{{Value: seerrDefault, Label: serverLabel(seerrDefault)}}
			if uhd {
				choices = append(choices, &v1.ConfigOption{Value: skip4K, Label: serverLabel(skip4K)})
			}
		}
		for _, o := range choices {
			label := []rune(strings.Join(strings.Fields(o.GetLabel()), " "))
			if len(field.Options) == requestsystem.MaxOptions {
				break
			}
			field.Options = append(field.Options, &v1.RequestFieldOption{Value: o.GetValue(), Label: cmp.Or(string(label[:min(len(label), requestsystem.MaxLabelRunes)]), serverLabel(o.GetValue()))})
		}
		if uhd && !current.offers4K() {
			out.FieldErrors[key] = "Enable 4K in the Seerr settings first."
		} else if !slices.ContainsFunc(field.Options, func(o *v1.RequestFieldOption) bool { return o.Value == value }) {
			out.FieldErrors[key] = "Check the Seerr connection and choose an available server."
		} else {
			field.DefaultValue = structpb.NewStringValue(value)
		}
		decides = decides || value != later
	}
	if req.GetBeforeSave() && !decides {
		out.FieldErrors[serverKey(media, false)] = "Choose what this rule sets."
	}
	return out, nil
}

// DescribeRules is local, including when an administrator is repairing a
// broken connection. Dispatch checks explicit IDs on Seerr before sending.
func (s *Server) DescribeRules(_ context.Context, req *v1.DescribeRequestRulesRequest) (*v1.DescribeRequestRulesResponse, error) {
	current := s.settings.Load()
	out := &v1.DescribeRequestRulesResponse{}
	media := req.GetMediaType()
	for _, rule := range req.GetRules() {
		one := &v1.RequestRuleSummary{}
		var parts []string
		for _, uhd := range []bool{false, true} {
			key := serverKey(media, uhd)
			v := rule.GetValues().GetFields()[key].GetStringValue()
			if v == "" || v == later {
				continue
			}
			if !current.ready() || !slices.Contains(current.mediaTypes(), media) || (uhd && !current.offers4K()) || (!validServerID(v) && !(uhd && v == skip4K)) {
				one.Problem = "Check the selected version and server in Seerr settings."
				continue
			}
			parts = append(parts, tierLabel(uhd)+" · "+serverLabel(v))
		}
		one.Summary = strings.Join(parts, ", ")
		out.Rules = append(out.Rules, one)
	}
	if current.ready() && slices.Contains(current.mediaTypes(), media) {
		for _, uhd := range []bool{false, true} {
			if uhd && !current.offers4K() {
				continue
			}
			v, id := current.pick(serverKey(media, uhd), req.GetRules())
			out.Outcomes = append(out.Outcomes, &v1.RequestRuleOutcome{Label: tierLabel(uhd), Detail: serverLabel(v), RuleId: id})
		}
	}
	return out, nil
}
