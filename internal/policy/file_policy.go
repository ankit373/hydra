// SPDX-License-Identifier: MIT

package policy

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ankit373/hydra/internal/util"
	"github.com/ankit373/hydra/registry"
)

// Spec is the input to the file policy evaluator, describes the task.
// All fields are optional; missing fields don't satisfy any condition.
type Spec struct {
	File          string `json:"file"`
	FileLines     int    `json:"file_lines"`
	FileCount     int    `json:"file_count"`
	FileExtension string `json:"file_extension"`
	HasGit        bool   `json:"has_git"`
	EnumTier      int    `json:"enum_tier"`
	Workspace     string `json:"workspace"`
	Prompt        string `json:"prompt"`
	PromptLength  int    `json:"prompt_length"`
	ContextPct    int    `json:"context_pct"`
	TaskType      string `json:"task_type"`
}

// FilePolicy is the merged output of policy evaluation. A field tagged
// enforced:"true" is read by a caller; TestEnforcedTag_MatchesCallers checks the tags.
type FilePolicy struct {
	EditMode            string   `yaml:"edit_mode"`
	Atomic              bool     `yaml:"atomic"`
	UseWorktree         bool     `yaml:"use_worktree"`
	AutoCommit          bool     `yaml:"auto_commit"`
	TrackTokens         bool     `yaml:"track_tokens"`
	Validators          []string `yaml:"validators"`
	ValidateStrict      bool     `yaml:"validate_strict"`
	TestLoop            bool     `yaml:"test_loop"`
	LintLoop            bool     `yaml:"lint_loop"`
	MaxRetries          int      `yaml:"max_retries" enforced:"true"`
	EscalateOnFail      bool     `yaml:"escalate_on_fail" enforced:"true"`
	RubberDuck          bool     `yaml:"rubber_duck"`
	ConfidenceThreshold float64  `yaml:"confidence_threshold"`
	CertifyAlpha        float64  `yaml:"certify_alpha" enforced:"true"`
	DiffSizeCapPct      int      `yaml:"diff_size_cap_pct" enforced:"true"`
	MaxCostUSD          float64  `yaml:"max_cost_usd" enforced:"true"`
	MaxWallSeconds      int      `yaml:"max_wall_seconds" enforced:"true"`
	MaxMemoryMB         int      `yaml:"max_memory_mb" enforced:"true"`
	MaxCPUSeconds       int      `yaml:"max_cpu_seconds" enforced:"true"`
	UseRepoMap          bool     `yaml:"use_repo_map"`
	DedupFileReads      bool     `yaml:"dedup_file_reads"`
	PromptCache         bool     `yaml:"prompt_cache" enforced:"true"`
	Defensive           bool     `yaml:"defensive"`
	MatchedRules        []string `yaml:"-"`
}

type policyFile struct {
	Version  string       `yaml:"version"`
	Defaults settings     `yaml:"defaults"`
	Rules    []policyRule `yaml:"rules"`
}

// UnmarshalYAML refuses a top-level key nothing reads. With `default:` for
// `defaults:`, every limit in the block is off (#2478).
func (p *policyFile) UnmarshalYAML(n *yaml.Node) error {
	if err := knownKeys(n, topKeys); err != nil {
		return err
	}
	type plain policyFile
	return n.Decode((*plain)(p))
}

// knownKeys is knownKey for every key of a block.
func knownKeys(n *yaml.Node, known []string) error {
	var got map[string]yaml.Node
	if err := n.Decode(&got); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if err := knownKey(n, key, known); err != nil {
			return err
		}
	}
	return nil
}

// knownKey is an error when key is not one of known, naming the closest that is.
func knownKey(n *yaml.Node, key string, known []string) error {
	if slices.Contains(known, key) {
		return nil
	}
	closest := slices.MinFunc(known, func(a, b string) int {
		return util.EditDistance(key, a) - util.EditDistance(key, b)
	})
	return fmt.Errorf("line %d: unknown key %q, the closest known key is %q", lineOf(n, key), key, closest)
}

type policyRule struct {
	Name        string                 `yaml:"name"`
	Description interface{}            `yaml:"description"` // a note; nothing reads it
	When        map[string]interface{} `yaml:"when"`
	Apply       settings               `yaml:"apply"`
}

// UnmarshalYAML refuses a rule key nothing reads: `whn:` for `when:` matched
// every task, and `aply:` for `apply:` dropped the rule's limits (#2506).
func (r *policyRule) UnmarshalYAML(n *yaml.Node) error {
	if err := knownKeys(n, ruleKeys); err != nil {
		return err
	}
	type plain policyRule
	return n.Decode((*plain)(r))
}

// settings are the FilePolicy keys a block sets.
type settings map[string]interface{}

// UnmarshalYAML refuses a key no FilePolicy field has, and a numeric setting
// that is not a number. Read as 0, `max_cost_usd: 0,50` would mean no limit.
func (s *settings) UnmarshalYAML(n *yaml.Node) error {
	if err := n.Decode((*map[string]interface{})(s)); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(*s)) {
		if err := knownKey(n, key, settingKeys); err != nil {
			return err
		}
		if numericKeys[key] && !isNumber((*s)[key]) {
			return fmt.Errorf("line %d: %s is %q, want a number", lineOf(n, key), key, fmt.Sprint((*s)[key]))
		}
	}
	return nil
}

// lineOf is the line a key sits on in a block, or the block's own when a merge
// key brought it in.
func lineOf(n *yaml.Node, key string) int {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i].Line
		}
	}
	return n.Line
}

// numericKeys are the settings a FilePolicy holds as a number.
var numericKeys = func() map[string]bool {
	keys := map[string]bool{}
	for f := range reflect.TypeFor[FilePolicy]().Fields() {
		if k := f.Type.Kind(); k == reflect.Int || k == reflect.Float64 {
			keys[f.Tag.Get("yaml")] = true
		}
	}
	return keys
}()

// isNumber reports whether toFloat reads v as the number it was written as.
func isNumber(v interface{}) bool {
	switch n := v.(type) {
	case int, int64:
		return true
	case float64:
		return !math.IsNaN(n)
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return err == nil && !math.IsNaN(f)
	}
	return false
}

// FilePolicyEngine evaluates registry/policy.yaml against a Spec.
type FilePolicyEngine struct {
	pf policyFile
}

// LoadFilePolicy reads registry/policy.yaml, an on-disk copy under hydraHome
// if one exists, otherwise the copy embedded in the binary (#238). A copy that
// exists and cannot be read or parsed is an error naming the file and line.
func LoadFilePolicy(hydraHome string) (*FilePolicyEngine, error) {
	raw, path, err := readPolicy(hydraHome)
	if err != nil {
		return nil, fmt.Errorf("policy file: %w", err)
	}
	var pf policyFile
	if err := yaml.Unmarshal(raw, &pf); err != nil {
		return nil, fmt.Errorf("policy file %s: %w", path, err)
	}
	return &FilePolicyEngine{pf: pf}, nil
}

// readPolicy is registry.Read, except that only a missing file falls back to
// the embedded copy: an unreadable one may be what holds the cost limit.
func readPolicy(hydraHome string) (raw []byte, path string, err error) {
	if hydraHome != "" {
		path = filepath.Join(hydraHome, "registry", "policy.yaml")
		if raw, err = os.ReadFile(path); !errors.Is(err, fs.ErrNotExist) {
			return raw, path, err
		}
	}
	raw, err = registry.Read("", "policy.yaml")
	return raw, "built into hyctl", err
}

// RuleCount is how many rules policy.yaml declares. It exists so a security
// audit can report the size of a ruleset without reaching into the parsed
// file, the count is the difference between "no policy configured" and
// "policy configured but not applied", which are opposite findings.
func (e *FilePolicyEngine) RuleCount() int { return len(e.pf.Rules) }

// Decide evaluates all rules against spec and returns the merged FilePolicy.
func (e *FilePolicyEngine) Decide(spec Spec) FilePolicy {
	// Start from defaults.
	fp := defaultFilePolicy()
	if e.pf.Defaults != nil {
		applyMap(e.pf.Defaults, &fp)
	}

	for _, rule := range e.pf.Rules {
		if matchWhen(rule.When, spec) {
			applyMap(rule.Apply, &fp)
			fp.MatchedRules = append(fp.MatchedRules, rule.Name)
		}
	}
	return fp
}

// Keys lists the policy.yaml keys a FilePolicy can set.
func Keys() []string { return slices.Clone(settingKeys) }

// EnforcedKeys lists the keys some caller reads, per the enforced tag.
func EnforcedKeys() []string { return yamlKeys(reflect.TypeFor[FilePolicy](), true) }

// The keys a settings block, a rule and the file itself may hold.
var (
	settingKeys = yamlKeys(reflect.TypeFor[FilePolicy](), false)
	ruleKeys    = yamlKeys(reflect.TypeFor[policyRule](), false)
	topKeys     = yamlKeys(reflect.TypeFor[policyFile](), false)
)

func yamlKeys(t reflect.Type, enforcedOnly bool) []string {
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		key := f.Tag.Get("yaml")
		if key == "" || key == "-" || (enforcedOnly && f.Tag.Get("enforced") != "true") {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

func defaultFilePolicy() FilePolicy {
	return FilePolicy{
		EditMode:       "rewrite",
		MaxRetries:     1,
		EscalateOnFail: true,
		TrackTokens:    true,
		DiffSizeCapPct: 90,
		MaxWallSeconds: 600,
	}
}

// Escalations is how many stronger heads a failed check may ask: none when
// escalate_on_fail is off, else max_retries.
func Escalations(fp FilePolicy) int {
	if !fp.EscalateOnFail {
		return 0
	}
	return max(fp.MaxRetries, 0)
}

// matchWhen returns true if all conditions in the when block match spec.
func matchWhen(when map[string]interface{}, spec Spec) bool {
	if len(when) == 0 {
		return true
	}
	for key, val := range when {
		if key == "always" {
			continue
		}
		if !matchCondition(key, val, spec) {
			return false
		}
	}
	return true
}

// condSuffixes are the operator suffixes a `when` key may carry, longest-first
// so `_lte` is not read as `_lt` with a stray e. Shared with DeadConditions,
// which must split a key exactly the way this does or it reports the wrong
// rules dead.
var condSuffixes = []string{"_contains", "_present", "_lte", "_gte", "_lt", "_gt", "_ne", "_eq", "_in"}

// matchCondition evaluates a single (key, value) condition against spec.
func matchCondition(key string, val interface{}, spec Spec) bool {
	var op, field string
	for _, suffix := range condSuffixes {
		if strings.HasSuffix(key, suffix) {
			op = strings.TrimPrefix(suffix, "_")
			field = strings.TrimSuffix(key, suffix)
			break
		}
	}
	if op == "" {
		op = "eq"
		field = key
	}

	specVal := specField(field, spec)

	switch op {
	case "eq":
		return fmt.Sprintf("%v", specVal) == fmt.Sprintf("%v", val)
	case "ne":
		return fmt.Sprintf("%v", specVal) != fmt.Sprintf("%v", val)
	case "gt", "lt", "gte", "lte":
		// Unknown satisfies no comparison. A field the spec never carried
		// compares as 0 and matches every _lt and _lte rule written for the low
		// end of the range, and so does a misspelled or non-numeric field name,
		// which specField answers with "" (#848).
		n, numeric := specVal.(int)
		if !numeric || numericUnset(field, n) {
			return false
		}
		sn := float64(n)
		vn := toFloat(val)
		switch op {
		case "gt":
			return sn > vn
		case "lt":
			return sn < vn
		case "gte":
			return sn >= vn
		case "lte":
			return sn <= vn
		}
	case "in":
		sv := fmt.Sprintf("%v", specVal)
		if sv == "" {
			return false
		}
		switch list := val.(type) {
		case []interface{}:
			for _, item := range list {
				if fmt.Sprintf("%v", item) == sv {
					return true
				}
			}
		case []string:
			for _, item := range list {
				if item == sv {
					return true
				}
			}
		}
		return false
	case "contains":
		return strings.Contains(fmt.Sprintf("%v", specVal), fmt.Sprintf("%v", val))
	case "present":
		sv := fmt.Sprintf("%v", specVal)
		present := sv != "" && sv != "false" && sv != "0"
		wantPresent := fmt.Sprintf("%v", val) == "true"
		return present == wantPresent
	}
	return false
}

// numericUnset reports whether a numeric field was never supplied, so no
// comparison against it can hold.
//
// A real tier is 1-10, a real file has at least one line, and a real file set
// has at least one file, so a non-positive value in these three is absence
// rather than a measurement. prompt_length and context_pct are deliberately
// absent: 0 is a genuine value for both (an empty prompt, no context pressure).
func numericUnset(field string, v int) bool {
	switch field {
	case "enum_tier", "file_lines", "file_count":
		return v <= 0
	}
	return false
}

// specField returns the value of a spec field by name.
func specField(field string, spec Spec) interface{} {
	switch field {
	case "file":
		return spec.File
	case "file_lines":
		return spec.FileLines
	case "file_count":
		return spec.FileCount
	case "file_extension":
		return spec.FileExtension
	case "has_git":
		return spec.HasGit
	case "enum_tier":
		return spec.EnumTier
	case "workspace":
		return spec.Workspace
	case "prompt":
		return spec.Prompt
	case "prompt_length":
		return spec.PromptLength
	case "context_pct":
		return spec.ContextPct
	case "task_type":
		return spec.TaskType
	}
	return ""
}

// applyMap merges a yaml map into a FilePolicy using field name matching.
func applyMap(m map[string]interface{}, fp *FilePolicy) {
	v := reflect.ValueOf(fp).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		yamlTag := t.Field(i).Tag.Get("yaml")
		if yamlTag == "" || yamlTag == "-" {
			continue
		}
		val, ok := m[yamlTag]
		if !ok {
			continue
		}
		fv := v.Field(i)
		switch fv.Kind() {
		case reflect.String:
			fv.SetString(fmt.Sprintf("%v", val))
		case reflect.Bool:
			fv.SetBool(fmt.Sprintf("%v", val) == "true")
		case reflect.Int:
			fv.SetInt(int64(toFloat(val)))
		case reflect.Float64:
			fv.SetFloat(toFloat(val))
		case reflect.Slice:
			if list, ok := val.([]interface{}); ok {
				ss := make([]string, len(list))
				for i, v := range list {
					ss[i] = fmt.Sprintf("%v", v)
				}
				fv.Set(reflect.ValueOf(ss))
			}
		}
	}
}

func toFloat(v interface{}) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	case float32:
		return float64(n)
	case bool:
		if n {
			return 1
		}
		return 0
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "policy: non-numeric value %q treated as 0\n", n)
		}
		return f
	}
	return 0
}
