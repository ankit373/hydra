// SPDX-License-Identifier: MIT

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// expandFold spells out the letters a file system folds to two or three plain
// ones. On APFS ".ßh" opens ".ssh".
var expandFold = strings.NewReplacer("ß", "ss", "ẞ", "ss", "ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl",
	"ﬃ", "ffi", "ﬄ", "ffl", "ﬅ", "st", "ﬆ", "st")

// FoldCase maps every spelling of a name that differs only by case to one.
// strings.ToLower does not: it keeps the long s, which the file system reads as s.
func FoldCase(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, expandFold.Replace(s))
}

// probeNames is how many entries of a directory ignoresCase looks at for one with a letter in it.
const probeNames = 64

// ignoresCase reports whether any directory from path up to root treats names
// that differ only by case as one. It asks the file system, since macOS can keep
// case and a Linux directory can ignore it. True when nothing can be probed.
func ignoresCase(root, path string) bool {
	probed := false
	for p := path; p != root && p != filepath.Dir(p); p = filepath.Dir(p) {
		if ignores, ok := dirIgnoresCase(filepath.Dir(p), filepath.Base(p)); ok {
			if ignores {
				return true
			}
			probed = true
		}
	}
	if probed {
		return false
	}
	ignores, ok := dirIgnoresCase(filepath.Dir(root), filepath.Base(root))
	return ignores || !ok
}

// dirIgnoresCase probes dir with name, or with another of its entries when name
// does not exist yet. ok is false when no entry could be probed.
func dirIgnoresCase(dir, name string) (ignores, ok bool) {
	if ignores, ok = nameIgnoresCase(dir, name); ok {
		return ignores, true
	}
	f, err := os.Open(dir)
	if err != nil {
		return false, false
	}
	defer f.Close()
	names, _ := f.Readdirnames(probeNames)
	for _, n := range names {
		if ignores, ok = nameIgnoresCase(dir, n); ok {
			return ignores, true
		}
	}
	return false, false
}

// swapCase flips the case of each plain letter.
func swapCase(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z':
			return r ^ 0x20
		}
		return r
	}, s)
}

// nameIgnoresCase looks an existing entry up again with its letters' case swapped.
func nameIgnoresCase(dir, name string) (ignores, ok bool) {
	swapped := swapCase(name)
	if swapped == name {
		return false, false
	}
	was, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return false, false
	}
	is, err := os.Lstat(filepath.Join(dir, swapped))
	return err == nil && os.SameFile(was, is), true
}

// SameInAnyCase reports whether path is proven to open one file however its
// letters are cased. False when the file is not there to ask about.
func SameInAnyCase(path string) bool {
	was, err := os.Stat(path)
	if err != nil {
		return false
	}
	is, err := os.Stat(swapCase(path))
	return err == nil && os.SameFile(was, is)
}

// respell gives path root's own spelling where path enters root by a name that
// differs only by case, so the rules of a nested root cannot be stepped around.
func respell(root, path string) string {
	sep := string(filepath.Separator)
	names, rootNames := strings.Split(path, sep), strings.Split(root, sep)
	if len(names) < len(rootNames) {
		return path
	}
	prefix := strings.Join(names[:len(rootNames)], sep)
	if prefix == root || FoldCase(prefix) != FoldCase(root) {
		return path
	}
	was, rootErr := os.Stat(root)
	is, err := os.Stat(prefix)
	if (rootErr == nil) != (err == nil) || err == nil && !os.SameFile(was, is) {
		return path
	}
	if err != nil && !ignoresCase(filepath.Dir(prefix), prefix) {
		return path // neither exists yet, so ask what creating one would do
	}
	return root + path[len(prefix):]
}
