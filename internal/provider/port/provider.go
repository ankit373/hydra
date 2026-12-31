// SPDX-License-Identifier: MIT

// Package port discovers AI heads running as local HTTP services.
// To add a new local service: implement a portService and add it to the list
// Discover hands to discover, which dials and probes them all concurrently.
package port

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/provider"
)

func init() { provider.Register(&Provider{}) }

var httpClient = &http.Client{Timeout: 2 * time.Second}

// portService probes a specific address and returns discovered Heads.
//
// addr is a host:port, not a bare port: $OLLAMA_HOST can move Ollama to another
// host as well as another port, and a liveness check aimed at the wrong address
// answers a different question than the probe that follows it (#282).
type portService interface {
	addr() string
	probe(ctx context.Context, caps *capabilities.DB) ([]provider.Head, error)
}

// Provider scans well-known local ports for running model servers.
type Provider struct{}

func (p *Provider) ID() string { return "port" }

func (p *Provider) Discover(ctx context.Context) ([]provider.Head, error) {
	caps, err := capabilities.Load(capabilities.DefaultOverlayPath())
	if err != nil {
		return nil, err
	}

	// Base URLs are resolved here, once, and handed to the services, so a
	// service can be constructed against a test server, and so the address the
	// liveness dial uses is provably the same one the probe and the head's
	// Endpoint use.
	return discover(ctx, caps, []portService{
		&ollamaService{base: provider.OllamaHost()},
		newLMStudioService(),
		newLiteLLMService(),
		newLlamaCppService(),
		newVLLMService(),
	}), nil
}

// discover dials and probes every service concurrently. Serially, a dead
// service cost the whole dial timeout before the next dial began, so the floor
// grew with the service list on every probe, status and dispatch (#750).
//
// Results land in a per-service slot rather than a shared append, so head
// order stays the service order however the dials interleave.
func discover(ctx context.Context, caps *capabilities.DB, services []portService) []provider.Head {
	found := make([][]provider.Head, len(services))
	var wg sync.WaitGroup
	for i, svc := range services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !isOpen(svc.addr()) {
				return
			}
			heads, err := svc.probe(ctx, caps)
			if err != nil {
				return // service is up but probe failed; skip gracefully
			}
			found[i] = heads
		}()
	}
	wg.Wait()

	var heads []provider.Head
	for _, f := range found {
		heads = append(heads, f...)
	}
	return heads
}

// isOpen is a cheap liveness check before the real probe, so a machine with
// nothing listening does not pay the HTTP client's full timeout per service.
func isOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// hostPort extracts "host:port" from a base URL, supplying defaultPort when the
// URL carries none. The dial and the HTTP probe must target the same place;
// deriving one from the other is what keeps them in step.
func hostPort(base string, defaultPort int) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Sprintf("localhost:%d", defaultPort)
	}
	if u.Port() != "" {
		return u.Host
	}
	return net.JoinHostPort(u.Hostname(), fmt.Sprintf("%d", defaultPort))
}

// ── Ollama ────────────────────────────────────────────────────────────────────

// ollamaService is constructed with the base URL $OLLAMA_HOST resolves to.
// This used to hardcode localhost:11434 while the executor honoured the
// variable, so a user running Ollama on any other address had a working server
// discovery could not see: no tier-10 head, and a silent degrade to a paid
// one (#282).
type ollamaService struct{ base string }

func (s *ollamaService) addr() string { return hostPort(s.base, 11434) }

func (s *ollamaService) probe(ctx context.Context, caps *capabilities.DB) ([]provider.Head, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama probe: unexpected status %d", resp.StatusCode)
	}

	var payload struct {
		Models []struct {
			Name         string   `json:"name"`
			Capabilities []string `json:"capabilities"`
			// Ollama pulls unsigned weights from a public registry, so the
			// digest is the only handle on which weights are actually loaded.
			// Carried so internal/security can detect a swap the way it
			// already detects a replaced head binary.
			Digest  string `json:"digest"`
			Details struct {
				// The same model id at Q4_K_M and at Q8_0 differs in accuracy,
				// VRAM and tokens/sec. Routing them as one head hides exactly
				// the tradeoff the router exists to make (#762).
				QuantizationLevel string `json:"quantization_level"`
				ParameterSize     string `json:"parameter_size"`
				// The architectural maximum, not what the server allocates:
				// measured on 0.33.2, a 40960 model runs at the 4096 server
				// default. A ceiling to cap a declared window by (#764).
				ContextLength int `json:"context_length"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, err
	}

	heads := make([]provider.Head, 0, len(payload.Models))
	for _, m := range payload.Models {
		id := "ollama/" + m.Name
		meta := map[string]string{"model_source": caps.SourceLocal(id, m.Name)}
		if m.Digest != "" {
			meta["model_digest"] = m.Digest
		}
		// Absent on older servers, which send no details at all. Left unset
		// rather than defaulted: a fabricated quant would be read as measured.
		if q := strings.TrimSpace(m.Details.QuantizationLevel); q != "" {
			meta["model_quant"] = q
		}
		if p := strings.TrimSpace(m.Details.ParameterSize); p != "" {
			meta["model_params"] = p
		}
		if m.Details.ContextLength > 0 {
			meta["model_ctx_max"] = strconv.Itoa(m.Details.ContextLength)
		}
		if !completionCapable(m.Capabilities) {
			// Embedding-only models fail every dispatch (#532). Marked rather
			// than hidden: executor.Unroutable keeps them out of routing, and
			// surfaces can say why the model exists but is never routed.
			meta["embedding_only"] = "true"
		}
		heads = append(heads, provider.Head{
			ID:       id,
			Name:     m.Name + " (Ollama)",
			Provider: "local",
			Source:   "port",
			// The address it was found at, not a constant. The executor dials
			// this later, so a head discovered at one address and stamped with
			// another fails at the point of use.
			Endpoint:  s.base,
			CapScore:  caps.ScoreLocal(id, m.Name),
			LocalOnly: true,
			AuthReady: true,
			Meta:      meta,
		})
	}
	return heads, nil
}

// completionCapable reports whether an Ollama model can serve a text-completion
// request. An empty list means an older server or a model type that never
// populates the field, treated as capable, since we have no positive signal
// either way. A non-empty list lacking "completion" (e.g. embedding-only) is
// the one case we can rule out (#532).
func completionCapable(caps []string) bool {
	if len(caps) == 0 {
		return true
	}
	for _, c := range caps {
		if c == "completion" {
			return true
		}
	}
	return false
}

// ── LM Studio ─────────────────────────────────────────────────────────────────

// defaultLMStudioHost is LM Studio's default server address. Its port is
// configurable in the app and it publishes no variable of its own, so Hydra
// names one: without it a relocated server is simply undiscoverable, the #282
// shape, and no test could point discovery away from the real port either.
const defaultLMStudioHost = "http://localhost:1234"

// LMStudioHostEnv is Hydra's own variable, since LM Studio publishes none.
const LMStudioHostEnv = "HYDRA_LMSTUDIO_HOST"

type lmStudioService struct{ base string }

func newLMStudioService() *lmStudioService {
	return &lmStudioService{base: provider.HostFromEnv(LMStudioHostEnv, defaultLMStudioHost)}
}

func (s *lmStudioService) addr() string { return hostPort(s.base, 1234) }

func (s *lmStudioService) probe(ctx context.Context, caps *capabilities.DB) ([]provider.Head, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lmstudio probe: unexpected status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, err
	}

	heads := make([]provider.Head, 0, len(payload.Data))
	for _, m := range payload.Data {
		id := "lmstudio/" + m.ID
		heads = append(heads, provider.Head{
			ID:        id,
			Name:      m.ID + " (LM Studio)",
			Provider:  "local",
			Source:    "port",
			Endpoint:  s.base,
			CapScore:  caps.ScoreLocal(id, m.ID),
			LocalOnly: true,
			AuthReady: true,
			Meta:      map[string]string{"model_source": caps.SourceLocal(id, m.ID)},
		})
	}
	return heads, nil
}
