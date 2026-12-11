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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/projectfiles"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt"
)

// Sandboxes a harness can run in.
const (
	SandboxDocker = "docker"
	SandboxBwrap  = "bwrap"
	SandboxLocal  = "local"
)

// EnvUnixSocket tells the a2a CLI to send every HTTP request through the
// Unix socket at its path, whatever the URL's host.
const EnvUnixSocket = "A2ACLI_UNIX_SOCKET"

// EnvCredentialHelper sets the credential helper of the a2a CLI:
// [scope=]path of a program which prints the headers for a URL.
const EnvCredentialHelper = "A2ACLI_CREDENTIAL_HELPER"

// EnvTimeout sets the request timeout of the a2a CLI. Harnesses get
// CLITimeout by default, since the agents they call can take minutes to reply.
const EnvTimeout = "A2ACLI_TIMEOUT"

// CLITimeout is the default request timeout of the a2a CLI in harnesses.
const CLITimeout = 5 * time.Minute

// Spec describes a harness to run for an agent.
type Spec struct {
	Profile Profile
	// Sandbox is SandboxDocker (the default), SandboxBwrap or SandboxLocal,
	// and Backend the backend that runs it.
	Sandbox string
	Backend sandboxrt.Backend
	// Base is the sandbox that Prepare completes: its name, image, limits,
	// labels, the writers of its output, and the masks and scratch paths
	// of mounts in memory. The image defaults to the profile's.
	Base sandboxrt.Spec
	// Mounts are the directories the harness works on. The first is the
	// workspace and must keep its path in the sandbox.
	Mounts []Mount
	// WorkspaceSrc is the host directory a container mounts at the path of
	// the workspace in its place, such as a private copy of it. Empty
	// mounts the workspace. A sandbox still hides the paths of Hidden and
	// masks .mcp.json at the workspace's path.
	WorkspaceSrc string
	// Served are the trees that a container shows live, over its mounts,
	// such as the workspace of [MaskServed]. They need the egress
	// boundary, whose launcher mounts them.
	Served []sandboxrt.ServedMount
	// Home is the host directory holding the harness home.
	Home string
	// Hidden are host paths a sandbox hides even where a mount exposes them.
	Hidden []string
	// Pins are the directories the server pinned. A container doesn't
	// start when one of them was replaced. Nil skips the check.
	Pins *Pins
	// MCPMask is the host path of a file with no MCP servers, which a
	// sandbox mounts over the workspace's .mcp.json, so that the harness
	// gets MCP servers only from the server. Empty keeps .mcp.json visible.
	MCPMask string
	// ConfigMask is the host path of an empty configuration file, which a
	// sandbox mounts over the agent's own configuration files in the
	// workspace and the mounts, so that the agent's permissions come only
	// from the server. Empty keeps them visible.
	ConfigMask string
	// PolicyDir is the host folder where [WritePolicy] wrote the settings
	// that the agent can't override, which a sandbox mounts read-only where
	// the agent reads them. Empty leaves them out.
	PolicyDir string
	// LockHome makes the agent's own configuration in Home read-only in a
	// sandbox, such as for the agents of members and guests, who could
	// otherwise change the permissions that the owner set for them.
	LockHome bool
	// Env holds NAME=value pairs for the harness, such as API keys.
	Env []string
	// Model is the model of the harness, in its own format. Empty keeps
	// the harness default.
	Model string

	// Server is the endpoint through which the harness reaches the server:
	// a Unix socket, or a TCP listener for runtimes that can't mount one.
	// Empty when the harness doesn't reach the server.
	Server sandboxrt.Socket
	// CLI is the host path of the a2a binary put first on the PATH of a
	// local harness. A harness in Docker uses the a2a of its image, and one
	// in bubblewrap the a2a that its backend finds on this machine.
	CLI string
	// EgressMode is the egress setting. Unless it is unrestricted, a
	// container gets no network but the boundary OpenEgress opens, where
	// the host allows it. Nil OpenEgress gives containers Docker's network.
	EgressMode  string
	EgressAllow []string
	OpenEgress  sandboxrt.OpenEgress
	// Inject are the rules of the headers the boundary adds; with any, a
	// container doesn't start without the boundary. EgressCA is the PEM
	// certificate the boundary signs their hosts with, which the
	// container trusts.
	Inject   []InjectRule
	EgressCA []byte
	// EgressRouter is set when a router of the embedder decides the
	// connections, so that a container doesn't start without the boundary.
	EgressRouter bool
}

// Prepared is a harness ready to start in its sandbox. Start refuses to
// start the harness again when the agent could have redirected its sandbox
// since Prepare, or when another agent was created in a mount that the
// sandbox doesn't hide. Close removes the sandbox, such as its container.
type Prepared struct {
	sandboxrt.Sandbox
	// Summary describes the sandbox for the user.
	Summary string
	// Warnings are problems of the sandbox that don't stop the harness.
	Warnings []error
	// Egress is set when the container's connections go through the
	// server.
	Egress bool

	// problem is why the container got Docker's own network at Prepare
	// although the egress setting asks for the boundary, and fallback the
	// container that switches to it at a later start.
	problem  string
	fallback *boundaryFallback
}

// NoBoundary returns why the container has Docker's own network although
// the egress setting asks for the boundary, or "".
func (p *Prepared) NoBoundary() string {
	if p.problem != "" || p.fallback == nil {
		return p.problem
	}
	return p.fallback.problem()
}

// Prepare bootstraps the harness home and returns the sandbox that runs the
// harness.
func Prepare(ctx context.Context, spec Spec) (*Prepared, error) {
	if len(spec.Mounts) == 0 {
		return nil, fmt.Errorf("no workspace to mount")
	}
	// ACP sessions get the workspace as cwd, and the executor starts the
	// agent there, so the workspace must have the same path on both sides.
	if ws := spec.Mounts[0]; ws.Dst != ws.Src {
		return nil, &WorkspacePathError{Src: ws.Src, Dst: ws.Dst}
	}
	if spec.Sandbox != "" && spec.Sandbox != SandboxDocker && spec.Sandbox != SandboxBwrap && spec.Sandbox != SandboxLocal {
		return nil, fmt.Errorf("unknown sandbox %q: want docker, bwrap or local", spec.Sandbox)
	}
	if err := PrepareHome(spec); err != nil {
		return nil, err
	}
	spec.Env = withProviderKeys(spec.Profile, spec.Env)
	nested, err := nestedAgents(spec)
	var warnings []error
	switch {
	case err != nil && spec.Sandbox == SandboxLocal:
		warnings = append(warnings, fmt.Errorf("searching the mounts for other agents: %w", err))
	case err != nil:
		return nil, err
	case len(nested) > 0 && spec.Sandbox == SandboxLocal:
		warnings = append(warnings, &NestedAgentsWarning{Roots: agentRoots(nested), Exposed: true})
	case len(nested) > 0:
		warnings = append(warnings, &NestedAgentsWarning{Roots: agentRoots(nested)})
		spec.Hidden = append(slices.Clone(spec.Hidden), nested...)
	}
	ws := Workspace{Dir: spec.Mounts[0].Src, Src: spec.WorkspaceSrc, Home: spec.Home}
	if err := spec.Profile.Bootstrap(ws); err != nil {
		return nil, fmt.Errorf("bootstrapping %s: %w", spec.Profile.Name(), err)
	}
	if !backendRuns(spec.Backend, cmp.Or(spec.Sandbox, SandboxDocker)) {
		return nil, fmt.Errorf("no backend for the %s sandbox", cmp.Or(spec.Sandbox, SandboxDocker))
	}
	var p *Prepared
	if spec.Sandbox == SandboxLocal {
		p, err = prepareLocal(ctx, spec, ws)
	} else {
		p, err = prepareSandbox(ctx, spec, ws)
	}
	if err != nil {
		return nil, err
	}
	p.Warnings = append(warnings, p.Warnings...)
	return p, nil
}

// backendRuns reports whether b can be the backend of the sandbox kind:
// the local backend runs only the local sandbox, and the Docker and
// bubblewrap backends only their own.
func backendRuns(b sandboxrt.Backend, kind string) bool {
	switch b.(type) {
	case nil:
		return false
	case sandboxrt.Local:
		return kind == SandboxLocal
	case *sandboxrt.Docker:
		return kind == SandboxDocker
	case *sandboxrt.Bubblewrap:
		return kind == SandboxBwrap
	}
	return kind != SandboxLocal
}

// maxNestedScan bounds the directories that a search of the mounts for
// other agents visits.
const maxNestedScan = 500_000

// nestedAgents returns the .a2a entries of other agents in the mounts of
// spec, those that spec doesn't hide yet. A mount that exposes the user's
// home directory, which the owner allowed with --allow-broad-mount,
// exposes the agents in it, and isn't searched.
func nestedAgents(spec Spec) ([]string, error) {
	hidden := make([]string, len(spec.Hidden))
	for i, h := range spec.Hidden {
		hidden[i] = fsutil.ResolvePath(h)
	}
	var out []string
	for _, m := range hostMounts(spec) {
		broad, err := projectfiles.BroadMount(m.Src)
		if err != nil {
			return nil, err
		}
		if broad {
			continue
		}
		found, err := projectfiles.FindBelow(fsutil.ResolvePath(m.Src), maxNestedScan)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			if !slices.Contains(hidden, p) && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// checkNoNewAgents refuses a container start after another agent was
// created in a mount since Prepare: the container would expose its .a2a.
func checkNoNewAgents(spec Spec) error {
	nested, err := nestedAgents(spec)
	if err != nil {
		return err
	}
	if len(nested) > 0 {
		return &NestedAgentsError{Roots: agentRoots(nested)}
	}
	return nil
}

// agentRoots lists the directories holding the .a2a entries.
func agentRoots(a2a []string) []string {
	roots := make([]string, len(a2a))
	for i, p := range a2a {
		roots[i] = filepath.Dir(p)
	}
	return roots
}

// prepareSandbox prepares the harness of spec in a container, or in
// bubblewrap, which runs the harness of this machine and has no image.
// Both mount Home as the harness home, and hide and mask the same paths.
func prepareSandbox(ctx context.Context, spec Spec, ws Workspace) (*Prepared, error) {
	// A local harness has the user's home, where a2a-serve doesn't write.
	if err := LinkSkills(spec.Profile, ws); err != nil {
		return nil, fmt.Errorf("linking project skills: %w", err)
	}
	sb := spec.Base
	var err error
	bwrap := spec.Sandbox == SandboxBwrap
	if bwrap {
		sb.Image = ""
	} else if sb.Image, sb.Build, err = imageOf(spec.Base.Image, spec.Profile); err != nil {
		return nil, err
	}
	// The harness image has opencode's plugin package; another image or
	// the opencode of this machine may need to install it.
	if _, ok := spec.Profile.(opencode); ok && sb.Build != nil {
		if err := seedOpencodeHome(spec.Home); err != nil {
			return nil, fmt.Errorf("preparing the opencode home: %w", err)
		}
	}
	sb.Command = profileCommand(spec, ws)
	sb.Command.Env = append(cliEnv(spec.Env), sb.Command.Env...)
	sb.Mounts = sandboxMounts(spec.Mounts)
	sb.Masks = append(slices.Clone(spec.Base.Masks), hiddenMasks(spec)...)
	sb.Home = spec.Home
	if spec.WorkspaceSrc != "" {
		sb.Mounts[0].Src = spec.WorkspaceSrc
	}
	if spec.MCPMask != "" {
		masks, err := maskMCP(spec.MCPMask, hostMounts(spec))
		if err != nil {
			return nil, err
		}
		sb.Masks = append(sb.Masks, masks...)
	}
	cm := configMasks{check: func() error { return nil }}
	if spec.ConfigMask != "" {
		if cm, err = maskAgentConfig(spec); err != nil {
			return nil, err
		}
		sb.Mounts = append(sb.Mounts, cm.mounts...)
		sb.Masks = append(sb.Masks, cm.masks...)
		sb.Scratch = append(slices.Clone(spec.Base.Scratch), cm.scratch...)
		masks, err := opencodeScratchMasks(cm.scratch, filepath.Join(filepath.Dir(spec.ConfigMask), opencodeLockMask))
		if err != nil {
			return nil, err
		}
		sb.Masks = append(sb.Masks, masks...)
	}
	if spec.PolicyDir != "" {
		dst, err := policyMount(spec)
		if err != nil {
			return nil, err
		}
		if dst != "" {
			sb.Mounts = append(sb.Mounts, sandboxrt.Mount{Src: spec.PolicyDir, Dst: dst, ReadOnly: true})
		}
	}
	if spec.LockHome {
		locks, err := lockHomeConfig(spec)
		if err != nil {
			return nil, err
		}
		sb.Mounts = append(sb.Mounts, locks...)
	}
	sb.Expose = serverSocket(spec)
	sb.Check = func() error {
		if err := checkPaths(spec); err != nil {
			return err
		}
		if err := checkNoNewAgents(spec); err != nil {
			return err
		}
		return cm.check()
	}

	eg := spec.egress()
	boundary := spec.OpenEgress != nil && spec.EgressMode != egressrules.ModeUnrestricted
	sb.Served = spec.Served
	served := len(spec.Served) > 0
	if served && !boundary {
		return nil, &sandboxrt.ServedMountError{Dst: spec.Served[0].Dst, Reason: "a live workspace needs the egress boundary, whose launcher mounts it, and the egress mode is " + egressrules.ModeUnrestricted}
	}
	// A container with a live workspace has no fallback without the
	// boundary, which it needs. Bubblewrap has none either: its fallback
	// would be the host's network, with the host's loopback services.
	strict := eg.Strict() || served || bwrap
	warnings := slices.Clone(cm.warnings)
	// The agent's container gets Docker's own network when the boundary
	// can't work on this host, unless the config needs the boundary. Such a
	// container is prepared first, so that the one with the boundary runs
	// the image it resolved.
	var open sandboxrt.Sandbox
	var what string
	if !boundary || !strict {
		if open, err = spec.Backend.Prepare(ctx, sb); err != nil {
			return nil, err
		}
		info := open.Info()
		what = info.Summary
		sb.Image, sb.Build = info.Image, nil
	}
	if !boundary {
		if len(spec.Inject) > 0 {
			err := &EgressError{Egress: Egress{Sandbox: spec.Sandbox, Inject: spec.Inject}, Reason: "the agent's container has no egress boundary"}
			return nil, errors.Join(err, open.Close(ctx))
		}
		if bwrap && spec.EgressMode == egressrules.ModeUnrestricted {
			what += "; egress unrestricted, with this machine's network"
		}
		return &Prepared{Sandbox: open, Summary: what, Warnings: warnings}, nil
	}
	sb.Network = sandboxrt.Network{Boundary: spec.OpenEgress, CA: spec.EgressCA, Recheck: !strict}
	p, err := spec.Backend.Prepare(ctx, sb)
	if errors.Is(err, sandboxrt.ErrNoBoundary) {
		reason := noBoundaryReason(err, bwrap)
		if served {
			return nil, &sandboxrt.ServedMountError{Dst: spec.Served[0].Dst, Reason: "a live workspace needs the egress boundary, whose launcher mounts it: " + reason}
		}
		if strict {
			return nil, &EgressError{Egress: eg, Reason: reason}
		}
		warnings = append(warnings, &NoBoundaryWarning{Reason: reason})
		return &Prepared{Sandbox: open, Summary: what, Warnings: warnings, problem: reason}, nil
	}
	if err != nil {
		if open != nil {
			err = errors.Join(err, open.Close(ctx))
		}
		return nil, err
	}
	info := p.Info()
	if strict {
		what = info.Summary
	}
	d := DecideEgress(eg, func() sandboxrt.Capabilities { return sandboxrt.Capabilities{EgressRelay: info.Relay} })
	if ws := d.Warnings(eg); len(ws) > 0 {
		warnings = append(warnings, EgressWarnings(ws))
	}
	if spec.EgressRouter {
		what += "; egress routed through the server"
	} else {
		what += "; egress " + cmp.Or(spec.EgressMode, egressrules.ModeInternet) + " through the server"
	}
	if info.Relay {
		what += " (egress container)"
	}
	prepared := &Prepared{Sandbox: p, Summary: what, Warnings: warnings, Egress: true}
	if open != nil {
		prepared.fallback = &boundaryFallback{boundary: p, open: open, stderr: sb.Stderr}
		prepared.Sandbox = prepared.fallback
	}
	return prepared, nil
}

// noBoundaryReason says why the boundary of err, which wraps
// [sandboxrt.ErrNoBoundary], can't work. The errors of bubblewrap name it.
func noBoundaryReason(err error, bwrap bool) string {
	if _, ok := errors.AsType[*sandboxrt.EgressSetupError](err); ok && !bwrap {
		return "the agent's container can't set up its network: " + err.Error()
	}
	return err.Error()
}

// serverSocket returns the endpoint of the server that the harness of spec
// reaches, if any.
func serverSocket(spec Spec) []sandboxrt.Socket {
	if spec.Server.Path == "" && spec.Server.Addr == "" {
		return nil
	}
	s := spec.Server
	s.Env = EnvUnixSocket
	return []sandboxrt.Socket{s}
}

// egress returns the settings of spec that decide its egress.
func (spec Spec) egress() Egress {
	return Egress{Sandbox: spec.Sandbox, Mode: spec.EgressMode, Allow: spec.EgressAllow, Inject: spec.Inject, Router: spec.EgressRouter}
}

// ContainerHome is the home directory of the harness in the container.
const ContainerHome = sandboxrt.ContainerHome

// hiddenMasks returns the masks that lay an empty directory over the
// hidden paths of spec wherever its mounts expose them.
func hiddenMasks(spec Spec) []sandboxrt.Mask {
	var out []sandboxrt.Mask
	for _, dst := range sandboxrt.ContainerPaths(sandboxMounts(spec.Mounts), spec.Hidden) {
		out = append(out, sandboxrt.Mask{Dst: dst})
	}
	return out
}

// hostMounts returns the mounts of spec with the workspace at its host
// directory, which is WorkspaceSrc when it is set.
func hostMounts(spec Spec) []Mount {
	if spec.WorkspaceSrc == "" {
		return spec.Mounts
	}
	mounts := slices.Clone(spec.Mounts)
	mounts[0].Src = spec.WorkspaceSrc
	return mounts
}

// sandboxMounts converts the mounts of an agent to those of a sandbox.
func sandboxMounts(mounts []Mount) []sandboxrt.Mount {
	out := make([]sandboxrt.Mount, len(mounts))
	for i, m := range mounts {
		out[i] = sandboxrt.Mount{Src: m.Src, Dst: m.Dst, ReadOnly: m.ReadOnly}
	}
	return out
}

// emptyMCP is a .mcp.json with no servers.
const emptyMCP = "{\"mcpServers\": {}}\n"

// maskMCP writes the file mask with no MCP servers and returns the mounts
// which put it over the workspace's .mcp.json wherever mounts expose it. A
// workspace without .mcp.json gets one with no servers, since docker
// would otherwise create an empty file to mount over.
func maskMCP(mask string, mounts []Mount) ([]sandboxrt.Mask, error) {
	if err := fsutil.WriteAtomic(mask, []byte(emptyMCP), 0o644); err != nil {
		return nil, fmt.Errorf("writing %s: %w", mask, err)
	}
	file := filepath.Join(mounts[0].Src, projectfiles.MCPFile)
	// Docker would follow a symlink to put the mask somewhere else.
	if fi, err := os.Lstat(file); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink, which the agent could repoint to read the project's MCP servers; replace it with the file it points to", file)
	}
	if err := writeIfMissing(file, []byte(emptyMCP)); err != nil {
		return nil, fmt.Errorf("creating %s with no servers, which hides the project's MCP servers from the agent: %w", file, err)
	}
	var out []sandboxrt.Mask
	for _, dst := range sandboxrt.ContainerPaths(sandboxMounts(mounts), []string{file}) {
		out = append(out, sandboxrt.Mask{Src: mask, Dst: dst})
	}
	return out, nil
}

func writeIfMissing(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// profileCommand is the command of the profile, with the model of spec.
// The model's variables replace the command's own of the same name.
func profileCommand(spec Spec, ws Workspace) Command {
	c := spec.Profile.Command(ws)
	if spec.Model == "" {
		return c
	}
	model := spec.Profile.ModelEnv(spec.Model)
	env := slices.DeleteFunc(slices.Clone(c.Env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(model, func(m string) bool { return strings.HasPrefix(m, name+"=") })
	})
	c.Env = append(env, model...)
	return c
}

// cliEnv returns env with the a2a CLI timeout added unless env sets it.
func cliEnv(env []string) []string {
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, EnvTimeout+"=") }) {
		return slices.Clone(env)
	}
	return append([]string{EnvTimeout + "=" + CLITimeout.String()}, env...)
}

func prepareLocal(ctx context.Context, spec Spec, ws Workspace) (*Prepared, error) {
	if spec.EgressRouter {
		return nil, fmt.Errorf("%w: the agent runs without a sandbox, and its egress has a router", sandboxrt.ErrNoBoundary)
	}
	if len(spec.Inject) > 0 {
		return nil, &EgressError{Egress: spec.egress(), Local: true}
	}
	sb := spec.Base
	sb.Command = profileCommand(spec, ws)
	sb.Command.Env = append(sb.Command.Env, cliEnv(spec.Env)...)
	if spec.CLI != "" {
		sb.Command.Env = append(sb.Command.Env, "PATH="+filepath.Dir(spec.CLI)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	sb.Expose = serverSocket(spec)
	path := sb.Command.Path
	sb.Check = func() error { return checkInstalled(path, ws.Dir) }
	p, err := spec.Backend.Prepare(ctx, sb)
	if err != nil {
		return nil, err
	}
	return &Prepared{Sandbox: p, Summary: p.Info().Summary}, nil
}

// checkInstalled refuses to start an agent without a sandbox whose command
// isn't on PATH, or whose path, relative to the workspace dir, is missing.
func checkInstalled(command, dir string) error {
	missing := &NotInstalledError{Command: command}
	if !strings.ContainsRune(command, filepath.Separator) {
		if _, err := exec.LookPath(command); errors.Is(err, exec.ErrNotFound) {
			return missing
		}
		return nil
	}
	path := command
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return missing
	}
	return nil
}

// TCPBridge reports whether a harness in sandbox kind must reach the agent
// server over TCP rather than a Unix socket, and where the server listens
// (bind) and the harness connects (dial), as [sandboxrt.DockerTCPBridge] says.
func TCPBridge(kind string) (bind, dial string, ok bool) {
	if kind == SandboxLocal {
		return "", "", false
	}
	return sandboxrt.DockerTCPBridge()
}
