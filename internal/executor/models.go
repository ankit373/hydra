// SPDX-License-Identifier: MIT

package executor

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
)

// modelSpec is the model a keyed provider's head uses when nothing names one.
type modelSpec struct {
	fallback string
	envs     []string // settings that change it, first one wins
	// effort is the reasoning_effort sent with fallback, "" for the model's default.
	effort string
}

// modelSpecs was checked against each provider's own docs on 2026-12-31. ci/registry-drift.yaml
// names every fallback too, so the weekly check opens an issue when one is withdrawn.
var modelSpecs = map[string]modelSpec{
	// Sonnet 4's price. Sonnet 5 and later refuse temperature and a forced tool,
	// and always think, which the 1024-token default leaves no room for.
	"anthropic": {fallback: "claude-sonnet-4-6", envs: []string{"ANTHROPIC_MODEL", "HYDRA_MODEL_ANTHROPIC"}},
	// OpenAI's replacement for gpt-4o. Chat Completions takes tools and temperature
	// from it only with reasoning off, which is how gpt-4o answered.
	"openai": {fallback: "gpt-6-luna", envs: []string{"OPENAI_MODEL", "HYDRA_MODEL_OPENAI"}, effort: "none"},
	// OpenRouter spells Claude point releases with a dot, Anthropic with a dash (#755).
	"openrouter": {fallback: "anthropic/claude-sonnet-4.6", envs: []string{"OPENROUTER_MODEL", "HYDRA_MODEL_OPENROUTER"}},
	// Google already routes gemini-2.5-flash here, at the same price.
	"google": {fallback: "gemini-3.5-flash-lite", envs: []string{"GEMINI_MODEL", "GOOGLE_MODEL", "HYDRA_MODEL_GOOGLE"}},
	// xAI already routes grok-3 here, with reasoning off.
	"xai": {fallback: "grok-4.3", envs: []string{"XAI_MODEL", "HYDRA_MODEL_XAI"}, effort: "none"},
	// Groq's replacement for llama-3.3-70b-versatile.
	"groq": {fallback: "openai/gpt-oss-120b", envs: []string{"GROQ_MODEL", "HYDRA_MODEL_GROQ"}},
	// Neither host serves Llama 3.3 70B by the token any more.
	"together":  {fallback: "zai-org/GLM-5.3-Flash", envs: []string{"TOGETHER_MODEL", "HYDRA_MODEL_TOGETHER"}},
	"fireworks": {fallback: "accounts/fireworks/models/glm-5p3-flash", envs: []string{"FIREWORKS_MODEL", "HYDRA_MODEL_FIREWORKS"}},
	"mistral":   {fallback: "mistral-large-latest", envs: []string{"MISTRAL_MODEL", "HYDRA_MODEL_MISTRAL"}},
	// DeepSeek dropped the deepseek-chat name on 2026-07-24.
	"deepseek": {fallback: "deepseek-flash", envs: []string{"DEEPSEEK_MODEL", "HYDRA_MODEL_DEEPSEEK"}},
	// Without its bedrockGeo prefix.
	"bedrock":    {fallback: "anthropic.claude-sonnet-4-6", envs: []string{"BEDROCK_MODEL_ID", "AWS_BEDROCK_MODEL_ID", "HYDRA_MODEL_BEDROCK"}},
	"perplexity": {fallback: "sonar-pro", envs: []string{"PERPLEXITY_MODEL", "HYDRA_MODEL_PERPLEXITY"}},
	"cohere":     {fallback: "command-a-plus-05-2026", envs: []string{"COHERE_MODEL", "HYDRA_MODEL_COHERE"}},
	"replicate":  {envs: []string{"REPLICATE_MODEL", "HYDRA_MODEL_REPLICATE"}},
}

// FallbackModels is every provider's fallback, for ci/registrydrift.
func FallbackModels() map[string]string {
	out := map[string]string{}
	for id, spec := range modelSpecs {
		if spec.fallback != "" {
			out[id] = spec.fallback
		}
	}
	return out
}

// reasoningEffort is what h asks for by name, else what the fallback needs.
func reasoningEffort(h provider.Head, model string) string {
	if e := h.Meta["reasoning_effort"]; e != "" {
		return e
	}
	if spec := modelSpecs[h.Provider]; h.Endpoint == "" && model == spec.fallback {
		return spec.effort
	}
	return ""
}

// bedrockGeo is the inference profile prefix that keeps a request in the Region's own
// geography, "" when there is none. Sonnet 4.6 has no on-demand id of its own in most
// Regions, and the global profile may run a request anywhere, so that is the user's choice.
func bedrockGeo(region string) string {
	switch region {
	case "ap-southeast-2", "ap-southeast-4", "ap-southeast-6":
		return "au."
	case "ap-northeast-1", "ap-northeast-3":
		return "jp."
	}
	switch {
	case strings.HasPrefix(region, "us-gov-"):
		return ""
	case strings.HasPrefix(region, "us-"):
		return "us."
	case strings.HasPrefix(region, "eu-"):
		return "eu."
	}
	return ""
}

// goneModel is how providers say a model does not exist or was withdrawn.
var goneModel = regexp.MustCompile(`(?is)(model.{0,120}(not[ _]found|not exist|decommission|end of its life|` +
	`identifier is invalid|on-demand throughput|marked by provider as legacy)|no such model|invalid model|not_found_error.{0,40}model)`)

// nameModelSetting adds the setting that picks the model to an answer that says
// the model is gone, so the fix is in the error (#2413).
func nameModelSetting(err error, h provider.Head) error {
	var se *StatusError
	if !errors.As(err, &se) || h.Endpoint != "" {
		return err
	}
	switch se.Code {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
	default:
		return err
	}
	if !goneModel.MatchString(se.Body) {
		return err
	}
	if h.Provider == "openrouter" && h.Meta["model"] != "" {
		se.Hint = fmt.Sprintf("%s is not served, change [openrouter] models in %s", h.Meta["model"], config.Path())
	} else if envs := modelSpecs[h.Provider].envs; len(envs) > 0 {
		se.Hint = fmt.Sprintf("%s is not served, set %s to one that is", modelFor(h), envs[0])
	}
	return err
}
