// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/ankit373/hydra/internal/acp/acptest"
	"github.com/ankit373/hydra/internal/provider"
	acpprov "github.com/ankit373/hydra/internal/provider/acp"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestMain(m *testing.M) {
	acptest.Main()
	os.Exit(m.Run())
}

func acpHead(t *testing.T, mode string) provider.Head {
	cmd, args := acptest.Command(t, mode)
	raw, _ := json.Marshal(args)
	return provider.Head{ID: "fake-agent", Source: "acp", Provider: "acp", Executable: cmd,
		Meta: map[string]string{acpprov.MetaArgs: string(raw)}}
}

func TestFor_ACPSource(t *testing.T) {
	h := provider.Head{ID: "a", Source: "acp", Executable: "/bin/agent"}
	if _, ok := For(h).(*ACPExecutor); !ok {
		t.Errorf("For(acp head) = %T, want *ACPExecutor", For(h))
	}
	if r := Unroutable(h); r != "" {
		t.Errorf("Unroutable = %q, want routable", r)
	}
}

func TestACPExecutor_ReturnsFinalText(t *testing.T) {
	testutil.NewSandbox(t)
	resp, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Basic), Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	// The fake's permission request is refused: nothing answers it yet (#1905).
	if resp.Output != "hello world [selected:no]" {
		t.Errorf("Output = %q", resp.Output)
	}
	if resp.FinishReason != "end_turn" || !resp.TokensEstimated || resp.OutputTokens == 0 || resp.Model != "fake-agent" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestACPExecutor_ProtocolErrorFails(t *testing.T) {
	testutil.NewSandbox(t)
	_, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Malformed), Prompt: "p"})
	var ce *CLIError
	if err == nil || !errors.As(err, &ce) {
		t.Errorf("err = %v, want a CLIError", err)
	}
}
