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

package sandboxrt

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxKillRounds bounds the scans of Kill, which go on while they find
// processes, since a process can start another one during a scan.
const maxKillRounds = 5

// environWait bounds the wait of a scan for processes with an empty
// environment to show one, as a process that starts a program does.
const environWait = 250 * time.Millisecond

// startWait bounds the scans of Kill for processes that stay in exec past
// environWait, as they can on a loaded host. Such a process can be one of
// the mark, so Kill scans again until it shows its environment.
const startWait = 5 * time.Second

// hostKiller kills the processes with a mark on this host.
var hostKiller = newKiller(markScan{proc: "/proc", environWait: environWait}.find, killProcess, startWait)

// Kill kills the processes with the mark that still run.
func (m ProcessMark) Kill() error {
	return hostKiller.kill(append([]byte(m.Env()), 0))
}

func killProcess(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// killer runs kills in scans that they share: a kill that starts while a
// scan runs joins the next one. Each scan reads every process on the host,
// so the agent processes of a stopping server scan once a round together.
type killer struct {
	find      func(envs [][]byte) (pids [][]int, starting []error, err error)
	signal    func(pid int) error
	startWait time.Duration

	mu sync.Mutex
	// pending are the kills for the next scan, and scanning is set while a
	// goroutine runs the scans.
	pending  []*markKill
	scanning bool
}

// markKill is a kill of the processes whose environment holds env,
// NUL-terminated.
type markKill struct {
	env []byte
	// rounds counts the scans that found processes.
	rounds        int
	startDeadline time.Time
	done          chan error
}

// newKiller returns a killer that scans with find and kills with signal.
// A kill scans for up to startWait while processes are starting.
func newKiller(find func(envs [][]byte) ([][]int, []error, error), signal func(pid int) error, startWait time.Duration) *killer {
	return &killer{find: find, signal: signal, startWait: startWait}
}

// kill kills the processes whose environment holds env, NUL-terminated.
func (k *killer) kill(env []byte) error {
	mk := &markKill{env: env, startDeadline: time.Now().Add(k.startWait), done: make(chan error, 1)}
	k.mu.Lock()
	k.pending = append(k.pending, mk)
	start := !k.scanning
	k.scanning = true
	k.mu.Unlock()
	if start {
		go k.run()
	}
	return <-mk.done
}

// run scans for the pending kills until none is left.
func (k *killer) run() {
	for {
		k.mu.Lock()
		kills := k.pending
		k.pending = nil
		if len(kills) == 0 {
			k.scanning = false
			k.mu.Unlock()
			return
		}
		k.mu.Unlock()
		left := k.scan(kills)
		k.mu.Lock()
		k.pending = append(left, k.pending...)
		k.mu.Unlock()
	}
}

// scan runs one scan for kills, ends the kills that it finishes and returns
// the others. A kill goes on while it finds processes, since a process can
// start another one during a scan, and while processes are starting.
func (k *killer) scan(kills []*markKill) []*markKill {
	envs := make([][]byte, len(kills))
	for i, mk := range kills {
		envs[i] = mk.env
	}
	pids, starting, err := k.find(envs)
	if err != nil {
		for _, mk := range kills {
			mk.done <- err
		}
		return nil
	}
	var left []*markKill
	for i, mk := range kills {
		if err := k.signalAll(pids[i]); err != nil {
			mk.done <- err
			continue
		}
		if len(pids[i]) > 0 {
			mk.rounds++
		}
		switch {
		case len(pids[i]) > 0 && mk.rounds < maxKillRounds:
			left = append(left, mk)
		case len(pids[i]) == 0 && len(starting) > 0 && time.Now().Before(mk.startDeadline):
			left = append(left, mk)
		default:
			mk.done <- errors.Join(starting...)
		}
	}
	return left
}

func (k *killer) signalAll(pids []int) error {
	for _, pid := range pids {
		if err := k.signal(pid); err != nil {
			return err
		}
	}
	return nil
}

// markScan finds the processes of a /proc tree whose environment holds a
// mark.
type markScan struct {
	proc        string
	environWait time.Duration
}

// find returns the processes whose environment holds each of envs,
// NUL-terminated, and an error for each process that didn't show its
// environment in time. Processes of other users can't be read, and those
// that exit during the scan are gone, so both are skipped.
func (s markScan) find(envs [][]byte) (pids [][]int, starting []error, err error) {
	entries, err := os.ReadDir(s.proc)
	if err != nil {
		return nil, nil, err
	}
	pids = make([][]int, len(envs))
	inner := make([][]byte, len(envs))
	for i, env := range envs {
		inner[i] = append([]byte{0}, env...)
	}
	deadline := time.Now().Add(s.environWait)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		data, err := environ(s.proc, pid, deadline)
		if errors.Is(err, errStarting) {
			starting = append(starting, err)
			continue
		}
		if err != nil {
			continue
		}
		for i, env := range envs {
			if bytes.HasPrefix(data, env) || bytes.Contains(data, inner[i]) {
				pids[i] = append(pids[i], pid)
			}
		}
	}
	return pids, starting, nil
}

var errStarting = errors.New("process is still starting a program")

// environ returns the environment of a process in the proc tree. A process
// that starts a program shows an empty environment until the kernel has
// copied it to the program's stack, which can happen after its parent
// learns that the program started. So environ waits until deadline for a
// live process to show one, and then takes the environment as it reads
// once the kernel has set its address.
func environ(proc string, pid int, deadline time.Time) ([]byte, error) {
	dir := proc + "/" + strconv.Itoa(pid)
	for {
		data, err := os.ReadFile(dir + "/environ")
		if err != nil || len(data) > 0 {
			return data, err
		}
		live, envSet, err := procStat(dir)
		if err != nil || !live {
			return nil, err
		}
		if time.Now().After(deadline) {
			if !envSet {
				return nil, fmt.Errorf("process %d: %w", pid, errStarting)
			}
			// The kernel may have set the environment since the read above.
			return os.ReadFile(dir + "/environ")
		}
		time.Sleep(time.Millisecond)
	}
}

// pfKthread is the flag of kernel threads in /proc/PID/stat.
const pfKthread = 0x00200000

// procStat reports whether the process of a /proc directory is live, which
// zombies and kernel threads aren't, and whether the kernel has set the
// address of its environment.
func procStat(dir string) (live, envSet bool, err error) {
	data, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return false, false, err
	}
	// The command name in parentheses can hold any character.
	i := bytes.LastIndex(data, []byte(") "))
	if i < 0 {
		return false, false, fmt.Errorf("parsing %s/stat: no command name", dir)
	}
	// Fields from the state (field 3) to env_end (field 51).
	fields := strings.Fields(string(data[i+2:]))
	if len(fields) < 49 {
		return false, false, fmt.Errorf("parsing %s/stat: %d fields", dir, len(fields)+2)
	}
	if state := fields[0]; state == "Z" || state == "X" {
		return false, false, nil
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return false, false, fmt.Errorf("parsing the flags in %s/stat: %w", dir, err)
	}
	return flags&pfKthread == 0, fields[48] != "0", nil
}
