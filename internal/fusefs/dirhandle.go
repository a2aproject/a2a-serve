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

//go:build linux

package fusefs

import (
	"context"
	"strings"
	"sync"
	"syscall"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/a2aproject/a2a-serve/core/fsys"
)

// dirHandle is an open directory. It lists the directory once, and answers
// the lookups of READDIRPLUS with what the listing describes, so that a
// listing takes one request to the tree.
type dirHandle struct {
	n *node

	mu      sync.Mutex
	entries []fsys.Info
	loaded  bool
	next    int
}

var (
	_ gofs.FileReaddirenter = (*dirHandle)(nil)
	_ gofs.FileSeekdirer    = (*dirHandle)(nil)
	_ gofs.FileLookuper     = (*dirHandle)(nil)
	_ gofs.FileReleasedirer = (*dirHandle)(nil)
)

func (n *node) OpendirHandle(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	return &dirHandle{n: n}, 0, 0
}

func (d *dirHandle) loadLocked(ctx context.Context) syscall.Errno {
	if d.loaded {
		return 0
	}
	p, ok := d.n.path()
	if !ok {
		return syscall.ENOENT
	}
	infos, err := d.n.m.tree.ReadDir(ctx, p)
	if err != nil {
		return errno(err)
	}
	d.entries, d.loaded = infos, true
	return 0
}

func (d *dirHandle) Readdirent(ctx context.Context) (*fuse.DirEntry, syscall.Errno) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.loadLocked(ctx); e != 0 {
		return nil, e
	}
	if d.next >= len(d.entries) {
		return nil, 0
	}
	info := d.entries[d.next]
	d.next++
	return &fuse.DirEntry{Name: baseName(info.Path), Mode: typeBits(info.Mode), Off: uint64(d.next)}, 0
}

func (d *dirHandle) Seekdir(ctx context.Context, off uint64) syscall.Errno {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.loadLocked(ctx); e != 0 {
		return e
	}
	if off > uint64(len(d.entries)) {
		return syscall.EINVAL
	}
	d.next = int(off)
	return 0
}

// Lookup describes the entry that Readdirent returned last, which go-fuse
// passes, and asks the tree about any other name.
func (d *dirHandle) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	d.mu.Lock()
	var info fsys.Info
	found := false
	if d.next > 0 && d.next <= len(d.entries) && baseName(d.entries[d.next-1].Path) == name {
		info, found = d.entries[d.next-1], true
	}
	d.mu.Unlock()
	if !found {
		return d.n.Lookup(ctx, name, out)
	}
	ch := d.n.inode(ctx, name, info, out)
	ch.Operations().(*node).sizeOverride(&out.Attr)
	return ch, 0
}

func (d *dirHandle) Releasedir(ctx context.Context, flags uint32) {}

// baseName returns the last element of the path p.
func baseName(p string) string {
	return p[strings.LastIndexByte(p, '/')+1:]
}
