// SPDX-License-Identifier: MIT

package provider

import "strings"

// Family is the vendor behind a head: a LiteLLM head's upstream, else the vendor
// prefix of a "vendor/model" id, else the provider. Every model behind one local server reads as one family.
func Family(h Head) string {
	if up := h.Meta["litellm_upstream"]; up != "" {
		return up
	}
	if vendor, _, ok := strings.Cut(h.Meta["model"], "/"); ok && vendor != "" {
		return vendor
	}
	return h.Provider
}

// Model is the model behind a head, spelled the same through any provider, or ""
// when the head does not say. A LiteLLM alias alone is whatever its operator typed.
func Model(h Head) string {
	m := h.Meta["model"]
	if h.Meta["litellm_upstream"] != "" {
		m = h.Meta["litellm_upstream_model"]
	}
	return strings.ToLower(m[strings.LastIndex(m, "/")+1:])
}
