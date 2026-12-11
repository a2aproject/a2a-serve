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

package agentprofile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt"
)

// opencodePluginLock is a package-lock.json that lists the plugin package
// opencode installs into each of its configuration folders at start. In a
// folder with this lock and a node_modules folder, opencode skips the
// install, which otherwise takes minutes of CPU on every start of a
// container.
const opencodePluginLock = `{"lockfileVersion": 3, "requires": true, "packages": {"": {"dependencies": {"@opencode-ai/plugin": "*"}}}}` + "\n"

const (
	npmLockFile = "package-lock.json"
	npmModules  = "node_modules"
	// opencodeLockMask is the name of the host file, next to the
	// configuration mask, that holds [opencodePluginLock].
	opencodeLockMask = "opencode-package-lock.json"
)

// opencodeHomeDirs are the configuration folders of opencode in its home.
var opencodeHomeDirs = []string{filepath.Join(".config", "opencode"), ".opencode"}

// opencodeScratchMasks returns the masks that show the scratch .opencode
// folders among scratch with the plugin lock and an empty node_modules, so
// that opencode doesn't install the plugin package into them. lock is the
// host file that holds the lock.
func opencodeScratchMasks(scratch []string, lock string) ([]sandboxrt.Mask, error) {
	var masks []sandboxrt.Mask
	for _, dst := range scratch {
		if filepath.Base(dst) != ".opencode" {
			continue
		}
		masks = append(masks,
			sandboxrt.Mask{Src: lock, Dst: filepath.Join(dst, npmLockFile)},
			sandboxrt.Mask{Dst: filepath.Join(dst, npmModules)},
		)
	}
	if len(masks) == 0 {
		return nil, nil
	}
	if err := fsutil.WriteAtomic(lock, []byte(opencodePluginLock), 0o644); err != nil {
		return nil, fmt.Errorf("writing %s: %w", lock, err)
	}
	return masks, nil
}

// isOpencode reports whether p is opencode, with or without a command of
// its own.
func isOpencode(p Profile) bool {
	if c, ok := p.(custom); ok && c.base != nil {
		p = c.base
	}
	_, ok := p.(opencode)
	return ok
}

// seedOpencodeHome gives the configuration folders of opencode in home the
// plugin lock and a node_modules folder where they lack a lock, so that
// opencode doesn't install the plugin package there. Only the harness
// image has the package, where the plugins and tools of the home import it
// from. Without the image (harnessImage false), it removes the lock it
// wrote and the node_modules folder while empty, so that opencode installs
// the package again. Like [writeJSONIfMissing], it refuses symlinks that
// lead out of home.
func seedOpencodeHome(home string, harnessImage bool) (err error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	for _, dir := range opencodeHomeDirs {
		if fi, err := root.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		lock, modules := filepath.Join(dir, npmLockFile), filepath.Join(dir, npmModules)
		if !harnessImage {
			if err := unseedOpencodeDir(root, lock, modules); err != nil {
				return err
			}
			continue
		}
		if _, err := root.Lstat(lock); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(modules, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := fsutil.WriteRegular(root, lock, []byte(opencodePluginLock), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// unseedOpencodeDir removes the lock that [seedOpencodeHome] wrote, and
// then the modules folder unless opencode or the user put packages there.
func unseedOpencodeDir(root *os.Root, lock, modules string) error {
	f, err := fsutil.OpenRegular(root, lock)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, fsutil.ErrNotRegular) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(opencodePluginLock))+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if string(data) != opencodePluginLock {
		return nil
	}
	if err := root.Remove(lock); err != nil {
		return err
	}
	err = root.Remove(modules)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return nil
	}
	return err
}
