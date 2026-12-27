package requests

import (
	"strings"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"
)

func fieldsForTest(t *testing.T, values map[string]any) *structpb.Struct {
	t.Helper()
	fields, err := structpb.NewStruct(values)
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestImportResolvesEachTierBeforeReplacingDefaults(t *testing.T) {
	server := New(nil)
	ctx := t.Context()
	destination := func(values map[string]any) *v1.ImportDestination {
		return &v1.ImportDestination{ConnectionId: "old", Overrides: fieldsForTest(t, values)}
	}
	req := &v1.PlanRequestImportRequest{
		Advanced: true,
		Connections: []*v1.ImportConnection{{
			Id: "old", SupportedMediaTypes: []string{"movie"},
			Config: fieldsForTest(t, map[string]any{
				"supports_4k": true, "requester_mode": "mapped", "require_mapped_user": true,
				"radarr_server_id": 0, "radarr_4k_server_id": "5", "api_key": "should not be copied",
			}),
		}},
		Routes: []*v1.ImportRoute{
			{Id: "override", MediaType: "movie", Hd: destination(nil), Uhd: destination(map[string]any{"radarr_4k_server_id": "default"})},
			{Id: "disable", MediaType: "movie", SkipUhd: true},
			{Id: "else", MediaType: "movie", Fallback: true, Hd: destination(map[string]any{"radarr_server_id": "2"})},
		},
	}
	plan, err := server.PlanImport(ctx, req)
	if err != nil || plan.GetProblem() != "" || len(plan.GetConnections()) != 1 || len(plan.GetRules()) != 2 {
		t.Fatalf("plan %v, %v", plan, err)
	}
	if strings.Contains(plan.String(), "should not be copied") {
		t.Fatal("import retained secret data from plugin config")
	}
	if server.settings.Load().ready() {
		t.Fatal("planning changed the active system")
	}
	entry := plan.GetConnections()[0]
	if entry.Key != slot || entry.ConnectionId != "old" {
		t.Fatal("lost connection identity")
	}
	values := entry.Values.AsMap()
	values["url"], values["api_key"] = "https://seerr.example", "test"
	if err := server.Configure(ctx, []*v1.ConfigEntry{{Key: entry.Key, Value: fieldsForTest(t, values)}}); err != nil {
		t.Fatal(err)
	}
	cfg := server.settings.Load()
	if c, _ := cfg.route("series", false, nil); c != nil {
		t.Fatal("added unsupported series")
	}
	fields := cfg.connection(slot).Config.GetFields()
	if fields["api_key"] != nil || fields["requester_mode"].GetStringValue() != "mapped" ||
		!fields["require_mapped_user"].GetBoolValue() || fields["auto_approve"].GetBoolValue() {
		t.Fatal("changed requester mapping or copied a credential into config")
	}
	var rules []*v1.RequestRule
	for _, r := range plan.Rules {
		rules = append(rules, &v1.RequestRule{Id: r.RouteId, Values: r.Values})
	}
	for _, tc := range []struct {
		uhd   bool
		rules []*v1.RequestRule
		want  string
	}{
		{false, nil, "2"}, {true, nil, ""},
		{false, rules, "0"}, {true, rules, "default"},
		{true, rules[1:], ""}, {false, rules[1:], "2"},
	} {
		c, err := cfg.route("movie", tc.uhd, tc.rules)
		if err != nil || (c == nil) != (tc.want == "") || c.GetConfig().GetFields()[serverKey("movie", tc.uhd)].GetStringValue() != tc.want {
			t.Fatalf("tier %+v did not match", tc)
		}
	}
	preview, err := server.DescribeRules(ctx, &v1.DescribeRequestRulesRequest{MediaType: "movie", Rules: rules})
	if err != nil || requestsystem.ValidateRuleDescriptions(2, preview) != nil ||
		len(preview.GetOutcomes()) != 2 || preview.Outcomes[1].RuleId != "override" || preview.Outcomes[1].Detail != "Seerr default" {
		t.Fatalf("unexpected rule preview %v", preview)
	}
}

func TestImportRefusesAmbiguousOrUnsupportedDestination(t *testing.T) {
	c := &v1.ImportConnection{Id: "a"}
	hd := &v1.ImportDestination{ConnectionId: c.Id}
	fallback := &v1.ImportRoute{Id: "default", MediaType: "series", Hd: hd, Fallback: true}
	other := &v1.ImportDestination{ConnectionId: "another"}
	wrong := &v1.ImportDestination{ConnectionId: "a", Overrides: fieldsForTest(t, map[string]any{"requester_mode": "admin"})}
	for _, req := range []*v1.PlanRequestImportRequest{
		{Connections: []*v1.ImportConnection{c, c}},
		{Connections: []*v1.ImportConnection{c}, Routes: []*v1.ImportRoute{{Id: "other", MediaType: "series", Hd: other}, fallback}},
		{Connections: []*v1.ImportConnection{c}, Routes: []*v1.ImportRoute{{Id: "wrong", MediaType: "series", Hd: wrong}, fallback}},
	} {
		out, err := new(Server).PlanImport(t.Context(), req)
		if err != nil || out.GetProblem() == "" || len(out.GetConnections())+len(out.GetRules()) != 0 {
			t.Fatalf("unsafe plan %v, %v", out, err)
		}
	}
}
