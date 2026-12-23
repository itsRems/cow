package main

// Shared directories: big read-only things in the golden (a downloaded SDK, say) that every
// worktree links to instead of holding its own copy.
//
// <root>/.cow/shared/<id>/{tree, meta.json}: the id is a hash of the path and the contents,
// so a new version gets its own directory and older worktrees keep the one they link to.
// The tree is read-only: a write in one worktree would show up in all of them.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

type sharedMeta struct {
	Path string `json:"path"` // where it goes in a worktree
}

func (r *Repo) sharedDir() string { return filepath.Join(r.cowDir(), "shared") }

// shareAll moves the golden's `share` directories out and links to them.
func (r *Repo) shareAll(g *golden) error {
	for _, rel := range r.Share {
		if err := r.share(g.path, rel); err != nil {
			if r.ctx.Err() != nil {
				return err
			}
			// Worktrees get their own copies then, as without `share`.
			logEvent("share-failed", "path", rel, "error", err)
			say("not sharing %s: %v", rel, err)
		}
	}
	return nil
}

// share replaces the directory tree/rel by a link to a shared copy. On an error the
// directory is where it was. A path that is a link already, or isn't there, is left alone.
func (r *Repo) share(tree, rel string) (err error) {
	from := filepath.Join(tree, rel)
	if !filepath.IsLocal(rel) || !inside(from, tree) {
		return errors.New("not a path inside the checkout")
	}
	if st, err := os.Lstat(from); os.IsNotExist(err) || err == nil && !st.IsDir() {
		return nil
	} else if err != nil {
		return err
	}
	m, err := scan(from)
	if err != nil {
		return err
	}
	id, err := r.hashTree(from, rel, m)
	if err != nil {
		return err
	}
	holder := filepath.Join(r.sharedDir(), id)
	mine := filepath.Join(r.sharedDir(), ".making-"+randHex(4))
	if err := writeJSON(filepath.Join(mine, "meta.json"), sharedMeta{rel}); err != nil {
		return err
	}
	if err := os.Rename(from, filepath.Join(mine, "tree")); err != nil {
		return errors.Join(err, removeTree(r.cleanup().ctx, mine, r.sharedDir()))
	}
	defer func() {
		if err != nil {
			os.Remove(from)
			err = errors.Join(err, os.Rename(filepath.Join(mine, "tree"), from))
			removeTree(r.cleanup().ctx, mine, r.sharedDir())
		}
	}()
	if err := os.Symlink(filepath.Join(holder, "tree"), from); err != nil {
		return err
	}
	// A pattern like `dir/` ignores a directory but not a link: every worktree would show it
	// as a new file.
	if _, err := git(r.ctx, tree, "check-ignore", "-q", rel); err != nil {
		return errors.New("git doesn't ignore a link there")
	}
	if exists(holder) {
		return r.trash(mine, "shared-again")
	}
	if err := setReadOnly(filepath.Join(mine, "tree"), m); err != nil {
		return errors.Join(err, setModes(filepath.Join(mine, "tree"), m, 0))
	}
	if err := os.Rename(mine, holder); err != nil {
		return errors.Join(err, setModes(filepath.Join(mine, "tree"), m, 0))
	}
	logEvent("shared", "path", rel, "id", id, "entries", m[""].Count)
	return nil
}

func setReadOnly(top string, m manifest) error { return setModes(top, m, 0o222) }

// setModes sets every file's and directory's mode to its manifest's, without the bits in
// drop. Directories come last, deepest first.
func setModes(top string, m manifest, drop uint32) error {
	var visit func(rel string) error
	visit = func(rel string) error {
		for _, e := range m[rel].Entries {
			sub := join(rel, e.Name)
			var err error
			if e.Kind == kindDir {
				err = visit(sub)
			} else if e.Kind == kindFile && e.Mode&drop != 0 {
				err = unix.Chmod(filepath.Join(top, sub), e.Mode&^drop)
			}
			if err != nil {
				return err
			}
		}
		return unix.Chmod(filepath.Join(top, rel), m[rel].Mode&^drop)
	}
	return visit("")
}

// hashTree hashes a directory's names, modes and contents, and refuses what a shared copy
// can't hold: links that lead out of it, sockets and the like.
func (r *Repo) hashTree(top, rel string, m manifest) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", rel)
	var visit func(dir string) error
	visit = func(dir string) error {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		for _, e := range m[dir].Entries {
			sub := join(dir, e.Name)
			fmt.Fprintf(h, "%s\x00%c%o %d\x00%s\x00", sub, e.Kind, e.Mode, e.Size, e.Link)
			switch e.Kind {
			case kindDir:
				if err := visit(sub); err != nil {
					return err
				}
			case kindFile:
				f, err := os.Open(filepath.Join(top, sub))
				if err != nil {
					return err
				}
				_, err = io.Copy(h, f)
				f.Close()
				if err != nil {
					return err
				}
			case kindLink:
				if filepath.IsAbs(e.Link) || !filepath.IsLocal(filepath.Join(dir, e.Link)) {
					return fmt.Errorf("%s links out of it", sub)
				}
			default:
				return fmt.Errorf("%s is not a file, directory or link", sub)
			}
		}
		return nil
	}
	if err := visit(""); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// dropUnshared trashes shared directories that nothing has linked to for a day. A day, not
// at once: a tree that moves while this looks could be missed one time.
func (r *Repo) dropUnshared() error {
	for _, id := range visible(r.sharedDir()) {
		holder := filepath.Join(r.sharedDir(), id)
		var meta sharedMeta
		if err := readJSON(filepath.Join(holder, "meta.json"), &meta); err != nil {
			return err
		}
		used, err := r.linksTo(filepath.Join(holder, "tree"), meta.Path)
		if err != nil {
			return err
		}
		mark := filepath.Join(holder, "unused")
		st, err := os.Stat(mark)
		switch {
		case used && err == nil:
			err = os.Remove(mark)
		case used:
			err = nil
		case err != nil:
			err = os.WriteFile(mark, nil, 0o644)
		case time.Since(st.ModTime()) > 24*time.Hour:
			logEvent("shared-dropped", "path", meta.Path, "id", id)
			err = r.trash(holder, "shared-"+id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// linksTo reports whether any tree under root links to target at rel.
func (r *Repo) linksTo(target, rel string) (bool, error) {
	for _, top := range []string{r.goldenDir(), r.recycleDir(), r.sparesDir(), r.Root} {
		ents, err := os.ReadDir(top)
		if err != nil {
			return false, err
		}
		for _, e := range ents {
			got, err := os.Readlink(filepath.Join(top, e.Name(), r.Subdir, rel))
			if err == nil && got == target {
				return true, nil
			}
			// No such path, or a real directory there: not a link. Anything else is no answer.
			if err != nil && !os.IsNotExist(err) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTDIR) {
				return false, err
			}
		}
	}
	return false, nil
}
