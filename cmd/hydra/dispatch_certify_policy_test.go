// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
)

const certifyPolicy = `version: "1.0"
rules:
  - name: certify_ticket_labels
    when:
      task_type: classification
    apply:
      certify_alpha: 0.05
`

// certifyRoutes is every route event's certify alpha and source, oldest run first.
func certifyRoutes(t *testing.T) []runlog.Route {
	t.Helper()
	runs, err := runlog.Runs()
	if err != nil {
		t.Fatal(err)
	}
	var out []runlog.Route
	for _, id := range runs {
		events, err := runlog.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Kind == runlog.KindRoute && e.Route.CertifyAlpha > 0 {
				out = append(out, *e.Route)
			}
		}
	}
	return out
}

func TestDispatch_PolicyCertifiesMatchingKind(t *testing.T) {
	s, _ := dispatchable(t, "billing")
	seedLabels(t, 60, "--kind", "classification")
	reg := filepath.Join(s.HydraHome, "registry", "policy.yaml")
	if err := os.WriteFile(reg, []byte(certifyPolicy), 0o600); err != nil {
		t.Fatal(err)
	}

	out, cobraOut, err := runTTY(t, labelArgs(t, "--kind", "classification", "--certify-candidates", "1")...)
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	// Same numbers as TestDispatch_CertifyAcceptsWithCalibratedChecks, with no --certify.
	if !strings.Contains(out, "certified (under independence) at alpha 0.05: product 20.5 >= bar 20") {
		t.Fatalf("the policy did not certify its kind:\n%s", out)
	}
	if r := certifyRoutes(t); len(r) != 1 || r[0].CertifyAlpha != 0.05 || r[0].CertifyFrom != "policy.yaml certify_alpha" {
		t.Fatalf("route = %+v, want one at 0.05 set by the policy", r)
	}

	for _, extra := range [][]string{
		{"--kind", "summary"},                          // another kind is untouched
		{"--kind", "classification", "--certify", "0"}, // an explicit flag wins
	} {
		out, cobraOut, err := runTTY(t, labelArgs(t, extra...)...)
		if err != nil {
			t.Fatalf("%v: dispatch failed: %v (%s)", extra, err, cobraOut)
		}
		if strings.Contains(out, "certified") || strings.Contains(out, "not verified") {
			t.Errorf("%v: want no certified outcome:\n%s", extra, out)
		}
	}
	if r := certifyRoutes(t); len(r) != 1 {
		t.Fatalf("want still one certified route, got %+v", r)
	}
}
