// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fsys

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// defaultMaxEntries bounds the entries of a host directory that
	// Changes compares.
	defaultMaxEntries = 200_000
	// defaultPoll is how often Changes of a host directory looks for
	// changes made outside its methods while it waits.
	defaultPoll = time.Second
	// tempPrefix starts the names of the files that Write fills before it
	// renames them into place.
	tempPrefix = ".fsys-tmp-"
)

// ErrTooManyEntries is wrapped by the error of Changes of [Dir] when the
// directory holds more entries than it compares.
var ErrTooManyEntries = errors.New("the directory has too many entries to follow its changes")

// Dir returns the tree of the host directory at root. No method follows a
// symlink, which it creates and describes as it is: as in Memory, a path
// through one doesn't exist, and nothing can be created under it. On Linux
// 5.6 and later, every operation resolves its path with openat2, which
// refuses symlinks, so a symlink that replaces a directory while an
// operation runs doesn't take it elsewhere either, which a live workspace
// relies on. Elsewhere, such as on darwin and windows, where served mounts
// don't run, Dir checks the parents of a path before it acts, and a
// symlink swapped in between is followed. The changes made outside its methods appear in its feed once
// Changes compares the directory with what it saw last: on every call, and
// every second while it waits. It compares up to 200000 entries.
func Dir(root string) FS { return newDir(root, defaultMaxChanges, defaultMaxEntries, defaultPoll) }

func newDir(root string, maxChanges, maxEntries int, poll time.Duration) *dir {
	return &dir{path: root, maxEntries: maxEntries, poll: poll, log: newChangeLog(maxChanges)}
}

type dir struct {
	path       string
	maxEntries int
	poll       time.Duration
	log        *changeLog

	// mu orders the checks of Write with its renames.
	mu sync.Mutex

	// cmpMu guards walking and next.
	cmpMu sync.Mutex
	// walking is the comparison that runs, and next the one that starts
	// after it, which the callers that came after walking started wait
	// for together.
	walking, next *comparison
	// seen is the directory as Changes saw it last, nil before. Only the
	// comparison that runs uses it.
	seen map[string]Info
}

var (
	_ RangeOpener = (*dir)(nil)
	_ RangeOpener = (*memory)(nil)
)

// comparison is a run of compare, which closes done once err is set.
// cmpMu guards started.
type comparison struct {
	started bool
	done    chan struct{}
	err     error
}

// in runs f with the root of the directory and the host form of p, once
// no parent of p is a symlink. A path through one doesn't exist for the
// methods that read or remove, and fails with ENOTDIR for those that
// create, as in Memory.
func (d *dir) in(op, p string, f func(r hostRoot, name string) error) (err error) {
	if err := checkPath(op, p); err != nil {
		return err
	}
	r, err := openHostRoot(d.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	name := filepath.FromSlash(p)
	if err := checkParents(r, name); err != nil {
		switch op {
		case "stat", "readdir", "open", "remove", "rename":
			return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
		}
		return err
	}
	return f(r, name)
}

// hostRoot is a host directory that the methods of a tree work in, with
// the methods of os.Root, which is the one where openat2 isn't available.
type hostRoot interface {
	Lstat(name string) (fs.FileInfo, error)
	Readlink(name string) (string, error)
	Open(name string) (*os.File, error)
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	Chmod(name string, mode fs.FileMode) error
	Mkdir(name string, perm fs.FileMode) error
	Rename(oldname, newname string) error
	Symlink(oldname, newname string) error
	Remove(name string) error
	RemoveAll(name string) error
	Close() error
}

// checkParents fails with ENOTDIR when a parent of name, from the root
// down, is a symlink or isn't a directory, so that a path through a
// symlink fails as in Memory. Where the root resolves paths with openat2,
// this only words the error; with os.Root, whose methods follow symlinks,
// it is the check, and a symlink that replaces a parent between the check
// and the operation is followed.
func checkParents(r hostRoot, name string) error {
	dir := filepath.Dir(name)
	if dir == "." {
		return nil
	}
	cur := ""
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := r.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return &fs.PathError{Op: "lstat", Path: filepath.ToSlash(cur), Err: errNotDir}
		}
	}
	return nil
}

// infoOf describes the entry at p, which fi describes.
func infoOf(r hostRoot, p string, fi fs.FileInfo) (Info, error) {
	var target string
	if fi.Mode()&fs.ModeSymlink != 0 {
		var err error
		if target, err = r.Readlink(filepath.FromSlash(p)); err != nil {
			return Info{}, err
		}
	}
	return infoFrom(p, fi, target), nil
}

// infoFrom describes the entry at p, which fi describes, a symlink to
// target.
func infoFrom(p string, fi fs.FileInfo, target string) Info {
	mode := fi.Mode() & (fs.ModeType | fs.ModePerm)
	info := Info{Path: p, Mode: mode, Size: fi.Size(), ModTime: fi.ModTime()}
	if mode.IsDir() {
		// The time and size of a directory change with its entries.
		info.Size, info.Version = 0, fmt.Sprintf("d%x.%x", uint32(mode), inode(fi))
		return info
	}
	if mode&fs.ModeSymlink != 0 {
		info.Target = target
	}
	info.Version = fmt.Sprintf("%x.%x.%x.%x", fi.ModTime().UnixNano(), fi.Size(), uint32(mode), inode(fi))
	return info
}

// lstat describes the entry at p. A path under a file doesn't exist, as
// in Memory.
func lstat(r hostRoot, p string) (Info, error) {
	fi, err := r.Lstat(filepath.FromSlash(p))
	if errors.Is(err, syscall.ENOTDIR) {
		return Info{}, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
	}
	if err != nil {
		return Info{}, err
	}
	return infoOf(r, p, fi)
}

func (d *dir) Stat(ctx context.Context, p string) (info Info, err error) {
	err = d.in("stat", p, func(r hostRoot, _ string) error {
		info, err = lstat(r, p)
		return err
	})
	return info, err
}

func (d *dir) ReadDir(ctx context.Context, p string) (out []Info, err error) {
	err = d.in("readdir", p, func(r hostRoot, name string) error {
		out, err = readDir(r, p)
		return err
	})
	return out, err
}

// readDir describes the entries of the directory p, sorted by name,
// leaving out the files that Write fills.
func readDir(r hostRoot, p string) ([]Info, error) {
	fi, err := r.Lstat(filepath.FromSlash(p))
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: errNotDir}
	}
	f, err := openChecked(r, p, func(m fs.FileMode) bool { return m.IsDir() }, errNotDir)
	if err != nil {
		return nil, err
	}
	out, err := readEntries(r, f, p)
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// readEntries describes the entries of the open directory f, at p.
func readEntries(r hostRoot, f *os.File, p string) ([]Info, error) {
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, tempPrefix) {
			continue
		}
		info, err := entryInfo(r, f, p, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

func (d *dir) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	return d.OpenRange(ctx, p, 0, -1)
}

// OpenRange implements [RangeOpener] by seeking the file.
func (d *dir) OpenRange(ctx context.Context, p string, offset, length int64) (rc io.ReadCloser, err error) {
	if offset < 0 {
		return nil, &fs.PathError{Op: "open", Path: p, Err: fmt.Errorf("%w: negative offset", fs.ErrInvalid)}
	}
	err = d.in("open", p, func(r hostRoot, name string) error {
		fi, err := r.Lstat(name)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return &fs.PathError{Op: "open", Path: p, Err: errNotFile}
		}
		f, err := openChecked(r, p, fs.FileMode.IsRegular, errNotFile)
		if err != nil {
			return err
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return errors.Join(err, f.Close())
			}
		}
		rc = f
		if length >= 0 {
			rc = limitedReadCloser{Reader: io.LimitReader(f, length), Closer: f}
		}
		return nil
	})
	return rc, err
}

// OpenPinned implements [PinnedOpener]. It opens the file once and returns
// the descriptor, which keeps the version it opened after the path changes.
func (d *dir) OpenPinned(ctx context.Context, p string) (f PinnedFile, err error) {
	err = d.in("open", p, func(r hostRoot, name string) error {
		fi, err := r.Lstat(name)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return &fs.PathError{Op: "open", Path: p, Err: errNotFile}
		}
		file, err := openChecked(r, p, fs.FileMode.IsRegular, errNotFile)
		if err != nil {
			return err
		}
		ffi, err := file.Stat()
		if err != nil {
			return errors.Join(err, file.Close())
		}
		if !ffi.Mode().IsRegular() {
			return errors.Join(&fs.PathError{Op: "open", Path: p, Err: errNotFile}, file.Close())
		}
		f = file
		return nil
	})
	return f, err
}

// openChecked opens the entry at p and fails with notIs unless is
// reports true of its type. The entry can change after the caller checked
// its type, so the open doesn't wait for a writer of a FIFO or the carrier
// of a device.
func openChecked(r hostRoot, p string, is func(fs.FileMode) bool, notIs error) (*os.File, error) {
	f, err := r.OpenFile(filepath.FromSlash(p), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !is(fi.Mode()) {
		err = &fs.PathError{Op: "open", Path: p, Err: notIs}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (d *dir) Write(ctx context.Context, p string, src io.Reader, mode fs.FileMode, ifVersion string) (info Info, err error) {
	if err := checkEntry("write", p); err != nil {
		return Info{}, err
	}
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	err = d.in("write", p, func(r hostRoot, name string) error {
		if err := mkdirs(r, filepath.Dir(name)); err != nil {
			return err
		}
		tmp, err := fillTemp(r, filepath.Dir(name), src, mode)
		if err != nil {
			return err
		}
		info, err = d.replace(r, p, tmp, ifVersion)
		if err != nil {
			if rerr := r.Remove(tmp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
		return err
	})
	if err == nil {
		d.log.notify()
	}
	return info, err
}

// mkdirs creates the missing directories of name, each with mode 0o755
// whatever the umask, as Memory does.
func mkdirs(r hostRoot, name string) error {
	if name == "." {
		return nil
	}
	fi, err := r.Lstat(name)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		return &fs.PathError{Op: "mkdir", Path: filepath.ToSlash(name), Err: errNotDir}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := mkdirs(r, filepath.Dir(name)); err != nil {
		return err
	}
	if err := r.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return r.Chmod(name, 0o755)
}

// fillTemp writes the contents of src with the permission bits of mode to
// a new file in the directory parent, and returns its name.
func fillTemp(r hostRoot, parent string, src io.Reader, mode fs.FileMode) (name string, err error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	name = filepath.Join(parent, tempPrefix+hex.EncodeToString(b))
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, src)
	if err = errors.Join(err, f.Close()); err == nil {
		err = r.Chmod(name, mode&fs.ModePerm)
	}
	if err != nil {
		return "", errors.Join(err, r.Remove(name))
	}
	return name, nil
}

// replace renames tmp to p if the entry at p matches ifVersion.
func (d *dir) replace(r hostRoot, p, tmp, ifVersion string) (Info, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cur, err := lstat(r, p)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Info{}, err
	}
	switch {
	case exists && cur.Mode.IsDir():
		return Info{}, &fs.PathError{Op: "write", Path: p, Err: errIsDir}
	case ifVersion == IfMissing && exists, ifVersion != "" && ifVersion != IfMissing && (!exists || cur.Version != ifVersion):
		return Info{}, &fs.PathError{Op: "write", Path: p, Err: ErrConflict}
	}
	if err := r.Rename(tmp, filepath.FromSlash(p)); err != nil {
		return Info{}, err
	}
	return lstat(r, p)
}

func (d *dir) Mkdir(ctx context.Context, p string, mode fs.FileMode) error {
	err := d.in("mkdir", p, func(r hostRoot, name string) error {
		fi, err := r.Lstat(name)
		switch {
		case err == nil && fi.IsDir():
			return nil
		case err == nil:
			return &fs.PathError{Op: "mkdir", Path: p, Err: fs.ErrExist}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if err := mkdirs(r, filepath.Dir(name)); err != nil {
			return err
		}
		if err := r.Mkdir(name, mode&fs.ModePerm); err != nil {
			return err
		}
		return r.Chmod(name, mode&fs.ModePerm)
	})
	if err == nil {
		d.log.notify()
	}
	return err
}

func (d *dir) Symlink(ctx context.Context, target, p string) error {
	if err := checkEntry("symlink", p); err != nil {
		return err
	}
	if target == "" || strings.ContainsRune(target, 0) {
		return &fs.PathError{Op: "symlink", Path: p, Err: fmt.Errorf("%w: invalid target %q", fs.ErrInvalid, target)}
	}
	err := d.in("symlink", p, func(r hostRoot, name string) error {
		if _, err := r.Lstat(name); err == nil {
			return &fs.PathError{Op: "symlink", Path: p, Err: fs.ErrExist}
		}
		if err := mkdirs(r, filepath.Dir(name)); err != nil {
			return err
		}
		return r.Symlink(target, name)
	})
	if err == nil {
		d.log.notify()
	}
	return err
}

func (d *dir) Rename(ctx context.Context, from, to string) error {
	if err := checkEntry("rename", from); err != nil {
		return err
	}
	if err := checkEntry("rename", to); err != nil {
		return err
	}
	err := d.in("rename", from, func(r hostRoot, name string) error {
		if _, err := r.Lstat(name); err != nil {
			return err
		}
		if err := checkParents(r, filepath.FromSlash(to)); err != nil {
			return err
		}
		if err := mkdirs(r, filepath.Dir(filepath.FromSlash(to))); err != nil {
			return err
		}
		return r.Rename(name, filepath.FromSlash(to))
	})
	if err == nil {
		d.log.notify()
	}
	return err
}

func (d *dir) Remove(ctx context.Context, p string) error {
	if err := checkEntry("remove", p); err != nil {
		return err
	}
	err := d.in("remove", p, func(r hostRoot, name string) error {
		if _, err := r.Lstat(name); err != nil {
			return err
		}
		return r.RemoveAll(name)
	})
	if err == nil {
		d.log.notify()
	}
	return err
}

func (d *dir) Changes(ctx context.Context, cursor string) ([]Info, string, error) {
	return waitChanges(ctx, d.log, cursor, d.refresh, d.poll)
}

// refresh runs a comparison that starts after it is called. Callers that
// come while one runs share the next one, so that many waiters and a burst
// of writes don't each walk the directory.
func (d *dir) refresh() error {
	d.cmpMu.Lock()
	if d.next == nil {
		d.next = &comparison{done: make(chan struct{})}
	}
	c := d.next
	for !c.started && d.walking != nil {
		cur := d.walking
		d.cmpMu.Unlock()
		<-cur.done
		d.cmpMu.Lock()
	}
	if c.started {
		d.cmpMu.Unlock()
		<-c.done
		return c.err
	}
	c.started = true
	d.walking, d.next = c, nil
	d.cmpMu.Unlock()
	c.err = d.compare()
	d.cmpMu.Lock()
	d.walking = nil
	d.cmpMu.Unlock()
	close(c.done)
	return c.err
}

// compare adds the differences between the directory and what it was the
// last time to the feed. The first time, it only looks. Only refresh runs
// it, one at a time.
func (d *dir) compare() error {
	return d.in("changes", ".", func(r hostRoot, _ string) error {
		now := map[string]Info{}
		if err := d.walk(r, ".", now); err != nil {
			return err
		}
		if d.seen == nil {
			d.seen = now
			return nil
		}
		var changes []Info
		for _, p := range slices.Backward(slices.Sorted(maps.Keys(d.seen))) {
			if _, ok := now[p]; !ok {
				changes = append(changes, Info{Path: p, Removed: true})
			}
		}
		for _, p := range slices.Sorted(maps.Keys(now)) {
			if old, ok := d.seen[p]; !ok || old.Version != now[p].Version {
				changes = append(changes, now[p])
			}
		}
		d.seen = now
		d.log.add(changes...)
		return nil
	})
}

// walk adds the entries under the directory p to into. A directory below
// the root that goes while it looks, which Remove and Rename don't wait
// for, has no entries; the next comparison sees it gone.
func (d *dir) walk(r hostRoot, p string, into map[string]Info) error {
	entries, err := readDir(r, p)
	if p != "." && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotDir)) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if len(into) >= d.maxEntries {
			return fmt.Errorf("%w: more than %d", ErrTooManyEntries, d.maxEntries)
		}
		into[e.Path] = e
		if e.Mode.IsDir() {
			if err := d.walk(r, e.Path, into); err != nil {
				return err
			}
		}
	}
	return nil
}
