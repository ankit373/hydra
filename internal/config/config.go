// SPDX-License-Identifier: MIT

// Package config defines Hydra's runtime configuration: Cortex, Heads, policies, skills.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// Policy is a named routing rule applied before dispatch.
type Policy struct {
	Action string `toml:"action"` // "local-only", "redact", "budget-cap", etc.
}

// Egress governs what may leave the machine once content classifies secret.
type Egress struct {
	// Strict refuses a secret payload when no local head is routable, rather
	// than sending it to one that reaches the network. Absent means on: a
	// config file written before the gate existed must not read as an opt-out.
	Strict *bool `toml:"strict,omitempty"`
	// LocalHosts are the addresses or CIDR ranges, beyond loopback, that a
	// local-only head may reach, e.g. a model server on another LAN machine.
	// Names are not accepted: the gate never resolves one.
	LocalHosts []string `toml:"local_hosts,omitempty"`
}

// OpenRouter admits individual models from OpenRouter's catalogue as routable
// heads. Hydra already prices and scores hundreds of them, but enumerating
// them all would bury `hyctl probe` and `hyctl status`, so admission is the
// user's explicit choice (#752).
type OpenRouter struct {
	// Models is the allowlist of catalogue ids, e.g. "anthropic/claude-sonnet-4-5".
	// Empty means the single key-derived head every install has had, so naming
	// nothing changes nothing.
	Models []string `toml:"models,omitempty"`
}

// Normalized drops blanks and case-insensitive duplicates, keeping the user's
// spelling: the string is what gets sent as the API's model id, and lowercasing
// it would be inventing a normalization the API never promised.
func (o OpenRouter) Normalized() []string {
	seen := make(map[string]bool, len(o.Models))
	out := make([]string, 0, len(o.Models))
	for _, m := range o.Models {
		m = strings.TrimSpace(m)
		key := strings.ToLower(m)
		if m == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	return out
}

// ACPAgent is one [[acp]] entry: an agent that speaks the Agent Client
// Protocol over stdio, run as `command args...`. Which agents speak it, and
// behind which flag, changes often, so the list is the user's (#1904).
type ACPAgent struct {
	ID       string   `toml:"id"`
	Command  string   `toml:"command"`
	Args     []string `toml:"args,omitempty"`
	Provider string   `toml:"provider,omitempty"` // whose credential the agent may see; "" is none
}

// ACPAgents is the configured [[acp]] list, or nothing when the config is
// missing or unreadable, the same reading OpenRouterModels gives.
func ACPAgents() []ACPAgent {
	cfg, err := Load()
	if err != nil {
		return nil
	}
	return cfg.ACP
}

// Config is the root Hydra configuration.
type Config struct {
	// A `[[tiers]]` block written by an older `hyctl init` is ignored rather
	// than rejected: toml leaves unknown keys undecoded. Tier names resolve
	// through registry/routing.yaml now, so a per-install head list cannot
	// disagree with the enum that shares its name (#782).
	Cortex   string            `toml:"cortex"` // Head ID acting as the brain
	Skills   []string          `toml:"skills"` // enabled skill IDs
	Policies map[string]Policy `toml:"policies,omitempty"`
	Egress   Egress            `toml:"egress,omitempty"`

	// ExploreRate is the probability a dispatch tries a head other than the
	// top-ranked one, so the logs carry the counterfactual evidence off-policy
	// evaluation needs. 0 (the default) is pure argmax and changes nothing.
	ExploreRate float64 `toml:"explore_rate,omitempty"`
	// ExploreSeed makes exploration draws repeatable across sequential
	// requests; 0 (the default) is the unseeded source.
	ExploreSeed uint64 `toml:"explore_seed,omitempty"`

	// CapturePayloads opts into storing prompt and response text. Off by
	// default and deliberately not inferable from anything else: payloads are
	// verbatim source and prompts, the only trace class with real privacy risk,
	// so capture is a decision someone makes rather than a default they inherit.
	CapturePayloads bool `toml:"capture_payloads,omitempty"`

	// PayloadKeepRate is the probability a payload is admitted when capture is
	// on. A byte budget is what bounds the store now, so the default keeps
	// everything; the rate is still recorded on every blob so a deliberately
	// sampled store stays correctable to the population. 0 means the default.
	PayloadKeepRate float64 `toml:"payload_keep_rate,omitempty"`

	// PayloadBudgetMB bounds the payload store on disk. Past it the oldest
	// packs are dropped, so the store forgets rather than refuses. 0 means the
	// built-in default.
	PayloadBudgetMB int `toml:"payload_budget_mb,omitempty"`

	// CaptureEmbeddings opts into storing a vector per dispatch. Off by
	// default and argued separately from CapturePayloads: an embedding is not
	// plaintext, but inversion attacks recover approximate text from one, so it
	// is a decision someone makes rather than a default they inherit.
	CaptureEmbeddings bool `toml:"capture_embeddings,omitempty"`

	// EmbedModel names the embedding model to use. Normally discovery finds it,
	// but an older Ollama reports no capabilities at all, so its embedding
	// models are indistinguishable from chat ones and naming one is the only
	// honest way through.
	EmbedModel string `toml:"embed_model,omitempty"`

	// EmbedBudgetMB bounds the vector store on disk. Past it the oldest vectors
	// are dropped, so the store forgets rather than refuses. 0 means the
	// built-in default.
	EmbedBudgetMB int `toml:"embed_budget_mb,omitempty"`

	// CacheAnswers opts into answering a dispatch from a previous one. Off by
	// default, and the most consequential of these switches: the others store
	// what happened, this one changes what comes back. A near match returns a
	// confident answer to a question nobody asked, so it is a decision someone
	// makes rather than a default they inherit.
	CacheAnswers bool `toml:"cache_answers,omitempty"`

	// CacheThreshold is the cosine a near match must reach, and
	// CacheThresholds raises or lowers it for one routing enum. Anything
	// outside (0,1] is ignored rather than clamped: a threshold of 0 would
	// serve every prompt from the nearest stored one.
	CacheThreshold  float64            `toml:"cache_threshold,omitempty"`
	CacheThresholds map[string]float64 `toml:"cache_thresholds,omitempty"`

	// CacheBudgetMB bounds the answer store on disk. Past it the oldest
	// answers are dropped, so the cache forgets rather than refuses.
	CacheBudgetMB int `toml:"cache_budget_mb,omitempty"`

	OpenRouter OpenRouter `toml:"openrouter,omitempty"`
	ACP        []ACPAgent `toml:"acp,omitempty"`
	Serve      Serve      `toml:"serve,omitempty"`
	Idle       Idle       `toml:"idle,omitempty"`
	Timeouts   Timeouts   `toml:"timeouts,omitempty"`
}

// Timeouts bounds how long a model reached over HTTP may stay silent. 0 takes the
// built-in default and a negative value lifts the limit.
type Timeouts struct {
	// ConnectSeconds covers reaching the server; the default is 10.
	ConnectSeconds int `toml:"connect_seconds,omitempty"`
	// FirstTokenSeconds covers the wait for the answer to start, or for all of one
	// that is not streamed. The default is 600, and 1800 for a local model.
	FirstTokenSeconds int `toml:"first_token_seconds,omitempty"`
	// StreamSilenceSeconds covers a gap inside a stream; the default is 300.
	StreamSilenceSeconds int `toml:"stream_silence_seconds,omitempty"`
}

// Idle configures compaction while a conversation is idle. Off by default; it
// only ever runs on a local model, and a pack is only staged once it passes its checks.
type Idle struct {
	Enabled bool `toml:"enabled,omitempty"`
	// MaxJobMinutes and MaxNightMinutes cap one job and one day's total; 0 takes 10 and 120.
	MaxJobMinutes   int `toml:"max_job_minutes,omitempty"`
	MaxNightMinutes int `toml:"max_night_minutes,omitempty"`
	// MinAgree is the share of probe questions that must agree; 0 takes 0.8.
	MinAgree float64 `toml:"min_agree,omitempty"`
	// Swap is when `hyctl serve` sends a staged pack in place of the turns it
	// covers: "off", "cold_only" (the default, only when the provider cache has
	// expired) or "auto" (also while warm, when the cache rates say it pays).
	Swap string `toml:"swap,omitempty"`
}

// Serve configures `hyctl serve`.
type Serve struct {
	// Heads is the allowlist the server routes among; empty means every discovered head.
	// `--heads` replaces it for one run.
	Heads []string `toml:"heads,omitempty"`

	// Verifiers gate escalation: an answer for a class that fails its check is
	// asked of the next head. A class with none is answered once, as before.
	Verifiers []ServeVerifier `toml:"verifiers,omitempty"`
}

// ServeVerifier attaches one check to one task class. Exactly one of Labels and
// Pattern is set; cmd/hydra validates it at startup, where the oracle is built.
type ServeVerifier struct {
	Class   string `toml:"class"`
	Kind    string `toml:"kind"`
	ID      string `toml:"id"`
	Labels  string `toml:"labels,omitempty"` // a file beside config.toml unless absolute, one label per line
	Pattern string `toml:"pattern,omitempty"`
}

// OpenRouterModels is the configured allowlist, or nothing.
//
// A missing or unparseable config yields an empty list rather than an error:
// discovery runs on machines that have never written one, and failing to
// discover anything at all over it would be far worse than routing as before.
func OpenRouterModels() []string {
	cfg, err := Load()
	if err != nil {
		return nil
	}
	return cfg.OpenRouter.Normalized()
}

// StrictEgress reports whether a secret payload is refused when no local head
// is routable. A nil Config, or one with no [egress] section, is strict: the
// safe reading of "not configured" is the one that does not leak.
func (c *Config) StrictEgress() bool {
	if c == nil || c.Egress.Strict == nil {
		return true
	}
	return *c.Egress.Strict
}

// Dir returns the Hydra state directory: $HYDRA_HOME if set, else ~/.hydra.
// Every subsystem that persists Hydra state (cost, trust, ledger, security,
// run logs, config.toml) must resolve its path through this function rather
// than calling os.UserHomeDir() directly, or $HYDRA_HOME silently stops being
// an isolation boundary for it (#442).
func Dir() string {
	if h := os.Getenv("HYDRA_HOME"); h != "" {
		return filepath.Clean(h)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		// Nothing can be created under it, so a caller that did not ask
		// CheckHome fails instead of leaving files in the working directory.
		return filepath.Join(os.DevNull, ".hydra")
	}
	return filepath.Join(home, ".hydra")
}

// CheckHome reports why Dir has nowhere to point: neither $HYDRA_HOME nor a
// home directory is set, as under some service managers.
func CheckHome() error {
	if os.Getenv("HYDRA_HOME") != "" {
		return nil
	}
	if _, err := os.UserHomeDir(); err != nil {
		return fmt.Errorf("no home directory for Hydra's files (%w); set HYDRA_HOME to a directory", err)
	}
	return nil
}

// ScriptHome returns the directory searched for an on-disk registry/ override.
// Resolution order:
//  1. $HYDRA_HOME env var
//  2. Auto-detect: walk up from the binary looking for registry/routing.yaml
//     (repo checkout / dev layout)
//  3. ~/.hydra
//
// Step 3 used to be documented as "standalone install copies the registry here".
// Nothing has ever done that, not install.sh, not the tap formula, not the npm
// or pip installers, which is why every installed binary ran with no registry
// at all until #238. It is the embedded copy that makes the files always
// available now; this path only decides where an operator's *override* is read
// from, so a miss here is normal rather than a failure.
func ScriptHome() string {
	if h := os.Getenv("HYDRA_HOME"); h != "" {
		return filepath.Clean(h)
	}
	// Walk up from executable looking for registry/routing.yaml (dev / repo layout).
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for i := 0; i < 5; i++ {
			if _, err := os.Stat(filepath.Join(dir, "registry", "routing.yaml")); err == nil {
				return dir
			}
			dir = filepath.Dir(dir)
		}
	}
	return Dir()
}

// Path returns the full path to the config file.
func Path() string { return filepath.Join(Dir(), "config.toml") }

// Exists reports whether a config file already exists.
func Exists() bool {
	_, err := os.Stat(Path())
	return err == nil
}

// ErrNotFound reports that no config file exists, which is the one failure
// `hyctl init` answers. Anything else is a file that is there and does not
// parse, where writing a fresh one destroys the evidence (#1030).
var ErrNotFound = errors.New("no hydra config")

// Load reads and parses the config file.
//
// The two failures have opposite remedies, so they are never collapsed into one
// message: callers used to report an unparseable file as an absent one and send
// the reader to a wizard that would overwrite it.
func Load() (*Config, error) {
	if err := CheckHome(); err != nil {
		return nil, err
	}
	var cfg Config
	if _, err := toml.DecodeFile(Path(), &cfg); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w at %s, run: hyctl init", ErrNotFound, Path())
		}
		return nil, fmt.Errorf("config %s is not readable: %w", Path(), err)
	}
	return &cfg, nil
}

// Save writes cfg to the config file atomically (temp file + rename), through
// a symlink when config.toml is one.
//
// People hand-edit the file, so what the struct does not declare is carried
// over, inside a known section too, rather than deleted (#1103, #2360).
func Save(cfg *Config) error {
	if err := CheckHome(); err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	body, err := render(cfg)
	if err != nil {
		return err
	}
	path := followLinks(Path())
	// Beside the real file: a rename cannot cross filesystems.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return fmt.Errorf("config save: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows refuses a rename onto a file another process has open, so two
		// concurrent hyctl invocations reliably leave .config-*.toml litter in
		// ~/.hydra. The rename failing is survivable; leaving debris behind on
		// every collision is not.
		os.Remove(tmpName)
		return fmt.Errorf("config save: %w", err)
	}
	return nil
}

// followLinks is the file a path ends at through symlinks. The last target may
// not exist yet, which filepath.EvalSymlinks would refuse.
func followLinks(path string) string {
	for range 40 { // as deep as Linux follows
		target, err := os.Readlink(path)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(target) {
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return path
			}
			target = filepath.Join(dir, target)
		}
		path = target
	}
	return path
}

// render encodes cfg, then puts back what the file on disk holds that cfg
// could not have.
func render(cfg *Config) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return nil, err
	}
	var doc map[string]any
	if _, err := toml.Decode(buf.String(), &doc); err != nil {
		return nil, err
	}
	dropEmpty(doc, cfg)
	// An absent or unreadable file carries nothing: Save also writes the first one.
	var prior map[string]any
	if _, err := toml.DecodeFile(Path(), &prior); err == nil {
		carry(doc, prior, reflect.TypeFor[Config]())
	}
	var out bytes.Buffer
	if err := toml.NewEncoder(&out).Encode(doc); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// dropEmpty removes the keys `omitempty` should have. toml honours it for
// strings, bools, maps and structs but not for numeric zeros, so every save
// wrote six `= 0` lines. Zero already means "the built-in default" for each of
// them, so an explicit zero states nothing the absence did not. Read off the
// struct tags rather than a list, which would need updating by hand.
func dropEmpty(doc map[string]any, cfg *Config) {
	v := reflect.ValueOf(*cfg)
	for i := 0; i < v.NumField(); i++ {
		name, opts, _ := strings.Cut(v.Type().Field(i).Tag.Get("toml"), ",")
		if name != "" && strings.Contains(opts, "omitempty") && v.Field(i).IsZero() {
			delete(doc, name)
		}
	}
}

// carry copies into doc every key of prior that t does not declare, at any
// depth. A key t does declare is cfg's to set or drop, so it is never restored.
func carry(doc, prior map[string]any, t reflect.Type) {
	for key, was := range prior {
		name, ft := declared(t, key)
		if ft == nil {
			doc[key] = was
			continue
		}
		switch ft.Kind() {
		case reflect.Struct:
			// Encoded away when empty, so it may have to come back for its extras.
			sub, _ := doc[name].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
			}
			if p, ok := was.(map[string]any); ok {
				carry(sub, p, ft)
			}
			if len(sub) > 0 {
				doc[name] = sub
			}
		case reflect.Map:
			// An entry cfg no longer has was removed, extras and all.
			now, _ := doc[name].(map[string]any)
			p, _ := was.(map[string]any)
			for k, sub := range now {
				carryEntry(sub, p[k], ft.Elem())
			}
		case reflect.Slice:
			carryList(doc[name], was, ft.Elem())
		}
	}
}

// carryList carries extras between the tables of a list. Tables have no name,
// so one is recognised by still having every value it had.
func carryList(now, was any, t reflect.Type) {
	nows, _ := now.([]map[string]any)
	prior, _ := was.([]map[string]any)
	used := make([]bool, len(nows))
	for _, p := range prior {
		for i, n := range nows {
			if !used[i] && sameEntry(n, p, t) {
				used[i] = true
				carryEntry(n, p, t)
				break
			}
		}
	}
}

func carryEntry(now, was any, t reflect.Type) {
	n, okNow := now.(map[string]any)
	p, okWas := was.(map[string]any)
	if okNow && okWas && t.Kind() == reflect.Struct {
		carry(n, p, t)
	}
}

// sameEntry reports whether every declared, non-empty value of was is in now.
func sameEntry(now, was map[string]any, t reflect.Type) bool {
	for key, v := range was {
		name, ft := declared(t, key)
		if ft != nil && !reflect.ValueOf(v).IsZero() && !reflect.DeepEqual(now[name], v) {
			return false
		}
	}
	return true
}

// declared is the toml name and type of the field a key decodes into, or a nil
// type. Case is ignored, as the decoder ignores it.
func declared(t reflect.Type, key string) (string, reflect.Type) {
	for f := range t.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("toml"), ","); strings.EqualFold(name, key) {
			return name, f.Type
		}
	}
	return "", nil
}
