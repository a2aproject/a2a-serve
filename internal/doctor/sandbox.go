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

package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/a2aproject/a2a-serve/internal/agentcfg"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agentprofile"
	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt"
)

// useLocalSandbox is the fix of a missing Docker in an agent, and
// startLocalSandbox outside one, where there is no agent to configure. On
// Linux, useBwrapSandbox and startBwrapSandbox suggest bubblewrap first.
const (
	useLocalSandbox   = "a2a-serve config set --sandbox local"
	startLocalSandbox = "run a2a-serve start <agent> --sandbox local in your project directory"
	useBwrapSandbox   = "a2a-serve config set --sandbox bwrap, or " + useLocalSandbox + " for no isolation"
	startBwrapSandbox = "run a2a-serve start <agent> --sandbox bwrap in your project directory, or --sandbox local for no isolation"
)

// sandboxChecks checks Docker and the harness image, or the harness command
// of an agent without a sandbox. cfg is nil outside an agent or when its
// config can't be read.
func sandboxChecks(ctx context.Context, env Env, dir *agentdir.Dir, cfg *agentdir.Config, online bool) []Result {
	var results []Result
	switch {
	case cfg != nil && cfg.Sandbox == agentdir.SandboxLocal:
		if r, ok := checkHarnessCommand(env, *dir, cfg); ok {
			results = append(results, r)
		}
		if w := agentcfg.DecideEgress(cfg, egressEnv(ctx, env, cfg).Probe).Warning; w != "" {
			results = append(results, Result{ID: "egress", Status: StatusWarn, Message: w, Fix: "a2a-serve config set --sandbox docker"})
		}
	case cfg != nil && cfg.Sandbox == agentdir.SandboxBwrap:
		results = append(results, bwrapChecks(ctx, env, *dir, cfg)...)
	default:
		local := useLocalSandbox
		switch {
		case dir == nil && env.GOOS == "linux":
			local = startBwrapSandbox
		case dir == nil:
			local = startLocalSandbox
		case env.GOOS == "linux":
			local = useBwrapSandbox
		}
		docker := checkDocker(ctx, env, local)
		results = append(results, docker)
		if docker.Status == StatusOK && cfg != nil {
			if r, ok := checkImage(ctx, env, cfg, online); ok {
				results = append(results, r)
			}
			results = append(results, checkEgress(ctx, env, dir, cfg))
		}
	}
	for i := range results {
		results[i].Group = GroupSandbox
	}
	return results
}

// checkDocker checks that Docker answers. local is the fix that runs the
// agent without a sandbox instead.
func checkDocker(ctx context.Context, env Env, local string) Result {
	r := Result{ID: "docker"}
	if _, err := env.LookPath("docker"); err != nil {
		r.Status, r.Message, r.Fix = StatusFail, "docker not installed", "install Docker, or "+local
		return r
	}
	out, err := env.Run(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		r.Status, r.Message, r.Fix = StatusFail, "docker daemon not reachable", "start Docker, or "+local
		if host, herr := env.Run(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); herr == nil && len(strings.TrimSpace(string(host))) > 0 {
			r.Message += " at " + strings.TrimSpace(string(host))
		}
		r.Detail = firstLine(err.Error())
		return r
	}
	r.Status, r.Message = StatusOK, "docker "+strings.TrimSpace(string(out))
	return r
}

// checkImage checks that the harness image is present, or with online that
// it can be pulled. It reports nothing when the harness is unknown, which
// the config check reports.
func checkImage(ctx context.Context, env Env, cfg *agentdir.Config, online bool) (Result, bool) {
	profile, err := agentcfg.Profile(cfg)
	if err != nil {
		return Result{}, false
	}
	r := Result{ID: "harness-image"}
	image := cfg.Image
	if image == "" {
		image = profile.Image()
	}
	if image == "" {
		r.Status, r.Message, r.Fix = StatusFail, fmt.Sprintf("agent %s has no container image", cfg.Harness), "a2a-serve config set --image IMAGE, or "+useLocalSandbox
		return r, true
	}
	present := func(img string) bool {
		_, err := env.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", img)
		return err == nil
	}
	if present(image) {
		r.Status, r.Message = StatusOK, "image "+image+" present"
		return r, true
	}
	_, buildable := agentprofile.Dockerfile(profile.Name())
	buildable = buildable && image == profile.Image()
	local := agentprofile.LocalImage(profile.Name())
	if buildable && present(local) {
		r.Status, r.Message = StatusOK, "image "+local+" present"
		return r, true
	}
	if buildable && image == local {
		r.Status, r.Message = StatusWarn, "image "+image+" not built yet; the first start builds it"
		return r, true
	}
	if !online {
		r.Status, r.Message = StatusWarn, "image "+image+" not pulled yet; the first start pulls it"
		return r, true
	}
	if _, err := env.Run(ctx, "docker", "manifest", "inspect", image); err == nil {
		r.Status, r.Message = StatusOK, "image "+image+" pullable"
		return r, true
	}
	if buildable {
		r.Status, r.Message = StatusWarn, "image "+image+" can't be pulled; the first start builds it"
		return r, true
	}
	r.Status, r.Message, r.Fix = StatusFail, "image "+image+" can't be pulled", "a2a-serve config set --image IMAGE"
	return r, true
}

// checkHarnessCommand checks that this machine has the command of the
// agent, which the local and the bubblewrap sandboxes run. A relative path
// is in the workspace, where the agent starts.
func checkHarnessCommand(env Env, dir agentdir.Dir, cfg *agentdir.Config) (Result, bool) {
	profile, err := agentcfg.Profile(cfg)
	if err != nil {
		return Result{}, false
	}
	ws, err := dir.WorkspaceMount(cfg)
	if err != nil {
		return Result{}, false
	}
	name := profile.Command(agentprofile.Workspace{Dir: ws.Src, Home: dir.HomeDir()}).Path
	r := Result{ID: "harness-command", Status: StatusFail}
	if strings.ContainsRune(name, filepath.Separator) && !filepath.IsAbs(name) {
		path := filepath.Join(ws.Src, name)
		if _, err := os.Stat(path); err != nil {
			r.Message = fmt.Sprintf("%s not found in the workspace %s (sandbox %s)", name, ws.Src, cfg.Sandbox)
			r.Fix = "create " + path + ", or a2a-serve config set --command COMMAND"
			return r, true
		}
		r.Status, r.Message = StatusOK, fmt.Sprintf("%s at %s (sandbox %s)", name, path, cfg.Sandbox)
		return r, true
	}
	path, err := env.LookPath(name)
	if err != nil {
		r.Message = fmt.Sprintf("%s not on PATH (sandbox %s)", name, cfg.Sandbox)
		r.Fix = "install " + name + ", or a2a-serve config set --sandbox docker"
		return r, true
	}
	if cfg.Sandbox == agentdir.SandboxBwrap && env.CheckHostProgram != nil {
		if err := env.CheckHostProgram(name, path); err != nil {
			r.Message = err.Error()
			r.Fix = "install " + name + ", or a2a-serve config set --sandbox docker"
			if errors.Is(err, sandboxrt.ErrBroadProgramDir) {
				r.Fix = "move " + name + " to a directory of its own, or a2a-serve config set --sandbox docker"
			}
			return r, true
		}
	}
	r.Status, r.Message = StatusOK, fmt.Sprintf("%s at %s (sandbox %s)", name, path, cfg.Sandbox)
	return r, true
}

// bwrapChecks checks that bubblewrap makes sandboxes, that this machine has
// the agent's command, and that the sandbox's connections go through the
// server, without which the agent doesn't start.
func bwrapChecks(ctx context.Context, env Env, dir agentdir.Dir, cfg *agentdir.Config) []Result {
	if env.ProbeBubblewrap == nil {
		return nil
	}
	results := []Result{{ID: "bwrap", Status: StatusOK, Message: "bubblewrap makes sandboxes"}}
	caps, err := env.ProbeBubblewrap(ctx)
	if err != nil {
		results[0] = bwrapFailure(err)
		return results
	}
	if r, ok := checkHarnessCommand(env, dir, cfg); ok {
		results = append(results, r)
	}
	r := Result{ID: "egress", Status: StatusOK, Message: "the sandbox connects only through the server (--egress " + cmp.Or(cfg.Egress.Mode, egressrules.ModeInternet) + ")"}
	d := agentcfg.DecideEgress(cfg, func() sandboxrt.Capabilities { return caps })
	switch {
	case cfg.Egress.Mode == egressrules.ModeUnrestricted:
		r.Status, r.Message = StatusWarn, "--egress unrestricted: "+agentcfg.BwrapUnrestrictedEffect
		r.Fix = "a2a-serve config unset egress --restart"
	case d.Problem != "":
		r.Status, r.Message = StatusFail, d.Warning
	case d.Warning != "":
		r.Status, r.Message = StatusWarn, d.Warning
	}
	return append(results, r)
}

// bwrapFailure is the result of bubblewrap that can't make sandboxes.
func bwrapFailure(err error) Result {
	r := Result{ID: "bwrap", Status: StatusFail, Message: err.Error(), Fix: "a2a-serve config set --sandbox docker"}
	e, ok := errors.AsType[*sandboxrt.BubblewrapError](err)
	if !ok || errors.Is(err, errors.ErrUnsupported) {
		return r
	}
	r.Message = "bwrap " + e.Problem
	if e.Err != nil {
		r.Detail = firstLine(e.Err.Error())
	}
	sep := ", or "
	if !strings.Contains(e.Fix, " or ") {
		sep = " or "
	}
	r.Fix = e.Fix + sep + r.Fix
	return r
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// checkEgress checks that the Docker sandbox's connections go through the
// server.
func checkEgress(ctx context.Context, env Env, dir *agentdir.Dir, cfg *agentdir.Config) Result {
	r := Result{ID: "egress", Status: StatusOK}
	d := agentcfg.DecideEgress(cfg, egressEnv(ctx, env, cfg).Probe)
	if dir != nil && env.Status != nil {
		if st, err := env.Status(ctx, *dir); err == nil && st.Egress != nil && st.Egress.Problem != "" {
			d.Warning = st.Egress.Problem
		}
	}
	switch {
	case cfg.Egress.Mode == egressrules.ModeUnrestricted:
		r.Status, r.Message = StatusWarn, "--egress unrestricted: "+agentcfg.UnrestrictedEffect
		r.Fix = "a2a-serve config unset egress --restart"
	case d.Problem != "" && agentcfg.StrictEgress(cfg):
		r.Status, r.Message = StatusFail, d.Warning
	case d.Warning != "":
		r.Status, r.Message = StatusWarn, d.Warning
	case d.Boundary && env.CheckInternetRoute() != nil:
		r.Status, r.Message = StatusWarn, env.CheckInternetRoute().Error()
	default:
		r.Message = "the sandbox connects only through the server (--egress " + cmp.Or(cfg.Egress.Mode, egressrules.ModeInternet) + ")"
	}
	return r
}

// egressEnv is how [agentcfg.DecideEgress] probes the machine of env:
// its a2a-serve, its TUN device, and the architecture of the agent's
// image when docker has it.
func egressEnv(ctx context.Context, env Env, cfg *agentdir.Config) sandboxrt.EgressEnv {
	return sandboxrt.EgressEnv{
		GOOS: runtime.GOOS,
		Launcher: func() (string, error) {
			exe, err := env.Executable()
			if err != nil {
				return "", err
			}
			return env.CheckLauncher(exe)
		},
		TUN:        env.CheckTUN,
		ImageArch:  imageArch(ctx, env, cfg),
		ForceRelay: lookupEnv(env, sandboxrt.EnvForceRelay) == "1",
		RelayImage: func() error { return sandboxrt.CheckRelayImage(ctx, env.Run, true) },
	}
}

func lookupEnv(env Env, name string) string {
	v, _ := env.LookupEnv(name)
	return v
}

// imageArch returns the CPU architecture of the agent's image, or "" when
// docker doesn't have it.
func imageArch(ctx context.Context, env Env, cfg *agentdir.Config) string {
	if cfg.Sandbox != "" && cfg.Sandbox != agentdir.SandboxDocker {
		return ""
	}
	profile, err := agentcfg.Profile(cfg)
	if err != nil {
		return ""
	}
	for _, image := range []string{cfg.Image, profile.Image(), agentprofile.LocalImage(profile.Name())} {
		if image == "" {
			continue
		}
		if out, err := env.Run(ctx, "docker", "image", "inspect", "--format", "{{.Architecture}}", image); err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	return ""
}
