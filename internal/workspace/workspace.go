// SPDX-License-Identifier: MIT

// Package workspace validates file paths against the workspace registry
// (registry/workspace.yaml) and provides git root detection and per-extension
// validator lookup.
package workspace

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ankit373/hydra/internal/glob"
	"github.com/ankit373/hydra/registry"
)

// Workspace is a single entry from registry/workspace.yaml.
type Workspace struct {
	Name         string
	Root         string
	Git          string // "auto" | "true" | "false"
	AllowedGlobs []string
	DeniedGlobs  []string

	// realRoot is Root with symlinks resolved, what containment is judged
	// against. Root stays as written, since that is the spelling an operator
	// recognises in a refusal.
	realRoot string
}

// scopeRoot is the root as the filesystem sees it. Resolved on the fly for a
// Workspace built by hand, so no construction path can skip it.
func (ws Workspace) scopeRoot() string {
	if ws.realRoot != "" {
		return ws.realRoot
	}
	return resolveScopePath(ws.Root)
}

// Resolved is the output of Resolve, full context for a validated path.
type Resolved struct {
	Workspace string
	Root      string
	Git       string
	GitRoot   string
}

type registryFile struct {
	Version    string                    `yaml:"version"`
	Workspaces map[string]workspaceEntry `yaml:"workspaces"`
	Validators map[string]interface{}    `yaml:"validators"`
	// ValidatorEnv names extra variables validators and oracles may see.
	ValidatorEnv []string `yaml:"validator_env"`
}

type workspaceEntry struct {
	Root         string   `yaml:"root"`
	Git          string   `yaml:"git"`
	AllowedGlobs []string `yaml:"allowed_globs"`
	DeniedGlobs  []string `yaml:"denied_globs"`
}

// SkippedWorkspace is an entry Load could not use. It is kept so callers can
// distinguish "no workspaces are configured" from "your configuration was read
// and then ignored", the second is a problem the user needs told about.
type SkippedWorkspace struct {
	Name   string
	Root   string
	Reason string
}

// Registry holds the loaded workspace configuration.
type Registry struct {
	workspaces []Workspace
	validators map[string]string // ext → command template
	env        []string          // validator_env names
	skipped    []SkippedWorkspace
}

// Skipped returns the workspace entries Load read but could not use.
func (r *Registry) Skipped() []SkippedWorkspace {
	if r == nil {
		return nil
	}
	return r.skipped
}

// Load reads registry/workspace.yaml, an on-disk copy under hydraHome if one
// exists, otherwise the copy embedded in the binary (#238).
func Load(hydraHome string) (*Registry, error) {
	raw, err := registry.Read(hydraHome, "workspace.yaml")
	if err != nil {
		return nil, fmt.Errorf("workspace.yaml unreadable: %w", err)
	}

	var rf registryFile
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		return nil, fmt.Errorf("parse workspace.yaml: %w", err)
	}

	r := &Registry{validators: make(map[string]string), env: rf.ValidatorEnv}
	for _, name := range slices.Sorted(maps.Keys(rf.Workspaces)) {
		e := rf.Workspaces[name]
		root := filepath.Clean(e.Root)
		if !filepath.IsAbs(root) {
			// Skip this entry rather than failing the whole load.
			//
			// A root that is not absolute *for this platform* must not make the
			// entire scope layer unusable. The embedded registry ships POSIX
			// roots, and filepath.IsAbs("/Users/x") is false on Windows, so
			// erroring here made workspace.Load fail outright there, and every
			// hyctl edit/parallel/review died before it looked at a path (#297).
			//
			// Skipping fails closed: paths that would have resolved to this
			// workspace are now refused by find() as "no workspace contains",
			// which is the safe direction. Skipped is recorded so callers can
			// tell "no workspaces configured" from "your config was ignored".
			r.skipped = append(r.skipped, SkippedWorkspace{
				Name:   name,
				Root:   e.Root,
				Reason: "root is not an absolute path on " + runtime.GOOS,
			})
			continue
		}
		r.workspaces = append(r.workspaces, Workspace{
			Name:         name,
			Root:         root,
			realRoot:     resolveScopePath(root),
			Git:          e.Git,
			AllowedGlobs: e.AllowedGlobs,
			DeniedGlobs:  e.DeniedGlobs,
		})
	}

	for ext, val := range rf.Validators {
		if val == nil {
			r.validators[ext] = ""
			continue
		}
		if s, ok := val.(string); ok {
			r.validators[ext] = s
		}
	}

	// Nothing was configured at all, fall back to the repository the user is
	// standing in, so a fresh install works without hand-writing a registry
	// (#297).
	//
	// The condition is "the file declared no workspaces", not "no workspace
	// survived". If entries exist but were all skipped, the user configured
	// something and it could not be used: substituting a different scope for
	// the one they asked for would be worse than refusing. That case is
	// reported through Skipped() and Hydra edits nothing.
	if len(rf.Workspaces) == 0 {
		if ws, ok := defaultWorkspace(); ok {
			r.workspaces = append(r.workspaces, ws)
		}
	}

	return r, nil
}

// DefaultWorkspaceName is the name given to the synthesized fallback workspace,
// so it is identifiable in errors and logs as "not something you configured".
const DefaultWorkspaceName = "cwd"

// defaultDeniedGlobs is the floor for the synthesized workspace. The fallback
// exists to make a fresh install usable, not to hand a model the contents of
// every credential file in the tree, so these are denied even though
// allowed_globs is "**".
var defaultDeniedGlobs = []string{
	"**/.git/**",
	"**/.env*",
	"**/node_modules/**",
	"**/vendor/**",
	"**/secrets/**",
	"**/*.pem",
	"**/*.key",
	"**/id_rsa*",
	"**/*-credentials*.json",
	"**/.aws/**",
	"**/.ssh/**",
}

// defaultWorkspace synthesizes a workspace rooted at the current repository.
//
// Deliberately the git root, not the working directory. A bare cwd could be
// "/" or the user's home, and defaulting write scope to either is not a
// tradeoff to make on a user's behalf. A git repository is a bounded,
// intentional project, and it is the same boundary every other developer tool
// assumes. Outside a repository there is no default at all, Hydra says it has
// no workspace and the user configures one, which is the honest outcome.
func defaultWorkspace() (Workspace, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return Workspace{}, false
	}
	root := GitRoot(cwd)
	if root == "" {
		return Workspace{}, false
	}
	return Workspace{
		Name:         DefaultWorkspaceName,
		Root:         filepath.Clean(root),
		realRoot:     resolveScopePath(root),
		Git:          "auto",
		AllowedGlobs: []string{"**"},
		DeniedGlobs:  defaultDeniedGlobs,
	}, true
}

// Check validates that path is inside a workspace and matches its glob rules.
// Returns the workspace name or an error.
// Honours HYDRA_WORKSPACE env var override.
func (r *Registry) Check(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute: %s", path)
	}

	resolved := r.scopePath(path)
	ws, err := r.find(resolved)
	if err != nil {
		return "", resolvedNote(path, resolved, err)
	}
	name, err := ws.check(resolved)
	return name, resolvedNote(path, resolved, err)
}

// CheckRooted validates path against a synthesized workspace rooted at root,
// the default workspace's glob rules, just not at the CWD repo. It exists for
// Hydra-managed git worktrees, which live outside every registered root.
func CheckRooted(root, path string) (string, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", fmt.Errorf("root and path must be absolute: %s, %s", root, path)
	}
	ws := rootedWorkspace(root)
	ws.Name = "hydra-worktree"
	resolved := resolveScopePath(path)
	if !contains(ws.scopeRoot(), resolved) {
		return "", resolvedNote(path, resolved, fmt.Errorf("worktree root %s does not contain %s", ws.Root, path))
	}
	name, err := ws.check(resolved)
	return name, resolvedNote(path, resolved, err)
}

// rootedWorkspace is the default workspace's rules at a root of the caller's choosing.
func rootedWorkspace(root string) Workspace {
	return Workspace{
		Name: DefaultWorkspaceName, Root: filepath.Clean(root), Git: "auto",
		realRoot:     resolveScopePath(root),
		AllowedGlobs: []string{"**"}, DeniedGlobs: defaultDeniedGlobs,
	}
}

// check applies the workspace's glob rules to a path already known to be
// contained under its root.
func (ws Workspace) check(path string) (string, error) {
	rel, err := ws.denied(path)
	if err != nil {
		return "", err
	}

	// Must match at least one allowed glob.
	for _, pat := range ws.AllowedGlobs {
		if matchGlob(rel, pat) {
			return ws.Name, nil
		}
	}

	return "", fmt.Errorf("not in any allowed_glob for workspace %q: %s", ws.Name, rel)
}

// denied returns path relative to the root, or an error naming the deny rule it matches.
func (ws Workspace) denied(path string) (string, error) {
	// filepath.Rel cleans both sides, so rel is already free of "." and ".."
	// segments, and containment is established, so it cannot start with "..".
	// ToSlash because the glob patterns are written with forward slashes
	// and matchGlob splits on "/"; without it no pattern matches on Windows.
	rel, err := filepath.Rel(ws.scopeRoot(), path)
	if err != nil {
		return "", fmt.Errorf("path %s is not relative to workspace %q root %s", path, ws.Name, ws.Root)
	}
	rel = filepath.ToSlash(rel)

	// Denied globs win. Where the file system ignores case so do they, since
	// .ENV then opens the .env a rule names.
	folded := FoldCase(rel)
	for _, pat := range ws.DeniedGlobs {
		if matchGlob(rel, pat) || matchGlob(folded, FoldCase(pat)) && ignoresCase(ws.scopeRoot(), path) {
			return "", fmt.Errorf("denied by glob %q in workspace %q: %s", pat, ws.Name, path)
		}
	}
	return rel, nil
}

// Resolve returns full workspace metadata for a validated path.
func (r *Registry) Resolve(path string) (Resolved, error) {
	if !filepath.IsAbs(path) {
		return Resolved{}, fmt.Errorf("path must be absolute: %s", path)
	}

	resolved := r.scopePath(path)
	ws, err := r.find(resolved)
	if err != nil {
		return Resolved{}, resolvedNote(path, resolved, err)
	}

	// Both arms report the root as the filesystem sees it, or one Resolved
	// could carry two spellings of the same directory.
	gitRoot := ""
	switch ws.Git {
	case "auto":
		gitRoot = GitRoot(resolved)
	case "true":
		gitRoot = ws.scopeRoot()
	}

	return Resolved{
		Workspace: ws.Name,
		Root:      ws.Root,
		Git:       ws.Git,
		GitRoot:   gitRoot,
	}, nil
}

// ValidatorFor returns the validator command template for a file extension.
// Returns empty string if none defined or if explicitly set to null.
// The caller replaces {file} with the actual path.
func (r *Registry) ValidatorFor(ext string) string {
	return r.validators[strings.TrimPrefix(ext, ".")]
}

// ValidatorEnv returns the validator_env names: variables beyond the default
// set that validators and oracles may see. sandbox.ValidatorEnv refuses any
// that look like credentials.
func (r *Registry) ValidatorEnv() []string {
	if r == nil {
		return nil
	}
	return r.env
}

// ValidatorEnvNames loads the registry and returns its validator_env names.
// An unreadable registry yields none, which leaves the default set in place.
func ValidatorEnvNames(hydraHome string) []string {
	r, err := Load(hydraHome)
	if err != nil {
		return nil
	}
	return r.ValidatorEnv()
}

// HasAnyValidator reports whether at least one extension has a real
// (non-null) validator command, "output validation runs for at least one
// file type" as distinct from every entry having been explicitly nulled out
// (as ts/tsx are by default, relying on a different built-in path instead).
func (r *Registry) HasAnyValidator() bool {
	for _, cmd := range r.validators {
		if cmd != "" {
			return true
		}
	}
	return false
}

// GitRoot walks up from path to find the nearest .git directory.
// Returns empty string if not inside a git repo.
// Termination is by fixed point, not by comparing against "/". filepath.Dir
// returns its argument unchanged once it reaches the filesystem root, and on
// Windows that root is "C:\", never "/", so the old `for dir != "/"` condition
// never became false there and the walk spun forever.
func GitRoot(path string) string {
	dir := path
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	for {
		if dir == "" {
			return ""
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "" // reached the root on any platform
		}
		dir = parent
	}
}

// scopePath is path as the rules judge it: symlinks resolved, and each root it
// enters spelled the way the registry spells it.
func (r *Registry) scopePath(path string) string {
	path = resolveScopePath(path)
	for _, ws := range r.workspaces {
		path = respell(ws.scopeRoot(), path)
	}
	return path
}

// errNoWorkspace is a path no configured root holds, as opposed to one a rule refuses.
var errNoWorkspace = errors.New("no workspace contains")

// Scope applies the rules to one directory a person chose to work in, which may
// lie outside every workspace. There the default deny list holds, as in CheckRooted.
type Scope struct {
	reg  *Registry
	root Workspace
}

// In is the scope for work inside dir, an absolute path.
func (r *Registry) In(dir string) Scope { return Scope{reg: r, root: rootedWorkspace(dir)} }

// CheckEdit refuses a path under dir that Registry.Check would, links resolved.
func (s Scope) CheckEdit(rel string) error {
	path := filepath.Join(s.root.Root, rel)
	ws, resolved, err := s.workspace(path)
	if err == nil {
		_, err = ws.check(resolved)
	}
	return resolvedNote(path, resolved, err)
}

// CheckRead refuses a path under dir a deny rule names, links resolved. allowed_globs say
// what may be edited, so a file outside them can still be read.
func (s Scope) CheckRead(rel string) error {
	path := filepath.Join(s.root.Root, rel)
	ws, resolved, err := s.workspace(path)
	if err == nil {
		_, err = ws.denied(resolved)
	}
	return resolvedNote(path, resolved, err)
}

func (s Scope) workspace(path string) (Workspace, string, error) {
	resolved := s.reg.scopePath(path)
	ws, err := s.reg.find(resolved)
	if errors.Is(err, errNoWorkspace) && contains(s.root.scopeRoot(), resolved) {
		return s.root, resolved, nil
	}
	return ws, resolved, err
}

// find returns the workspace whose root contains path, the innermost when they nest.
// Respects HYDRA_WORKSPACE override.
func (r *Registry) find(path string) (Workspace, error) {
	if override := os.Getenv("HYDRA_WORKSPACE"); override != "" {
		for _, ws := range r.workspaces {
			if ws.Name == override {
				if !contains(ws.scopeRoot(), path) {
					return Workspace{}, fmt.Errorf("HYDRA_WORKSPACE=%s root (%s) does not contain %s", override, ws.Root, path)
				}
				return ws, nil
			}
		}
		return Workspace{}, fmt.Errorf("HYDRA_WORKSPACE=%s not defined in registry", override)
	}

	var best *Workspace
	for i := range r.workspaces {
		ws := &r.workspaces[i]
		if !contains(ws.scopeRoot(), path) {
			continue
		}
		// Two roots that hold the same path nest or are the same, and then the first by name stays.
		if best == nil || contains(best.scopeRoot(), ws.scopeRoot()) && !contains(ws.scopeRoot(), best.scopeRoot()) {
			best = ws
		}
	}
	if best == nil {
		return Workspace{}, fmt.Errorf("%w %s", errNoWorkspace, path)
	}
	return *best, nil
}

// contains reports whether path is root itself or lives beneath it.
//
// This used to be `strings.HasPrefix(path, root+"/")`, which was wrong three
// ways. It let "/ws/../etc/passwd" through, because the literal prefix matches
// even though the path resolves outside the root, a workspace with a "**"
// allowed_glob would then have permitted writing anywhere on the filesystem.
// It hardcoded "/" as the separator, so on Windows no path ever matched any
// workspace and every edit was rejected. And a sibling directory named
// "<root>-evil" only failed to match by luck of the trailing slash.
//
// filepath.Rel cleans both operands and is separator-correct, so all three fall
// out of using it: a path that escapes yields a rel beginning with "..".
func contains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false // different volumes on Windows, or otherwise unrelatable
	}
	if rel == "." {
		return true // the root itself
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveScopePath resolves path through symlinks, so the scope rules judge
// where a path points rather than how it is spelled. Without it a symlinked
// directory inside a workspace writes outside it and a symlink to a .env walks
// past the deny list, both reproduced against a real head (#1019).
//
// A file an edit is about to create does not exist yet, so the deepest existing
// ancestor is resolved and the rest re-attached: that ancestor is what decides
// where the write lands.
func resolveScopePath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		if target, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(target, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest) // nothing on this path exists
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// resolvedNote names where a path actually pointed. A refusal quoting only the
// spelling the caller used reads as wrong when a symlink is what moved it.
func resolvedNote(path, resolved string, err error) error {
	if err == nil || path == resolved {
		return err
	}
	return fmt.Errorf("%w (%s resolves to %s)", err, path, resolved)
}

// matchGlob matches a relative path against a glob pattern, using the shared
// dialect in internal/glob so workspace.yaml and mcp_policy.json cannot drift
// apart or change meaning by platform (#310).
func matchGlob(rel, pattern string) bool { return glob.Match(pattern, rel) }
