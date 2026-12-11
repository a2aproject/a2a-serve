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
	"io/fs"
	"os"
	"path"
	"time"

	"golang.org/x/sys/unix"
)

// entryInfo describes the entry name of the directory f, at p, with
// fstatat and readlinkat on f, which don't resolve a path from the root
// for every entry.
func entryInfo(_ hostRoot, f *os.File, p, name string) (Info, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return Info{}, err
	}
	var st unix.Stat_t
	var target string
	var opErr error
	err = rc.Control(func(fd uintptr) {
		if opErr = unix.Fstatat(int(fd), name, &st, unix.AT_SYMLINK_NOFOLLOW); opErr != nil {
			return
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			return
		}
		buf := make([]byte, maxSymlinkTarget)
		n, err := unix.Readlinkat(int(fd), name, buf)
		opErr, target = err, string(buf[:max(n, 0)])
	})
	if err == nil {
		err = opErr
	}
	p = path.Join(p, name)
	if err != nil {
		return Info{}, &fs.PathError{Op: "stat", Path: p, Err: err}
	}
	return infoFrom(p, statInfo{name: name, st: st}, target), nil
}

// statInfo is the fs.FileInfo of what fstatat returned.
type statInfo struct {
	name string
	st   unix.Stat_t
}

func (s statInfo) Name() string       { return s.name }
func (s statInfo) Size() int64        { return s.st.Size }
func (s statInfo) ModTime() time.Time { return time.Unix(s.st.Mtim.Unix()) }
func (s statInfo) IsDir() bool        { return s.Mode().IsDir() }
func (s statInfo) Sys() any           { return &s.st }

func (s statInfo) Mode() fs.FileMode {
	mode := fs.FileMode(s.st.Mode) & fs.ModePerm
	switch s.st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	default:
		mode |= fs.ModeIrregular
	}
	return mode
}
