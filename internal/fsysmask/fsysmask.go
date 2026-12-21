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

// Package fsysmask lays the masks of a sandbox over an fsys tree that the
// sandbox shows live, as the bind mounts of a container lay them over a
// host directory: files shown with other contents, directories private to
// the sandbox, names hidden at any depth, and a read-only view. Paths
// through a symlink, and symlinks that lead to a masked path, are refused,
// so that a tree that follows symlinks doesn't take a path past the masks.
package fsysmask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-serve/core/fsys"
)

// Rules are the masks of a tree.
type Rules struct {
	// ReadOnly refuses every change outside the Private directories.
	ReadOnly bool
	// Files are the paths of files whose contents the tree shows in place
	// of their own, read-only, where the tree has an entry. Creating,
	// changing or removing them fails.
	Files map[string][]byte
	// Private are the paths of directories that start empty and keep
	// what the sandbox writes there to themselves. They always appear.
	Private []string
	// PrivateTree keeps the Private directories, each at its own path. A
	// tree in memory that holds 1 GiB in 200,000 entries if nil.
	PrivateTree fsys.FS
	// PrivateFiles are what New writes into the Private directories, by
	// their path in the tree: files with their contents, and directories,
	// whose paths end with a slash.
	PrivateFiles map[string][]byte
	// Hidden reports the names hidden at any depth: they don't appear,
	// can't be created, and a directory that holds one can't be removed.
	Hidden func(name string) bool
}

// maxScan bounds the entries that a removal or a rename of a directory
// looks through for masked ones.
const maxScan = 200_000

// defaultPrivateLimits bound the default PrivateTree.
var defaultPrivateLimits = fsys.MemoryLimits{MaxBytes: 1 << 30, MaxEntries: 200_000}

// New returns tree with the masks of r.
func New(tree fsys.FS, r Rules) fsys.FS {
	m := &masked{tree: tree, rules: r, private: r.Private, privateTree: r.PrivateTree, created: time.Now()}
	if m.privateTree == nil && len(m.private) > 0 {
		m.privateTree = fsys.MemoryWithLimits(defaultPrivateLimits)
	}
	for p, data := range r.PrivateFiles {
		name, isDir := strings.CutSuffix(p, "/")
		if m.classify(name).kind != private {
			continue
		}
		var err error
		if isDir {
			err = m.privateTree.Mkdir(context.Background(), name, 0o755)
		} else {
			_, err = m.privateTree.Write(context.Background(), name, bytes.NewReader(data), 0o644, "")
		}
		if err != nil {
			slog.Warn("writing into a private folder of a live workspace", "path", p, "err", err)
		}
	}
	return m
}

type masked struct {
	tree        fsys.FS
	rules       Rules
	private     []string
	privateTree fsys.FS
	created     time.Time
}

var (
	_ fsys.FS           = (*masked)(nil)
	_ fsys.RangeOpener  = (*masked)(nil)
	_ fsys.PinnedOpener = (*masked)(nil)
)

// kind is what a path of the tree is under the masks.
type kind int

const (
	plain kind = iota
	hidden
	fixed
	privateRoot
	private
)

// place is where a path of the tree is under the masks: its kind and, in
// a Private directory, the directory.
type place struct {
	kind kind
	root string
}

func (m *masked) classify(p string) place {
	if m.rules.Hidden != nil && p != "." {
		for name := range strings.SplitSeq(p, "/") {
			if m.rules.Hidden(name) {
				return place{kind: hidden}
			}
		}
	}
	for _, root := range m.private {
		if p == root {
			return place{kind: privateRoot, root: root}
		}
		if strings.HasPrefix(p, root+"/") {
			return place{kind: private, root: root}
		}
	}
	if _, ok := m.rules.Files[p]; ok {
		return place{kind: fixed}
	}
	return place{kind: plain}
}

func notExist(op, p string) error { return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist} }

func denied(op, p, why string) error {
	return &fs.PathError{Op: op, Path: p, Err: fmt.Errorf("%w: %s", fs.ErrPermission, why)}
}

// refuseChange returns the error of a change of p of kind k, or nil.
func (m *masked) refuseChange(op, p string, k kind) error {
	switch k {
	case hidden:
		return denied(op, p, "the sandbox hides this name")
	case fixed:
		return denied(op, p, "the sandbox masks this file")
	case privateRoot:
		return denied(op, p, "the sandbox keeps this directory")
	case plain:
		if m.rules.ReadOnly {
			return denied(op, p, "the workspace is read-only")
		}
	}
	return nil
}

// checkParents refuses p when a parent of it in the tree is a symlink, so
// that a tree that follows symlinks doesn't take p past the masks. A path
// in a Private directory is in a tree of the mask, which doesn't follow.
func (m *masked) checkParents(ctx context.Context, op, p string, k kind) error {
	if k != plain && k != fixed {
		return nil
	}
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		info, err := m.tree.Stat(ctx, dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode&fs.ModeSymlink != 0 {
			return denied(op, p, "the path goes through the symlink "+dir)
		}
	}
	return nil
}

// checkTarget refuses a symlink at p to target when target, from the
// directory of p, is masked. An absolute target, or one out of the tree,
// is resolved where the tree is mounted, through the masks.
func (m *masked) checkTarget(op, p, target string) error {
	if path.IsAbs(target) {
		return nil
	}
	resolved := path.Join(path.Dir(p), target)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return nil
	}
	if k := m.classify(resolved).kind; k != plain {
		return denied(op, p, "the symlink leads to "+resolved+", which the sandbox hides or masks")
	}
	return nil
}

// checkLinkAt refuses a symlink at p when p is a parent of a masked file
// or a Private directory, which would then lead where the symlink does.
func (m *masked) checkLinkAt(op, p string) error {
	for _, q := range m.private {
		if strings.HasPrefix(q, p+"/") {
			return denied(op, p, "the sandbox masks "+q+", under this path")
		}
	}
	for q := range m.rules.Files {
		if strings.HasPrefix(q, p+"/") {
			return denied(op, p, "the sandbox masks "+q+", under this path")
		}
	}
	return nil
}

func (m *masked) rootInfo(p string) fsys.Info {
	return fsys.Info{Path: p, Mode: fs.ModeDir | 0o755, ModTime: m.created, Version: "private"}
}

// fixedInfo describes the file at p, which the tree describes as info.
func (m *masked) fixedInfo(info fsys.Info) fsys.Info {
	data := m.rules.Files[info.Path]
	return fsys.Info{Path: info.Path, Mode: 0o444, Size: int64(len(data)), ModTime: info.ModTime, Version: "masked"}
}

func (m *masked) Stat(ctx context.Context, p string) (fsys.Info, error) {
	pl := m.classify(p)
	if err := m.checkParents(ctx, "stat", p, pl.kind); err != nil {
		return fsys.Info{}, err
	}
	switch pl.kind {
	case hidden:
		return fsys.Info{}, notExist("stat", p)
	case privateRoot:
		return m.rootInfo(p), nil
	case private:
		return m.privateTree.Stat(ctx, p)
	}
	info, err := m.tree.Stat(ctx, p)
	if err != nil || pl.kind != fixed {
		return info, err
	}
	return m.fixedInfo(info), nil
}

func (m *masked) ReadDir(ctx context.Context, p string) ([]fsys.Info, error) {
	pl := m.classify(p)
	if err := m.checkParents(ctx, "readdir", p, pl.kind); err != nil {
		return nil, err
	}
	switch pl.kind {
	case hidden:
		return nil, notExist("readdir", p)
	case privateRoot:
		infos, err := m.privateTree.ReadDir(ctx, p)
		if errors.Is(err, fs.ErrNotExist) {
			return []fsys.Info{}, nil
		}
		return infos, err
	case private:
		return m.privateTree.ReadDir(ctx, p)
	case fixed:
		return nil, &fs.PathError{Op: "readdir", Path: p, Err: syscall.ENOTDIR}
	}
	infos, err := m.tree.ReadDir(ctx, p)
	if err != nil {
		return nil, err
	}
	out := infos[:0]
	for _, info := range infos {
		switch m.classify(info.Path).kind {
		case hidden, privateRoot:
			continue
		case fixed:
			info = m.fixedInfo(info)
		}
		out = append(out, info)
	}
	for _, root := range m.private {
		if path.Dir(root) == p {
			out = append(out, m.rootInfo(root))
		}
	}
	slices.SortFunc(out, func(a, b fsys.Info) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func (m *masked) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	return m.OpenRange(ctx, p, 0, -1)
}

// OpenRange implements [fsys.RangeOpener].
func (m *masked) OpenRange(ctx context.Context, p string, offset, length int64) (io.ReadCloser, error) {
	pl := m.classify(p)
	if err := m.checkParents(ctx, "open", p, pl.kind); err != nil {
		return nil, err
	}
	switch pl.kind {
	case hidden:
		return nil, notExist("open", p)
	case privateRoot:
		return nil, &fs.PathError{Op: "open", Path: p, Err: syscall.EISDIR}
	case private:
		return fsys.OpenRange(ctx, m.privateTree, p, offset, length)
	case fixed:
		if offset < 0 {
			return nil, &fs.PathError{Op: "open", Path: p, Err: fmt.Errorf("%w: negative offset", fs.ErrInvalid)}
		}
		if _, err := m.tree.Stat(ctx, p); err != nil {
			return nil, err
		}
		data := m.rules.Files[p]
		data = data[min(offset, int64(len(data))):]
		if length >= 0 {
			data = data[:min(length, int64(len(data)))]
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return fsys.OpenRange(ctx, m.tree, p, offset, length)
}

// OpenPinned implements [fsys.PinnedOpener].
func (m *masked) OpenPinned(ctx context.Context, p string) (fsys.PinnedFile, error) {
	pl := m.classify(p)
	if err := m.checkParents(ctx, "open", p, pl.kind); err != nil {
		return nil, err
	}
	switch pl.kind {
	case hidden:
		return nil, notExist("open", p)
	case privateRoot:
		return nil, &fs.PathError{Op: "open", Path: p, Err: syscall.EISDIR}
	case private:
		return fsys.OpenPinned(ctx, m.privateTree, p)
	case fixed:
		if _, err := m.tree.Stat(ctx, p); err != nil {
			return nil, err
		}
		return bytesPinned{bytes.NewReader(m.rules.Files[p])}, nil
	}
	return fsys.OpenPinned(ctx, m.tree, p)
}

type bytesPinned struct {
	*bytes.Reader
}

func (bytesPinned) Close() error { return nil }

func (m *masked) Write(ctx context.Context, p string, r io.Reader, mode fs.FileMode, ifVersion string) (fsys.Info, error) {
	pl := m.classify(p)
	if err := m.refuseChange("write", p, pl.kind); err != nil {
		return fsys.Info{}, err
	}
	if err := m.checkParents(ctx, "write", p, pl.kind); err != nil {
		return fsys.Info{}, err
	}
	if pl.kind == private {
		return m.privateTree.Write(ctx, p, r, mode, ifVersion)
	}
	return m.tree.Write(ctx, p, r, mode, ifVersion)
}

func (m *masked) Mkdir(ctx context.Context, p string, mode fs.FileMode) error {
	pl := m.classify(p)
	if pl.kind == privateRoot {
		return nil
	}
	if err := m.refuseChange("mkdir", p, pl.kind); err != nil {
		return err
	}
	if err := m.checkParents(ctx, "mkdir", p, pl.kind); err != nil {
		return err
	}
	if pl.kind == private {
		return m.privateTree.Mkdir(ctx, p, mode)
	}
	return m.tree.Mkdir(ctx, p, mode)
}

func (m *masked) Symlink(ctx context.Context, target, p string) error {
	pl := m.classify(p)
	if err := m.refuseChange("symlink", p, pl.kind); err != nil {
		return err
	}
	if err := m.checkTarget("symlink", p, target); err != nil {
		return err
	}
	if err := m.checkLinkAt("symlink", p); err != nil {
		return err
	}
	if err := m.checkParents(ctx, "symlink", p, pl.kind); err != nil {
		return err
	}
	if pl.kind == private {
		return m.privateTree.Symlink(ctx, target, p)
	}
	return m.tree.Symlink(ctx, target, p)
}

func (m *masked) Rename(ctx context.Context, from, to string) error {
	src, dst := m.classify(from), m.classify(to)
	if src.kind == hidden {
		return notExist("rename", from)
	}
	if err := m.refuseChange("rename", from, src.kind); err != nil {
		return err
	}
	if err := m.refuseChange("rename", to, dst.kind); err != nil {
		return err
	}
	if err := m.checkParents(ctx, "rename", from, src.kind); err != nil {
		return err
	}
	if err := m.checkParents(ctx, "rename", to, dst.kind); err != nil {
		return err
	}
	switch {
	case src.kind == private && dst.kind == private && src.root == dst.root:
		return m.privateTree.Rename(ctx, from, to)
	case src.kind == private || dst.kind == private:
		return &fs.PathError{Op: "rename", Path: from, Err: syscall.EXDEV}
	}
	if err := m.checkMovable(ctx, from, to); err != nil {
		return err
	}
	return m.tree.Rename(ctx, from, to)
}

// checkMovable refuses the rename of from to to when an entry under from
// is hidden or masked, would be at to, or is a symlink that would lead to
// such an entry from its new directory.
func (m *masked) checkMovable(ctx context.Context, from, to string) error {
	info, err := m.tree.Stat(ctx, from)
	if err != nil {
		return err
	}
	queue, seen := []fsys.Info{info}, 0
	for len(queue) > 0 {
		info := queue[0]
		queue = queue[1:]
		dst := to + strings.TrimPrefix(info.Path, from)
		if info.Path != from && m.classify(info.Path).kind != plain {
			return denied("rename", from, "it holds an entry that the sandbox hides or masks")
		}
		if m.classify(dst).kind != plain {
			return denied("rename", from, "it would move an entry to "+dst+", which the sandbox hides or masks")
		}
		if info.Mode&fs.ModeSymlink != 0 {
			// A relative symlink leads elsewhere from another directory.
			if err := m.checkTarget("rename", dst, info.Target); err != nil {
				return err
			}
			if err := m.checkLinkAt("rename", dst); err != nil {
				return err
			}
		}
		if !info.Mode.IsDir() {
			continue
		}
		infos, err := m.tree.ReadDir(ctx, info.Path)
		if err != nil {
			return err
		}
		if seen += len(infos); seen > maxScan {
			return denied("rename", from, fmt.Sprintf("it holds more than %d entries to check for masked ones", maxScan))
		}
		queue = append(queue, infos...)
	}
	return nil
}

func (m *masked) Remove(ctx context.Context, p string) error {
	pl := m.classify(p)
	if pl.kind == hidden {
		return notExist("remove", p)
	}
	if err := m.refuseChange("remove", p, pl.kind); err != nil {
		return err
	}
	if err := m.checkParents(ctx, "remove", p, pl.kind); err != nil {
		return err
	}
	if pl.kind == private {
		return m.privateTree.Remove(ctx, p)
	}
	if err := m.checkRemovable(ctx, p); err != nil {
		return err
	}
	return m.tree.Remove(ctx, p)
}

// checkRemovable refuses the removal of a directory that holds a hidden
// entry, a masked file or a Private directory, which the removal would
// take with it.
func (m *masked) checkRemovable(ctx context.Context, p string) error {
	if m.rules.Hidden == nil && len(m.rules.Files) == 0 && len(m.private) == 0 {
		return nil
	}
	info, err := m.tree.Stat(ctx, p)
	if err != nil || !info.Mode.IsDir() {
		return err
	}
	queue, seen := []string{p}, 0
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		infos, err := m.tree.ReadDir(ctx, dir)
		if err != nil {
			return err
		}
		for _, info := range infos {
			if seen++; seen > maxScan {
				return denied("remove", p, fmt.Sprintf("it holds more than %d entries to check for hidden ones", maxScan))
			}
			switch k := m.classify(info.Path).kind; {
			case k == hidden || k == fixed || k == privateRoot:
				return denied("remove", p, "it holds an entry that the sandbox hides or masks")
			case info.Mode.IsDir():
				queue = append(queue, info.Path)
			}
		}
	}
	return nil
}

// Changes waits past the changes that it leaves out, as the tree waits
// when nothing changed.
func (m *masked) Changes(ctx context.Context, cursor string) ([]fsys.Info, string, error) {
	for {
		changes, next, err := m.tree.Changes(ctx, cursor)
		out := changes[:0]
		for _, c := range changes {
			switch m.classify(c.Path).kind {
			case plain:
				out = append(out, c)
			case fixed:
				if !c.Removed {
					c = m.fixedInfo(c)
				}
				out = append(out, c)
			}
		}
		if err != nil || len(out) > 0 || len(changes) == 0 || cursor == "" || ctx.Err() != nil {
			return out, next, err
		}
		cursor = next
	}
}
