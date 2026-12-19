package archive

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestArchiveRegistersAndServesSeparateUsageResource(t *testing.T) {
	t.Setenv("TZ", "Europe/Moscow")
	plugin := &Plugin{}
	resources := plugin.managementRegistration()["Resources"].([]map[string]string)
	if len(resources) != 2 || resources[0]["Path"] != "/index.html" || resources[1]["Path"] != "/usage.html" {
		t.Fatalf("resources=%+v", resources)
	}
	for _, name := range []string{"index.html", "usage.html", "other.html"} {
		request, err := json.Marshal(managementRequest{Method: http.MethodGet, Path: "/v0/resource/plugins/cpa-session-archive/" + name})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := plugin.handleManagement(request)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Result managementResponse `json:"result"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		response := result.Result
		want := http.StatusOK
		if name == "other.html" {
			want = http.StatusNotFound
		}
		if response.StatusCode != want {
			t.Fatalf("%s status=%d", name, response.StatusCode)
		}
		if want == http.StatusOK && string(response.Body) != string(managementPage(time.Now())) {
			t.Fatalf("%s body mismatch", name)
		}
	}
}
