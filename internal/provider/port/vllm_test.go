// SPDX-License-Identifier: MIT

package port

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/provider"
)

// The shape `vllm serve` answers with, trimmed to the fields read here plus
// enough of the rest to look like the real thing.
const (
	vllmVersionFixture = `{"version": "0.11.0"}`
	vllmModelsFixture  = `{
	  "object": "list",
	  "data": [{
	    "id": "Qwen/Qwen2.5-0.5B-Instruct", "object": "model", "created": 1767000000,
	    "owned_by": "vllm", "root": "Qwen/Qwen2.5-0.5B-Instruct", "parent": null,
	    "max_model_len": 32768, "permission": []
	  }]
	}`
)

func vllmStub(t *testing.T, version, models string, seen *[]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	serve := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if seen != nil {
				*seen = append(*seen, r.Header.Get("Authorization"))
			}
			if body == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		}
	}
	mux.HandleFunc("/version", serve(version))
	mux.HandleFunc("/v1/models", serve(models))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func vllmProbe(t *testing.T, s *vllmService) ([]provider.Head, error) {
	t.Helper()
	caps, err := capabilities.Load("")
	if err != nil {
		t.Fatal(err)
	}
	return s.probe(context.Background(), caps)
}

func TestVLLM_DiscoversEachServedModel(t *testing.T) {
	srv := vllmStub(t, vllmVersionFixture, vllmModelsFixture, nil)
	heads, err := vllmProbe(t, &vllmService{base: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 1 {
		t.Fatalf("heads = %v, want the one served model", ids(heads))
	}
	h := heads[0]
	if h.ID != "vllm/Qwen/Qwen2.5-0.5B-Instruct" || h.Meta["model"] != "Qwen/Qwen2.5-0.5B-Instruct" {
		t.Errorf("ID = %q, model = %q", h.ID, h.Meta["model"])
	}
	if h.Meta["model_ctx"] != "32768" {
		t.Errorf("model_ctx = %q, want the max_model_len the server reported", h.Meta["model_ctx"])
	}
	if !h.LocalOnly {
		t.Error("a vLLM server on loopback is not marked local")
	}
	if reason := executor.Unroutable(h); reason != "" {
		t.Errorf("discovered but not routable: %s", reason)
	}
}

// 8000 is every other dev server's port, so nothing is reported unless the
// server proves it is vLLM.
func TestVLLM_AnotherServiceOnThePortIsNotVLLM(t *testing.T) {
	cases := map[string]struct{ version, models string }{
		"no /version":             {"", vllmModelsFixture},
		"/version without one":    {`{"name": "my-app"}`, vllmModelsFixture},
		"/version is not json":    {`ok`, vllmModelsFixture},
		"models owned by another": {vllmVersionFixture, `{"data":[{"id":"gpt-4o","owned_by":"openai"}]}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := vllmStub(t, c.version, c.models, nil)
			heads, _ := vllmProbe(t, &vllmService{base: srv.URL})
			if len(heads) != 0 {
				t.Errorf("heads = %v from a server that is not vLLM", ids(heads))
			}
		})
	}
}

func TestVLLM_SendsTheKeyWhenOneIsSet(t *testing.T) {
	var seen []string
	srv := vllmStub(t, vllmVersionFixture, vllmModelsFixture, &seen)
	if _, err := vllmProbe(t, &vllmService{base: srv.URL, key: "sk-vllm"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("saw %d requests, want /version and /v1/models", len(seen))
	}
	for _, got := range seen {
		if got != "Bearer sk-vllm" {
			t.Errorf("Authorization = %q, want the VLLM_API_KEY bearer", got)
		}
	}
}

// HYDRA_VLLM_HOST may point at a GPU box over https; a head there leaves the
// machine and must not be handed to the local-only policy.
func TestVLLM_ARemoteServerIsNotLocal(t *testing.T) {
	caps, err := capabilities.Load("")
	if err != nil {
		t.Fatal(err)
	}
	h := (&vllmService{base: "https://gpu.example:8000"}).head(vllmModel{ID: "m", OwnedBy: "vllm"}, caps)
	if h.LocalOnly {
		t.Error("a vLLM head on another machine is marked local")
	}
}

func TestVLLM_HostFromEnv(t *testing.T) {
	t.Setenv(VLLMHostEnv, "127.0.0.1:9000")
	if got := newVLLMService().base; got != "http://127.0.0.1:9000" {
		t.Errorf("base = %q, want the HYDRA_VLLM_HOST address", got)
	}
	t.Setenv(VLLMHostEnv, "")
	if got := newVLLMService().base; got != DefaultVLLMHost {
		t.Errorf("base = %q, want the default", got)
	}
}
