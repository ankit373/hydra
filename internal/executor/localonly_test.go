// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

var localHead = provider.Head{ID: "test-local", Provider: "test", LocalOnly: true}

// gatedGet sends a GET through the proxy gateIfLocalOnly put in env. Every
// target here is refused before a dial, so no network is needed.
func gatedGet(t *testing.T, env []string, target string) int {
	t.Helper()
	var proxy string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "HTTP_PROXY="); ok {
			proxy = v
		}
	}
	u, err := url.Parse(proxy)
	if err != nil || proxy == "" {
		t.Fatalf("no HTTP_PROXY in env: %v", env)
	}
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	resp, err := c.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestGateIfLocalOnly_PrivateAndMetadataRefusedByDefault(t *testing.T) {
	testutil.NewSandbox(t)
	env, closeGate, err := gateIfLocalOnly(context.Background(), localHead, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	for _, target := range []string{"http://10.0.0.1/", "http://192.168.1.1/", "http://169.254.169.254/latest/meta-data/"} {
		if got := gatedGet(t, env, target); got != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", target, got)
		}
	}
}

func TestGateIfLocalOnly_ConfigCannotOpenMetadata(t *testing.T) {
	testutil.NewSandbox(t)
	body := "[egress]\nlocal_hosts = [\"169.254.0.0/16\"]\n"
	if err := os.WriteFile(config.Path(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env, closeGate, err := gateIfLocalOnly(context.Background(), localHead, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	if got := gatedGet(t, env, "http://169.254.169.254/latest/meta-data/"); got != http.StatusForbidden {
		t.Errorf("metadata through a covering range = %d, want 403", got)
	}
}

func TestGateIfLocalOnly_BadLocalHostIsAnError(t *testing.T) {
	testutil.NewSandbox(t)
	body := "[egress]\nlocal_hosts = [\"gpu-box.lan\"]\n"
	if err := os.WriteFile(config.Path(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gateIfLocalOnly(context.Background(), localHead, nil); err == nil {
		t.Fatal("a name in local_hosts started the gate, want an error")
	}
}
