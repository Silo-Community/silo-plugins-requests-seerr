package requests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestConnectionAndRulesUseSeerrTierChoices(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test" {
			http.Error(w, "example upstream content", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/auth/me":
			fmt.Fprint(w, `{"id":1}`)
		case "/api/v1/service/radarr":
			fmt.Fprint(w, `[{"id":0,"name":"Movies"},{"id":2,"name":"Movies UHD","is4k":true}]`)
		case "/api/v1/service/sonarr":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer backend.Close()
	key := "radarr_4k_server_id"
	entry := &v1.ConfigEntry{Key: slot, Value: fieldsForTest(t, map[string]any{"url": backend.URL, "api_key": "test", "supports_4k": true, key: "2"})}
	req := &v1.TestConfigurationRequest{Config: []*v1.ConfigEntry{entry}, EditedKey: slot, BeforeSave: true}
	field := entry.Value.Fields[key]
	check := func() *v1.TestConfigurationResponse {
		t.Helper()
		out, err := (Checks{}).TestConfiguration(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := check(); !out.Ok || len(out.OptionsByField[key].GetOptions()) != 3 {
		t.Fatalf("missing server choices %v", out)
	}
	s := New(nil)
	if err := s.Configure(t.Context(), req.Config); err != nil {
		t.Fatal(err)
	}
	form := &v1.RequestRuleFormRequest{MediaType: "movie", BeforeSave: true, Values: fieldsForTest(t, map[string]any{key: "0"})}
	out, err := s.RuleForm(t.Context(), form)
	if err != nil || requestsystem.ValidateRuleForm(out) != nil || out.FieldErrors[key] == "" {
		t.Fatalf("invalid tier accepted %v, %v", out, err)
	}
	form.Values.Fields[key] = field
	if out, err = s.RuleForm(t.Context(), form); err != nil || requestsystem.ValidateRuleForm(out) != nil || len(out.FieldErrors) != 0 {
		t.Fatalf("valid tier rejected %v, %v", out, err)
	}
	entry.Value.Fields[key] = structpb.NewStringValue("0")
	if out := check(); out.Ok || out.FieldErrors[key] == "" {
		t.Fatalf("wrong tier %v", out)
	}
	entry.Value = fieldsForTest(t, map[string]any{"url": backend.URL, "api_key": "wrong key"})
	if out := check(); out.Ok || strings.Contains(out.String(), "example upstream content") {
		t.Fatalf("unexpected sign-in response %v", out)
	}
}
