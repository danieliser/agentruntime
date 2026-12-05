package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/modelcatalog"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

func TestV1CapabilitiesPublishTheModelCatalog(t *testing.T) {
	const token = "test-capability-token-that-is-long-enough-123456"
	server := NewServer(session.NewManager(), runtime.NewLocalRuntime(), agent.DefaultRegistry(), ServerConfig{
		LogDir: filepath.Join(t.TempDir(), "logs"), AuthToken: token, ListenerScope: "loopback",
	})
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/api/v1/capabilities", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var envelope struct {
		Data struct {
			Models map[string]modelcatalog.Provider `json:"models"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	want := modelcatalog.Current()
	for _, provider := range want {
		for index := range provider.Models {
			provider.Models[index].InputPerMTok, provider.Models[index].OutputPerMTok = 0, 0
		}
	}
	if !reflect.DeepEqual(envelope.Data.Models, want) {
		t.Fatalf("capabilities models = %+v, want catalog %+v", envelope.Data.Models, want)
	}
}
