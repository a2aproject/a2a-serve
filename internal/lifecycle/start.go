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

// Package lifecycle starts, stops and restarts a server, in the
// foreground, in the background or as a user service, and follows its log.
package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/agentsrv"
	"github.com/a2aproject/a2a-serve/internal/clierr"
	"github.com/a2aproject/a2a-serve/internal/controlapi"
	"github.com/a2aproject/a2a-serve/internal/credstore"
	"github.com/a2aproject/a2a-serve/internal/doctor"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/googleauth"
	"github.com/a2aproject/a2a-serve/internal/logfile"
	"github.com/a2aproject/a2a-serve/internal/service"
)

// maxLogSize is the size at which the server log is rotated.
const maxLogSize = logfile.DefaultLimit

// Mode is how [Start] runs the agent.
type Mode int

const (
	// Foreground runs the agent until the context of [Start] ends.
	Foreground Mode = iota
	// Detached starts the agent detached from the terminal.
	Detached
	// Service installs and starts the agent as a user service.
	Service
)

// StartOptions configure [Start].
type StartOptions struct {
	Mode Mode
	// Out receives progress, including the output of pulling or building
	// the harness image.
	Out io.Writer
	// Quiet keeps the image output in the log only.
	Quiet bool
	// Verbose also writes logs and the harness's stderr to stderr in the
	// foreground.
	Verbose bool
	// Credentials, if set, receives an owner token for the local URL in the
	// foreground.
	Credentials *credstore.Store
	// Ready, if set, is called once the agent serves in the foreground.
	Ready func()
	// Services is the service manager, which a start as a service needs.
	Services ServiceManager
	// BusyWait is how long a start waits for a server that is starting or
	// stopping. Zero means 2 minutes.
	BusyWait time.Duration
}

// Start runs the agent of dir. In the foreground it runs until ctx ends;
// detached or as a service it returns once the agent serves. An agent which
// already serves is left running. As a service, an agent which already
// serves without one fails [CheckServiceStart].
func Start(ctx context.Context, dir agentdir.Dir, opts StartOptions) error {
	if opts.Mode == Foreground {
		return foreground(ctx, dir, opts)
	}
	return background(ctx, dir, opts)
}

// foreground logs to state/server.log, and also to stderr when verbose.
func foreground(ctx context.Context, dir agentdir.Dir, opts StartOptions) error {
	cfg, err := dir.LoadConfig()
	if err != nil {
		return err
	}
	secrets, err := dir.LoadSecrets()
	if err != nil {
		return err
	}
	if err := dir.CheckConfig(cfg, secrets); err != nil {
		return err
	}
	if err := dir.Init(); err != nil {
		return err
	}
	// A second start must stop before it touches the running agent's log.
	// One whose agent serves succeeds, as a detached start does.
	st, err := settle(ctx, dir, cmp.Or(opts.BusyWait, busyWait))
	if err != nil {
		return err
	}
	if st != nil {
		return reportRunning(dir, cfg, st, opts.Out)
	}
	if err := logfile.Rotate(dir.LogPath(), maxLogSize, os.Stdout, os.Stderr); err != nil {
		return err
	}
	logFile, err := logfile.Open(dir.LogPath(), maxLogSize, os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	defer func() {
		if err := logFile.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "closing log: %v\n", err)
		}
	}()
	var logOut io.Writer = logFile
	level := slog.LevelInfo
	if opts.Verbose {
		logOut = io.MultiWriter(logFile, os.Stderr)
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: level})))
	slog.Info("starting the server", "name", cfg.Name, "agent", cfg.Harness, "dir", dir.Root)
	srvOpts := agentsrv.Options{Dir: dir, Config: cfg, Secrets: secrets, Out: opts.Out, HarnessLog: logOut, ImageProgress: opts.Out, Credentials: opts.Credentials, SetupProblems: doctor.SetupProblems, SharedGoogleClientID: googleauth.SharedClientID}
	if opts.Quiet {
		lw := &logLines{msg: "agent image"}
		defer lw.flush()
		srvOpts.ImageProgress = lw
	}
	srvOpts.Ready = func(*agentsrv.Server) {
		logReady(slog.Default(), os.Getpid())
		if opts.Ready != nil {
			opts.Ready()
		}
	}
	err = agentsrv.Run(ctx, srvOpts)
	// A concurrent start can take the lock after the check above. Its
	// server is reported once it serves, as when the check finds it.
	if _, ok := errors.AsType[*agentdir.AlreadyRunningError](err); ok {
		if st, serr := settle(ctx, dir, cmp.Or(opts.BusyWait, busyWait)); serr == nil && st != nil {
			return reportRunning(dir, cfg, st, opts.Out)
		}
	}
	// A stop that arrives while the server starts cancels the step it is
	// in, which fails with that step's error.
	if err != nil && ctx.Err() == nil {
		logStop(slog.Default(), os.Getpid(), err)
		return err
	}
	logCleanStop(slog.Default(), os.Getpid())
	return nil
}

// reportRunning tells that the server st of dir already runs. The child
// of a detached start that lost to a concurrent one writes to the log,
// whose progress lines its parent relays, so it logs a record and leaves
// the report to its parent.
func reportRunning(dir agentdir.Dir, cfg *agentdir.Config, st *controlapi.Status, out io.Writer) error {
	if logfile.WritesTo(out, dir.LogPath()) {
		slog.New(slog.NewTextHandler(out, nil)).Info("the server is already running", "pid", st.PID)
		return nil
	}
	_, err := fmt.Fprintf(out, "✓ %s is already running (a2a-serve status)\n", agentdir.RunningLabel(cmp.Or(st.Name, cfg.Name), st.PID))
	return err
}

// busyWait is how long a start waits for a server that is starting or
// stopping by default.
const busyWait = 2 * time.Minute

// settle waits while a server holds the lock of dir without answering, as
// one does while it starts or stops. It returns the status of a server that
// answers, nil once no server holds the lock, the error of a server whose
// control socket is gone at once, or the error of [checkNotRunning] after
// wait.
func settle(ctx context.Context, dir agentdir.Dir, wait time.Duration) (*controlapi.Status, error) {
	deadline := time.Now().Add(wait)
	client := controlapi.NewClient(dir)
	for {
		sctx, cancel := context.WithTimeout(ctx, probeTimeout)
		st, err := client.Status(sctx)
		cancel()
		if err == nil {
			return st, nil
		}
		if _, ok := errors.AsType[*agenterr.UnreachableError](err); ok {
			return nil, err
		}
		err = checkNotRunning(dir)
		if err == nil {
			return nil, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// checkNotRunning fails if a server holds the lock of dir. The lock
// is released at once: the server takes it again when it starts. Callers
// ask the control socket first, so a server that holds the lock without
// answering is starting or stopping.
func checkNotRunning(dir agentdir.Dir) error {
	release, err := dir.LockWithin(agentdir.ProbeWait)
	if errors.Is(err, fsutil.ErrLocked) {
		return fmt.Errorf("the server in %s is starting or stopping; check it with `a2a-serve status`, or try again in a moment", dir.Root)
	}
	if err != nil {
		return fmt.Errorf("locking the agent directory: %w", err)
	}
	return release()
}

// CheckServiceStart fails for a start as a service of the agent named name
// in dir, which runs, when no user service is installed: the agent would
// keep running, and nothing would start it at login.
func CheckServiceStart(dir agentdir.Dir, services ServiceManager, name string) error {
	if services.Installed(dir.ServiceName()) {
		return nil
	}
	e := clierr.UsageNoHint(name + " is already running without a user service")
	e.Hint = "run `a2a-serve stop`, then `a2a-serve start --service`"
	return e
}

// background starts the agent detached from the terminal, or as a user
// service of services when asService, and relays its progress to out until
// it serves.
func background(ctx context.Context, dir agentdir.Dir, opts StartOptions) error {
	services, asService, quiet, out := opts.Services, opts.Mode == Service, opts.Quiet, opts.Out
	cfg, err := dir.LoadConfig()
	if err != nil {
		return err
	}
	secrets, err := dir.LoadSecrets()
	if err != nil {
		return err
	}
	if err := dir.CheckConfig(cfg, secrets); err != nil {
		return err
	}
	if err := dir.Init(); err != nil {
		return err
	}
	exe, err := service.Executable()
	if err != nil {
		return err
	}
	st, err := settle(ctx, dir, cmp.Or(opts.BusyWait, busyWait))
	if err != nil {
		return err
	}
	if st != nil {
		if asService {
			if err := CheckServiceStart(dir, services, cfg.Name); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(out, "✓ %s is already running (a2a-serve status)\n", agentdir.RunningLabel(cmp.Or(st.Name, cfg.Name), st.PID))
		return err
	}
	// The child's stdout is the log, so it is rotated before the child opens it.
	if err := logfile.Rotate(dir.LogPath(), maxLogSize); err != nil {
		return err
	}
	var offset int64
	if info, err := os.Stat(dir.LogPath()); err == nil {
		offset = info.Size()
	}
	args := []string{"start", "--dir", dir.Root}
	if quiet {
		args = append(args, "--quiet")
	}
	u := service.Unit{
		Name:        dir.ServiceName(),
		Description: fmt.Sprintf("a2a-serve %s (%s)", cfg.Name, dir.Root),
		Exe:         exe,
		Args:        args,
		Dir:         dir.Root,
		LogPath:     dir.LogPath(),
		Env:         []string{"PATH=" + os.Getenv("PATH")},
	}
	var note string
	var pid int
	// A service manager restarts a server that failed, so the process of a
	// service never counts as exited.
	var exited <-chan struct{}
	if asService {
		if note, err = service.Install(u); err != nil {
			return err
		}
	} else if pid, exited, err = service.Detach(u); err != nil {
		return err
	}
	ready, err := waitReady(ctx, dir, offset, pid, exited, out)
	if err != nil {
		if asService {
			return fmt.Errorf("%w\n  the service stays installed; remove it with `a2a-serve stop --uninstall`", err)
		}
		return err
	}
	if pid != 0 && ready.PID != pid {
		_, err := fmt.Fprintf(out, "✓ %s is already running (a2a-serve status)\n", agentdir.RunningLabel(cmp.Or(ready.Name, cfg.Name), ready.PID))
		return err
	}
	msg := "✓ running in the background (a2a-serve logs, a2a-serve stop)\n"
	if asService {
		msg = "✓ running as a user service (a2a-serve logs)\n"
		if note != "" {
			msg += "  " + note + "\n"
		}
	}
	_, err = io.WriteString(out, msg)
	return err
}

// waitReady relays progress lines from the log until the control socket
// answers or the process dies, which closes exited, and returns the status
// of the server that answers. While another server answers, it waits for
// the process with pid to exit. The error output of a server that exits is
// held back and returned, so it is reported once. Only the stop record of
// the server with pid counts, or any with pid zero.
func waitReady(ctx context.Context, dir agentdir.Dir, offset int64, pid int, exited <-chan struct{}, out io.Writer) (*controlapi.Status, error) {
	deadline := time.Now().Add(15 * time.Minute)
	client := controlapi.NewClient(dir)
	r := relay{out: out, pid: pid}
	for {
		next, err := r.read(dir.LogPath(), offset)
		if err != nil {
			return nil, err
		}
		offset = next
		sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		st, statusErr := client.Status(sctx)
		cancel()
		// The server of a concurrent start can answer while this one's
		// process is still starting. Waiting for it to exit keeps it from
		// taking over once the other server stops.
		other := statusErr == nil && pid != 0 && st.PID != pid
		if statusErr == nil && !other {
			// The server answers before it prints its summary, such as how
			// to link the owner, and logs its ready record after it.
			r.relaySummary(ctx, dir.LogPath(), offset, exited)
			return st, nil
		}
		if r.stopped || isClosed(exited) {
			// The server prints its error after the stop record, and it
			// has printed it once it exited.
			if pid != 0 {
				select {
				case <-exited:
				case <-ctx.Done():
				case <-time.After(exitWait):
				}
			}
			if _, err := r.read(dir.LogPath(), offset); err != nil {
				slog.Debug("reading the log of the exited server", "error", err)
			}
			if other {
				return st, nil
			}
			return nil, r.exitError()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the server did not start in time; see %s", dir.LogPath())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// relaySummary relays the lines the server logs after it answers, until
// its ready record, its exit, or summaryWait.
func (r *relay) relaySummary(ctx context.Context, path string, offset int64, exited <-chan struct{}) {
	deadline := time.Now().Add(summaryWait)
	for {
		next, err := r.read(path, offset)
		if err != nil {
			slog.Debug("reading the startup log", "error", err)
			return
		}
		offset = next
		if r.ready || r.stopped || isClosed(exited) || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// summaryWait bounds how long waitReady relays the summary of a server
// that answers.
const summaryWait = 30 * time.Second

// exitWait is how long waitReady waits for a server that logged its stop
// record to exit.
const exitWait = 5 * time.Second

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// relay prints the progress lines of a starting server and keeps what it
// needs to report the server's failure.
type relay struct {
	out io.Writer
	// pid is the PID of the server whose stop record counts, or zero for
	// any server.
	pid int
	// tail is the last log records, which aren't printed.
	tail []string
	// held is the error output a process printed last, such as
	// "Error: ..." and "hint: ...". It isn't printed: a process prints it
	// as it exits, and it may be that of a concurrent start.
	held []string
	// inError is whether the last progress line was error output.
	inError bool
	// stopErr is the error of the server's stop record.
	stopErr string
	stopped bool
	// clean is set when the server stopped without an error before it was
	// ready, as when `a2a-serve stop` stopped it.
	clean bool
	// ready is set once the server logged its ready record.
	ready bool
}

// read relays the lines of the log at path after offset, and returns the
// offset after them.
func (r *relay) read(path string, offset int64) (int64, error) {
	lines, next, err := readFrom(path, offset)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return offset, err
	}
	for _, l := range lines {
		if err := r.line(l); err != nil {
			return next, err
		}
	}
	return next, nil
}

func (r *relay) line(l string) error {
	if !isProgress(l) {
		r.tail = append(r.tail, l)
		if len(r.tail) > 20 {
			r.tail = r.tail[1:]
		}
		if isStop(l) && r.own(l) {
			r.stopped, r.stopErr = true, logAttr(l, "error")
			// The server prints its error after the record.
			r.held, r.inError = nil, false
		}
		if isCleanStop(l) && r.own(l) {
			r.stopped, r.clean = true, true
		}
		if isReady(l) && r.own(l) {
			r.ready = true
		}
		return nil
	}
	switch {
	case strings.HasPrefix(l, errorPrefix):
		// After the stop record, the first error is the server's own.
		r.inError = !r.stopped || len(r.held) == 0
		if r.inError {
			r.held = []string{l}
		}
		return nil
	case strings.HasPrefix(l, hintPrefix) && r.inError:
		r.held = append(r.held, l)
		return nil
	}
	r.inError = false
	_, err := fmt.Fprintln(r.out, l)
	return err
}

// own reports whether the stop record l is that of the relayed server.
func (r *relay) own(l string) bool {
	return r.pid == 0 || logAttr(l, "pid") == strconv.Itoa(r.pid)
}

// errorPrefix and hintPrefix start the lines the CLI prints for an error.
const (
	errorPrefix = "Error: "
	hintPrefix  = "hint: "
)

// exitError returns the error of a server that exited.
func (r *relay) exitError() error {
	if r.clean && len(r.held) == 0 {
		e := clierr.Wrap(clierr.CodeInternal, errors.New("the server was stopped before it was ready"))
		e.Hint = "start it again with `a2a-serve start --detach`"
		return e
	}
	if len(r.held) > 0 {
		e := clierr.Wrap(clierr.CodeInternal, errors.New("the server exited: "+strings.TrimPrefix(r.held[0], errorPrefix)))
		if hint := r.held[len(r.held)-1]; strings.HasPrefix(hint, hintPrefix) {
			e.Hint = strings.TrimPrefix(hint, hintPrefix)
		}
		return e
	}
	if r.stopErr != "" {
		return errors.New("the server exited: " + r.stopErr)
	}
	if len(r.tail) == 0 {
		return errors.New("the server exited; see `a2a-serve logs`")
	}
	return fmt.Errorf("the server exited:\n%s", strings.Join(r.tail, "\n"))
}
