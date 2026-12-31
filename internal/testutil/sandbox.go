// SPDX-License-Identifier: MIT

package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// APIKeyVars is every environment variable the env provider treats as evidence
// of a usable head (internal/provider/env's knownKeys table). A test that does
// not clear these discovers whatever the developer happens to have exported,
// so the same test passes on a laptop with no keys and fails on one with them,
// or worse, quietly routes a test dispatch to a real paid provider.
//
// Kept in sync with knownKeys by TestAPIKeyVars_CoversEnvProvider.
var APIKeyVars = []string{
	"ANTHROPIC_API_KEY",
	"AWS_ACCESS_KEY_ID",
	"AWS_SECRET_ACCESS_KEY",
	"AZURE_OPENAI_API_KEY",
	"AZURE_OPENAI_ENDPOINT",
	"COHERE_API_KEY",
	"DEEPSEEK_API_KEY",
	"FIREWORKS_API_KEY",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"GROQ_API_KEY",
	"MISTRAL_API_KEY",
	"OPENAI_API_KEY",
	"OPENROUTER_API_KEY",
	"PERPLEXITY_API_KEY",
	"REPLICATE_API_TOKEN",
	"TOGETHER_API_KEY",
	"XAI_API_KEY",
}

// ModelPinVars is every environment variable that names *which model* a
// provider should use, or how to reach it (executor.defaultModelFor's table,
// plus Azure's endpoint/deployment/version and the AWS region).
//
// These are not credentials, so APIKeyVars did not cover them, and a
// developer with ANTHROPIC_MODEL exported for day-to-day use had every test
// that touches model resolution silently read their shell instead of the
// default under test. The failure mode is the one the sandbox exists to
// prevent: a test that passes on one machine and not another, for a reason
// nothing in the test names.
//
// Kept in sync with defaultModelFor by TestModelPinVars_CoversDefaultModelFor.
var ModelPinVars = []string{
	"ANTHROPIC_MODEL",
	"AWS_BEDROCK_MODEL_ID",
	"AWS_DEFAULT_REGION",
	"AWS_REGION",
	"AWS_SESSION_TOKEN",
	"AZURE_OPENAI_API_VERSION",
	"AZURE_OPENAI_DEPLOYMENT",
	"BEDROCK_MODEL_ID",
	"COHERE_MODEL",
	"DEEPSEEK_MODEL",
	"FIREWORKS_MODEL",
	"GEMINI_MODEL",
	"GOOGLE_MODEL",
	"GROQ_MODEL",
	"HYDRA_MODEL_ANTHROPIC",
	"HYDRA_MODEL_BEDROCK",
	"HYDRA_MODEL_COHERE",
	"HYDRA_MODEL_DEEPSEEK",
	"HYDRA_MODEL_FIREWORKS",
	"HYDRA_MODEL_GOOGLE",
	"HYDRA_MODEL_GROQ",
	"HYDRA_MODEL_MISTRAL",
	"HYDRA_MODEL_OPENAI",
	"HYDRA_MODEL_OPENROUTER",
	"HYDRA_MODEL_PERPLEXITY",
	"HYDRA_MODEL_REPLICATE",
	"HYDRA_MODEL_TOGETHER",
	"HYDRA_MODEL_XAI",
	"MISTRAL_MODEL",
	"OPENAI_MODEL",
	"OPENROUTER_MODEL",
	"PERPLEXITY_MODEL",
	"REPLICATE_MODEL",
	"TOGETHER_MODEL",
	"XAI_MODEL",
}

// tuningVars are Hydra's own knobs. A developer with HYDRA_HOME exported for
// day-to-day use would otherwise have every test read their real registry.
var tuningVars = []string{
	"HYDRA_HOME",
	"HYDRA_MAX_OUTPUT_BYTES",
	"HYDRA_NO_UPDATE_CHECK",
	"HYDRA_PRICING_TTL_HOURS",
	"HYDRA_TOKEN_SIDECAR",
	"HYDRA_WORKSPACE",
	"AGY_TIMEOUT",
	// Every variable naming where a locally discovered service listens. Each
	// is pointed at a dead address below rather than cleared, see the note
	// there: clearing falls back to the built-in default, which is exactly
	// where a developer's real server is.
	"OLLAMA_HOST",
	"LITELLM_PROXY_URL",
	"LLAMA_ARG_HOST",
	"LLAMA_ARG_PORT",
	"HYDRA_LMSTUDIO_HOST",
	"HYDRA_SGLANG_HOST",
	"HYDRA_VLLM_HOST",
}

// decisionVars are a decision API's key and model. Kept apart from APIKeyVars,
// which mirrors the chat heads' env provider exactly.
var decisionVars = []string{
	"TYPESAFE_API_KEY",
	"TYPESAFE_DEFAULT_MODEL",
}

// DeadAddressVars are the subset whose value is an address to dial, each
// pointed at a closed port. ci/benchdiff's sandbox reads the same table.
var DeadAddressVars = map[string]string{
	"OLLAMA_HOST":       "127.0.0.1:1",
	"LITELLM_PROXY_URL": "http://127.0.0.1:1",
	"LLAMA_ARG_HOST":    "127.0.0.1",
	"LLAMA_ARG_PORT":    "1",
	// LM Studio publishes no variable of its own, so this is Hydra's, added
	// because it was the one service a sandbox could not point away from the
	// developer's machine (#988).
	"HYDRA_LMSTUDIO_HOST": "http://127.0.0.1:1",
	"HYDRA_SGLANG_HOST":   "http://127.0.0.1:1",
	"HYDRA_VLLM_HOST":     "http://127.0.0.1:1",
}

// Blocking outbound HTTP has to happen at package load, not per test.
//
// net/http resolves the proxy environment exactly once per process
// (transport.go's envProxyOnce). Setting HTTP_PROXY inside NewSandbox is
// therefore a no-op for the rest of the run if anything resolved it first,
// which is how a `hyctl pricing refresh` contract test reached OpenRouter for
// real and reported "Cached pricing for 333 models". The block was documented
// as a backstop against accidental egress and in that binary was not one at
// all.
//
// This init runs before TestMain and before any test, so the one resolution
// sees the dead proxy. Requests to localhost and loopback are never proxied by
// Go regardless of NO_PROXY, so httptest servers still work, which is what
// makes this safe to apply to the whole binary rather than per test.
//
// It is still a backstop, not a boundary: a transport built with Proxy: nil
// bypasses it. A test that must not reach the network should inject a client.
func init() {
	for k, v := range map[string]string{
		"HTTP_PROXY":  "127.0.0.1:1",
		"HTTPS_PROXY": "127.0.0.1:1",
		"NO_PROXY":    "",
	} {
		if err := os.Setenv(k, v); err != nil {
			panic("testutil: could not block outbound HTTP: " + err.Error())
		}
	}
}

// Sandbox is a hermetic environment for one test: a private home directory, a
// private $HYDRA_HOME, an empty $PATH, and no provider credentials.
//
// The point is that a contributor with no Ollama, no API keys and no agy on
// their machine gets byte-identical results to CI, and to a maintainer whose
// laptop has all three. Discovery is the layer where that matters most, it
// exists to report what is installed, so it is the layer most likely to report
// the *developer's* machine instead of the test's fixture.
//
// It is also what makes a test cross-platform for free: nothing here reads a
// path, a binary or a variable that differs between Linux, macOS and Windows.
type Sandbox struct {
	// Home is the fake user home. Both $HOME and %USERPROFILE% point here, so
	// os.UserHomeDir resolves to it on every OS.
	Home string
	// HydraHome is $HYDRA_HOME: where an on-disk registry/ override and the
	// logs are read from. config.ScriptHome() resolves to this.
	HydraHome string
	// BinDir is the only directory on $PATH. Empty until FakeBinary is called,
	// so exec.LookPath finds nothing by default.
	BinDir string

	// hostPath is $PATH as it was before scrubbing, so AllowHostBinary can
	// still find a real tool after the sandbox has hidden everything.
	hostPath string
}

// NewSandbox installs a hermetic environment for the duration of t. Every
// variable is restored by t.Setenv's own cleanup, so nothing leaks between
// tests even when they run in the same process.
func NewSandbox(t *testing.T) *Sandbox {
	t.Helper()

	root := t.TempDir()
	s := &Sandbox{
		hostPath:  os.Getenv("PATH"),
		Home:      filepath.Join(root, "home"),
		HydraHome: filepath.Join(root, "hydra"),
		BinDir:    filepath.Join(root, "bin"),
	}
	for _, d := range []string{s.Home, s.HydraHome, s.BinDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// os.UserHomeDir reads $HOME on unix and %USERPROFILE% on Windows. Set both
	// rather than branching, so the sandbox has one behaviour everywhere.
	t.Setenv("HOME", s.Home)
	t.Setenv("USERPROFILE", s.Home)
	t.Setenv("HYDRA_HOME", s.HydraHome)
	// keystore.BackendEnv: stored keys go to a file under HydraHome, never the
	// developer's real Keychain.
	t.Setenv("HYDRA_KEYSTORE", "file")

	// An empty PATH would make exec.LookPath fail for a different reason on
	// each OS; one empty directory makes "not found" mean exactly that.
	t.Setenv("PATH", s.BinDir)

	for _, v := range APIKeyVars {
		t.Setenv(v, "")
	}
	for _, v := range ModelPinVars {
		t.Setenv(v, "")
	}
	for _, v := range decisionVars {
		t.Setenv(v, "")
	}
	for _, v := range tuningVars {
		switch v {
		case "HYDRA_HOME":
			continue // set above
		}
		// Clearing to "" falls back to the built-in default, which is
		// indistinguishable from "no override" but not from "no server". A
		// machine that actually runs one there gets a genuine local head CI
		// never sees: not hypothetical, it broke TestCLI_Dispatch_
		// LocalOnlyRefusesWhenNothingIsLocal on a real laptop with Ollama
		// (#539) and again with a llama.cpp server on 8080 (#913). Point at a
		// dead address, the same convention as the package init()'s proxy
		// blackhole below, so port discovery fails deterministically
		// everywhere.
		if dead, ok := DeadAddressVars[v]; ok {
			t.Setenv(v, dead)
			continue
		}
		t.Setenv(v, "")
	}

	// Re-asserted here so a test that sets its own proxy vars has them restored
	// afterwards. The block that actually takes effect is the package init
	// above, by the time this runs, net/http has usually already resolved the
	// proxy environment for good.
	t.Setenv("HTTP_PROXY", "127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	return s
}

// FakeBinary puts an executable named name on the sandbox's $PATH, so a
// discovery test can assert "this CLI agent is installed" without installing
// one. The script exits 0 and echoes nothing; pass a body to make it behave.
//
// On Windows the file needs a .bat extension for exec.LookPath to consider it
// executable, which is exactly the sort of difference a discovery contract
// should be exercising rather than skipping.
func (s *Sandbox) FakeBinary(t *testing.T, name string, body ...string) string {
	t.Helper()

	script, path := "#!/bin/sh\nexit 0\n", filepath.Join(s.BinDir, name)
	if runtime.GOOS == "windows" {
		script, path = "@echo off\r\nexit /b 0\r\n", filepath.Join(s.BinDir, name+".bat")
	}
	if len(body) > 0 {
		script = body[0]
	}
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// SetKey re-introduces one provider credential that NewSandbox cleared, for a
// test that needs exactly one head to be discoverable.
func (s *Sandbox) SetKey(t *testing.T, envVar, value string) {
	t.Helper()
	t.Setenv(envVar, value)
}

// AllowHostBinary admits one real host tool into the sandbox by linking it onto
// the sandbox's $PATH.
//
// The alternative is t.Skip, and a skipped test is how a suite quietly stops
// covering the thing it was written for: internal/review's git paths, the ones
// that delete files, skipped on every machine because the sandbox had hidden
// git. Naming the dependency keeps the test running and keeps the sandbox
// hermetic in every other respect.
//
// Returns false if the tool genuinely is not installed, which is the only case
// a caller may legitimately skip on.
func (s *Sandbox) AllowHostBinary(t *testing.T, name string) bool {
	t.Helper()

	// LookPath against the pre-scrub PATH, since the sandbox has hidden it.
	saved := os.Getenv("PATH")
	if err := os.Setenv("PATH", s.hostPath); err != nil {
		t.Fatal(err)
	}
	real, lookErr := exec.LookPath(name)
	if err := os.Setenv("PATH", saved); err != nil {
		t.Fatal(err)
	}
	if lookErr != nil {
		return false
	}

	// Put the tool's own directory on PATH rather than linking the binary into
	// the sandbox. An executable frequently resolves siblings relative to its
	// own location, and a symlink breaks that: on Windows, linking git.exe out
	// of its install tree made every invocation fail with 0xc0000135
	// (STATUS_DLL_NOT_FOUND).
	//
	// This exposes one directory rather than one file, so it is a slightly
	// wider hole than the name suggests, but the alternative is a test that
	// cannot run at all, and the sandbox's other guarantees (home, HYDRA_HOME,
	// credentials) are untouched.
	t.Setenv("PATH", filepath.Dir(real)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return true
}

// EchoScript returns a script body for FakeBinary that prints reply verbatim on
// stdout, on whichever platform the test is running.
//
// It exists because the obvious Windows form is wrong in a way that only shows
// up for the payloads these tests actually use. `echo <<<HYDRA_FILE_START>>>`
// in a .bat is not an echo of that text: `<` and `>` are cmd.exe's redirection
// operators, so the interpreter fails with "<< was unexpected at this time"
// and the fake head exits 255. Every marker-based edit test therefore passed on
// Unix and failed on Windows for a reason that had nothing to do with the code
// under test.
//
// On Unix the reply goes through a quoted heredoc, which needs no escaping at
// all. /bin/cat is named by absolute path because NewSandbox empties $PATH.
func EchoScript(reply string) string {
	if runtime.GOOS != "windows" {
		return "#!/bin/sh\n/bin/cat <<'HYDRA_TESTUTIL_EOF'\n" + reply + "\nHYDRA_TESTUTIL_EOF\n"
	}

	var b strings.Builder
	b.WriteString("@echo off\r\n")
	for _, line := range strings.Split(reply, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			b.WriteString("echo.\r\n")
			continue
		}
		b.WriteString("echo " + escapeBatch(line) + "\r\n")
	}
	return b.String()
}

// escapeBatch quotes the characters cmd.exe interprets before echo sees them.
// Inside double quotes cmd prints a caret literally, so only % is escaped there.
func escapeBatch(s string) string {
	var b strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
		case r == '%':
			b.WriteRune('%')
		case !quoted && strings.ContainsRune("^<>&|", r):
			b.WriteRune('^')
		}
		b.WriteRune(r)
	}
	return b.String()
}
