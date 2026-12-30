// SPDX-License-Identifier: MIT

package port

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/provider"
)

// DefaultVLLMHost is where `vllm serve` listens unless told otherwise.
const DefaultVLLMHost = "http://localhost:8000"

// VLLMHostEnv is Hydra's own variable: vLLM's --host and --port are flags, not
// environment, so there is nothing of vLLM's to read.
const VLLMHostEnv = "HYDRA_VLLM_HOST"

const vllmPort = 8000

// vllmService discovers a vLLM server. 8000 is every dev server's port, so it
// must answer /version and list its models as owned by vllm.
type vllmService struct {
	base string
	key  string
}

func newVLLMService() *vllmService {
	return &vllmService{
		base: provider.HostFromEnv(VLLMHostEnv, DefaultVLLMHost),
		key:  strings.TrimSpace(os.Getenv("VLLM_API_KEY")),
	}
}

func (s *vllmService) addr() string { return hostPort(s.base, vllmPort) }

// vllmModel is the part of a /v1/models entry read here. max_model_len is the
// window the server was started with, a measurement rather than a ceiling.
type vllmModel struct {
	ID          string `json:"id"`
	OwnedBy     string `json:"owned_by"`
	MaxModelLen int    `json:"max_model_len"`
}

func (s *vllmService) probe(ctx context.Context, caps *capabilities.DB) ([]provider.Head, error) {
	if err := s.version(ctx); err != nil {
		return nil, err
	}
	body, err := s.get(ctx, "/v1/models")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []vllmModel `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	heads := make([]provider.Head, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID != "" && m.OwnedBy == "vllm" {
			heads = append(heads, s.head(m, caps))
		}
	}
	return heads, nil
}

func (s *vllmService) version(ctx context.Context) error {
	body, err := s.get(ctx, "/version")
	if err != nil {
		return err
	}
	var v struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(body, &v) != nil || v.Version == "" {
		return fmt.Errorf("vllm probe: /version carries no version, so this is not vLLM")
	}
	return nil
}

func (s *vllmService) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return nil, err
	}
	if s.key != "" {
		req.Header.Set("Authorization", "Bearer "+s.key)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vllm probe: %s returned %d", path, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func (s *vllmService) head(m vllmModel, caps *capabilities.DB) provider.Head {
	id := "vllm/" + m.ID
	meta := map[string]string{
		"model":        m.ID,
		"model_source": caps.SourceLocal(id, m.ID),
	}
	if m.MaxModelLen > 0 {
		meta["model_ctx"] = strconv.Itoa(m.MaxModelLen)
	}
	return provider.Head{
		ID:       id,
		Name:     m.ID + " (vLLM)",
		Provider: "vllm",
		Source:   "port",
		Endpoint: s.base,
		CapScore: caps.ScoreLocal(id, m.ID),
		// HYDRA_VLLM_HOST may name an https server on another machine, and
		// a head that leaves this one must not reach the local-only policy.
		LocalOnly: provider.IsLoopbackURL(s.base),
		AuthReady: true,
		Meta:      meta,
	}
}
