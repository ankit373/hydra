// SPDX-License-Identifier: MIT

package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/ankit373/hydra/internal/glob"
)

// Protected is what the files a check reads looked like at one moment, so a
// later change to them can be seen.
type Protected struct {
	dir   string
	globs []string
	files map[string]string // slash path under dir -> fingerprint
}

// Protect records every file under dir that a glob matches. A glob that matches
// nothing is refused: it would guard nothing and never say so.
func Protect(dir string, globs []string) (*Protected, error) {
	p := &Protected{dir: dir}
	for _, g := range globs {
		p.globs = append(p.globs, path.Clean(filepath.ToSlash(g)))
	}
	files, err := p.scan()
	if err != nil {
		return nil, err
	}
	p.files = files
	for i, g := range p.globs {
		if !slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(f string) bool { return glob.Match(g, f) }) {
			return nil, fmt.Errorf("%q matches no file in %s (a directory needs /**, as in tests/**)", globs[i], dir)
		}
	}
	return p, nil
}

// Changed names each matched file that was edited, added or removed since Protect.
func (p *Protected) Changed() ([]string, error) {
	now, err := p.scan()
	if err != nil {
		return nil, err
	}
	var out []string
	for f, was := range p.files {
		if is, ok := now[f]; !ok || is != was {
			out = append(out, f)
		}
	}
	for f := range now {
		if _, ok := p.files[f]; !ok {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (p *Protected) scan() (map[string]string, error) {
	files := map[string]string{}
	err := fs.WalkDir(os.DirFS(p.dir), ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil && name == ".":
			return err
		case err != nil:
			// Kept, so making a directory unreadable shows as a change.
			files[name] = "unreadable"
			return nil
		case d.IsDir() || !slices.ContainsFunc(p.globs, func(g string) bool { return glob.Match(g, name) }):
			return nil
		}
		files[name], err = fingerprint(filepath.Join(p.dir, filepath.FromSlash(name)))
		return err
	})
	return files, err
}

// fingerprint is a file's content hash. A link also counts where it points, so
// swapping a file for a link to a copy is a change.
func fingerprint(file string) (string, error) {
	link, _ := os.Readlink(file)
	info, err := os.Stat(file)
	if err != nil {
		if link != "" {
			return "broken link to " + link, nil
		}
		return "", err
	}
	// Opening a FIFO blocks until a writer shows up.
	if !info.Mode().IsRegular() {
		return info.Mode().Type().String() + " " + link, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)) + " " + link, nil
}
