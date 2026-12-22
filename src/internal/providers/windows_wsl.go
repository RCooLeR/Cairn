package providers

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/RCooLeR/Cairn/internal/apperror"
	"github.com/RCooLeR/Cairn/internal/models"
	"github.com/RCooLeR/Cairn/internal/runtimescope"
	"github.com/RCooLeR/Cairn/internal/security"
)

const (
	windowsWSLID          = "windows_wsl_ubuntu"
	windowsWSLDisplayName = "Windows WSL Ubuntu"
	defaultWSLDistro      = "Ubuntu"
	wslCommandName        = "wsl.exe"
	wslCommandTimeout     = 10 * commandTimeout
	wslServiceTimeout     = 2 * time.Minute
	wslInstallTimeout     = 15 * time.Minute
	wslDockerSocketHost   = "unix:///var/run/docker.sock"
)

const (
	wslNVIDIAGPUCheckCommand     = "command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi -L >/dev/null 2>&1"
	wslNVIDIARuntimeCheckCommand = "docker --host " + wslDockerSocketHost + " info 2>/dev/null | sed -n 's/^ Runtimes: //p' | grep -Eq '(^|[[:space:]])nvidia([[:space:]]|$)'"
	wslSystemdEnabledCommand     = `awk 'BEGIN{inboot=0;found=0} /^\[boot\][[:space:]]*$/{inboot=1;next} /^\[.*\][[:space:]]*$/{inboot=0;next} inboot&&/^[[:space:]]*systemd[[:space:]]*=[[:space:]]*true[[:space:]]*$/{found=1} END{exit found?0:1}' /etc/wsl.conf`
	wslBackendIPCacheTTL         = 30 * time.Second
	wslBackendPortDialTimeout    = 10 * time.Second
	wslDefaultRouteIPCommand     = "ip -o -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \\([0-9.]*\\).*/\\1/p' | head -n1"
	wslHostnameIPsCommand        = "hostname -I"
)

var windowsDrivePathPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]?`)

type WindowsWSLOptions struct {
	Distro      string
	Runner      CommandRunner
	StdioDialer WSLStdioDialer
	IDs         *security.IDSource
}

type WindowsWSLProvider struct {
	distro        string
	runner        CommandRunner
	stdioDialer   WSLStdioDialer
	ids           *security.IDSource
	configMu      sync.RWMutex
	ipCacheMu     sync.Mutex
	ipCache       cachedBackendIP
	ipResolveGate chan struct{}
	installMu     sync.Mutex
	installPlans  map[string]wslInstallPlan
}

type WSLStdioDialer func(context.Context, []string) (net.Conn, error)

type wslDistro struct {
	Name    string
	State   string
	Version int
	Default bool
}

type wslInstallPlan struct {
	Steps     []wslInstallStep
	ExpiresAt time.Time
}

type wslInstallStep struct {
	Message     string
	Timeout     time.Duration
	Command     []string
	RepairHints []string
}

type cachedBackendIP struct {
	distro    string
	value     string
	expiresAt time.Time
}

func NewWindowsWSL(opts WindowsWSLOptions) *WindowsWSLProvider {
	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	stdioDialer := opts.StdioDialer
	if stdioDialer == nil {
		stdioDialer = dialCommandStdio
	}
	return &WindowsWSLProvider{
		distro:        strings.TrimSpace(opts.Distro),
		runner:        runner,
		stdioDialer:   stdioDialer,
		ids:           opts.IDs,
		installPlans:  map[string]wslInstallPlan{},
		ipResolveGate: make(chan struct{}, 1),
	}
}

func (p *WindowsWSLProvider) SetDistro(distro string) {
	p.configMu.Lock()
	defer p.configMu.Unlock()
	distro = strings.TrimSpace(distro)
	if strings.EqualFold(p.distro, distro) {
		return
	}
	p.distro = distro
	p.clearBackendIPCache()
}

func (p *WindowsWSLProvider) ID() string {
	return windowsWSLID
}

func (p *WindowsWSLProvider) DisplayName() string {
	return windowsWSLDisplayName
}

func (p *WindowsWSLProvider) Type() string {
	return TypeWindowsWSL
}

func (p *WindowsWSLProvider) Platform() string {
	return PlatformWindows
}

func (p *WindowsWSLProvider) Detect(ctx context.Context) (*models.ProviderStatus, error) {
	status := &models.ProviderStatus{}
	if _, err := p.runner.LookPath(wslCommandName); err != nil {
		status.Problems = append(status.Problems, providerProblem(
			ProblemWSLMissing,
			"WSL is not installed or wsl.exe is not on PATH.",
			"Install WSL 2 with a Docker-capable Linux distribution, then reopen Cairn.",
			true,
		))
		return status, nil
	}

	defaultVersion, statusOK := p.detectDefaultWSLVersion(ctx)
	if statusOK && defaultVersion > 0 {
		status.BackendVersion = fmt.Sprintf("WSL %d", defaultVersion)
	}

	distros, ok, unavailable := p.listDistrosForDetect(ctx)
	if unavailable {
		status.Problems = append(status.Problems, providerProblem(
			ProblemWSLUnavailable,
			"WSL could not list installed distributions.",
			"Close stale WSL/Docker processes, run `wsl --shutdown`, then reopen Cairn.",
			true,
		))
		return status, nil
	}
	if !ok || len(distros) == 0 {
		status.Problems = append(status.Problems, providerProblem(
			ProblemUbuntuMissing,
			"No usable WSL distro was found.",
			"Install a WSL 2 Linux distro with Docker, or select one in Settings.",
			true,
		))
		return status, nil
	}

	configuredDistro := p.configuredDistro()
	selected, ok := selectWSLDistro(distros, configuredDistro)
	if !ok {
		status.Problems = append(status.Problems, providerProblem(
			ProblemUbuntuMissing,
			fmt.Sprintf("Configured WSL distro %q was not found.", configuredDistro),
			"Select an installed WSL 2 distro in Settings.",
			true,
		))
		return status, nil
	}
	p.SetDistro(selected.Name)

	if selected.Version != 2 {
		status.Problems = append(status.Problems, providerProblem(
			ProblemWSL2Required,
			fmt.Sprintf("WSL distro %q is version %d; WSL 2 is required.", selected.Name, selected.Version),
			fmt.Sprintf("Run `wsl --set-version %s 2`, then reopen Cairn.", selected.Name),
			true,
		))
		return status, nil
	}

	ubuntuFamily := false
	if release, ok := p.runWSLText(ctx, selected.Name, "sh", "-lc", "cat /etc/os-release"); ok {
		ubuntuFamily = isUbuntuOSRelease(release)
	}
	dockerInstallHint := "Install Docker Engine and the docker CLI inside the selected WSL distro."
	composeInstallHint := "Install the Docker Compose plugin inside the selected WSL distro."
	buildxInstallHint := "Install the Docker Buildx plugin inside the selected WSL distro."
	dockerStartHint := "Start Docker Engine inside the selected WSL distro with `sudo systemctl start docker`."
	if !ubuntuFamily {
		dockerInstallHint = "Install Docker Engine manually for this WSL distro, or select an Ubuntu-family distro if you want Cairn's automatic installer."
		composeInstallHint = "Install the Docker Compose plugin for this WSL distro, or use an Ubuntu-family distro for Cairn's automatic installer."
		buildxInstallHint = "Install the Docker Buildx plugin for this WSL distro, or use an Ubuntu-family distro for Cairn's automatic installer."
		dockerStartHint = "Start Docker Engine inside the selected WSL distro, or check that its service manager is configured."
	}

	systemdResult, systemdErr := p.runWSL(ctx, selected.Name, "test", "-d", "/run/systemd/system")
	if isWSLInvocationFailure(systemdResult, systemdErr) {
		status.Problems = append(status.Problems, providerProblem(
			ProblemWSLUnavailable,
			fmt.Sprintf("WSL could not execute commands in distro %q.", selected.Name),
			"Close stale WSL/Docker processes, run `wsl --shutdown`, then reopen Cairn.",
			true,
		))
		return status, nil
	}
	if systemdResult == nil || systemdResult.ExitCode != 0 {
		message := fmt.Sprintf("systemd is not enabled in WSL distro %q.", selected.Name)
		hint := "Enable systemd in /etc/wsl.conf, run `wsl --shutdown`, then reopen Cairn."
		if p.runWSLOK(ctx, selected.Name, "sh", "-lc", wslSystemdEnabledCommand) {
			message = fmt.Sprintf("systemd is enabled but not running yet in WSL distro %q.", selected.Name)
			hint = "Run `wsl --shutdown`, close any WSL shells, then reopen Cairn so systemd can start."
		}
		status.Problems = append(status.Problems, providerProblem(
			ProblemSystemdOff,
			message,
			hint,
			true,
		))
	}

	if target, ok := p.runWSLText(ctx, selected.Name, "sh", "-lc", "readlink -f /usr/bin/docker 2>/dev/null || true"); ok && isDockerDesktopWSLProxy(target) {
		status.Problems = append(status.Problems, providerProblem(
			ProblemDesktopIntegrationConflict,
			"Docker Desktop WSL integration is active for the selected distro.",
			"Disable Docker Desktop WSL integration for this distro and install Docker Engine inside it.",
			true,
		))
		return status, nil
	}

	if !p.runWSLOK(ctx, selected.Name, "sh", "-lc", "command -v docker >/dev/null 2>&1") {
		status.Problems = append(status.Problems, providerProblem(
			ProblemDockerMissing,
			fmt.Sprintf("Docker CLI is missing inside WSL distro %q.", selected.Name),
			dockerInstallHint,
			true,
		))
		return status, nil
	}
	status.DockerInstalled = true

	status.CurrentContext = p.backendIdentity()
	if composeVersion, ok := p.runWSLText(ctx, selected.Name, "docker", "--host", wslDockerSocketHost, "compose", "version", "--short"); ok {
		status.ComposeInstalled = true
		status.ComposeVersion = normalizeDockerVersion(composeVersion)
	} else {
		status.Problems = append(status.Problems, providerProblem(
			ProblemComposeMissing,
			"Docker Compose plugin is missing inside the selected WSL distro.",
			composeInstallHint,
			true,
		))
	}
	if buildxVersion, ok := p.runWSLText(ctx, selected.Name, "docker", "--host", wslDockerSocketHost, "buildx", "version"); ok {
		status.BuildxInstalled = true
		status.BackendVersion = normalizeDockerVersion(buildxVersion)
	} else {
		status.Problems = append(status.Problems, providerProblem(
			ProblemBuildxMissing,
			"Docker Buildx plugin is missing inside the selected WSL distro.",
			buildxInstallHint,
			true,
		))
	}
	if ubuntuFamily && (status.DockerInstalled || status.ComposeInstalled || status.BuildxInstalled) {
		if outdated, ok := p.detectDockerPackageUpdates(ctx, selected.Name); ok && len(outdated) > 0 {
			status.Warnings = append(status.Warnings, dockerPackagesOutdatedWarning(outdated))
		}
	}
	if dockerVersion, ok := p.runWSLText(ctx, selected.Name, "docker", "--host", wslDockerSocketHost, "info", "--format", "{{.ServerVersion}}"); ok {
		status.DockerRunning = true
		status.DockerVersion = normalizeDockerVersion(dockerVersion)
		status.DockerHost = "wsl+stdio://" + selected.Name
	} else {
		status.Problems = append(status.Problems, providerProblem(
			ProblemDockerDown,
			"Docker daemon is not reachable inside the selected WSL distro.",
			dockerStartHint,
			true,
		))
	}
	status.NVIDIAGPUDetected = p.wslNVIDIAGPUAvailable(ctx, selected.Name)
	if status.NVIDIAGPUDetected && status.DockerRunning {
		status.NVIDIAContainerRuntime = p.wslDockerNVIDIARuntimeAvailable(ctx, selected.Name)
		if !status.NVIDIAContainerRuntime {
			status.Warnings = append(status.Warnings, models.ProviderWarning{
				Code:    WarningNVIDIARuntimeMissing,
				Message: "An NVIDIA GPU is visible in WSL, but Docker is not configured with the NVIDIA container runtime.",
			})
		}
	}

	status.Installed = status.DockerInstalled && status.ComposeInstalled && status.BuildxInstalled
	status.Running = status.DockerRunning
	status.Healthy = status.Installed && status.Running && !hasBlockingProblem(status.Problems)
	return status, nil
}

func (p *WindowsWSLProvider) ListDistros(ctx context.Context) ([]models.WSLDistroInfo, error) {
	if _, err := p.runner.LookPath(wslCommandName); err != nil {
		return nil, apperror.New(apperror.ProviderNotReady, "WSL is not installed or wsl.exe is not on PATH")
	}
	distros, ok, unavailable := p.listDistrosForDetect(ctx)
	if unavailable {
		return nil, apperror.New(apperror.ProviderNotReady, "WSL could not list installed distributions")
	}
	if !ok {
		return nil, apperror.New(apperror.ProviderNotReady, "WSL distros are not available")
	}
	result := make([]models.WSLDistroInfo, 0, len(distros))
	for _, distro := range distros {
		result = append(result, models.WSLDistroInfo{
			Name:    distro.Name,
			State:   distro.State,
			Version: distro.Version,
			Default: distro.Default,
		})
	}
	return result, nil
}

func (p *WindowsWSLProvider) PlanInstall(_ context.Context, opts models.InstallOptions) (*models.CommandPlan, error) {
	distro := strings.TrimSpace(opts.Extra["distro"])
	if distro == "" {
		distro = p.configuredDistro()
	}
	distribution := strings.TrimSpace(opts.Extra["distribution"])
	if distribution == "" {
		distribution = defaultWSLDistro
	}
	steps := buildWSLInstallStepsFor(distro, distribution)
	planID, err := p.ids.NewPlanID()
	if err != nil {
		return nil, err
	}
	commands := make([]models.PlannedCommand, 0, len(steps))
	for index, step := range steps {
		commands = append(commands, models.PlannedCommand{
			Order:       index + 1,
			Command:     displayCommand(step.Command),
			Risk:        models.RiskNeedsConfirmation,
			Explanation: step.Message,
		})
	}
	plan := &models.CommandPlan{
		PlanID:   planID,
		Title:    "Install or update Docker Engine in Ubuntu on WSL",
		Risk:     models.RiskNeedsConfirmation,
		Commands: commands,
		Effects: []string{
			"Enable or verify WSL and the selected Ubuntu distro.",
			"Enable systemd in the selected distro and restart WSL if needed.",
			"Install or upgrade Docker Engine, containerd, Compose, and Buildx from Docker's official apt repository.",
			"Add the WSL user to the docker group; a WSL restart may be required before group membership applies.",
			"Configure NVIDIA Container Toolkit when an NVIDIA GPU is exposed to WSL.",
			"Enable and start the Docker service, then verify Docker, Compose, Buildx, and hello-world.",
		},
		ExpiresAt: time.Now().UTC().Add(security.DefaultPlanTTL),
	}
	p.installMu.Lock()
	p.pruneExpiredInstallPlansLocked(time.Now().UTC())
	p.installPlans[planID] = wslInstallPlan{Steps: steps, ExpiresAt: plan.ExpiresAt}
	p.installMu.Unlock()
	return plan, nil
}

func (p *WindowsWSLProvider) ExecuteInstallStep(ctx context.Context, planID string, step int, progress chan<- InstallProgress) error {
	now := time.Now().UTC()
	p.installMu.Lock()
	p.pruneExpiredInstallPlansLocked(now)
	plan, ok := p.installPlans[planID]
	if ok && !plan.ExpiresAt.IsZero() && now.After(plan.ExpiresAt) {
		delete(p.installPlans, planID)
		ok = false
	}
	p.installMu.Unlock()
	if !ok || step < 0 || step >= len(plan.Steps) {
		return apperror.New(apperror.PlanExpired, "Install plan expired or was not found")
	}
	installStep := plan.Steps[step]
	sendInstallProgress(progress, step+1, len(plan.Steps), "Running: "+installStep.Message, false)
	result, err := p.runner.Run(ctx, installStep.Timeout, installStep.Command[0], installStep.Command[1:]...)
	if err != nil || result == nil || result.ExitCode != 0 {
		detail := commandFailureDetail(result, err)
		opts := []apperror.Option{apperror.WithDetail(detail)}
		if len(installStep.RepairHints) > 0 {
			opts = append(opts, apperror.WithRepairHints(installStep.RepairHints...))
		}
		return apperror.Wrap(apperror.ProviderNotReady, "WSL install step failed", err, opts...)
	}
	if step == len(plan.Steps)-1 {
		p.installMu.Lock()
		delete(p.installPlans, planID)
		p.installMu.Unlock()
	}
	sendInstallProgress(progress, step+1, len(plan.Steps), "Done: "+installStep.Message, false)
	return nil
}

func (p *WindowsWSLProvider) pruneExpiredInstallPlansLocked(now time.Time) {
	for id, plan := range p.installPlans {
		if !plan.ExpiresAt.IsZero() && now.After(plan.ExpiresAt) {
			delete(p.installPlans, id)
		}
	}
}

func (p *WindowsWSLProvider) DiscardInstallPlan(planID string) {
	p.installMu.Lock()
	delete(p.installPlans, planID)
	p.installMu.Unlock()
}

func (p *WindowsWSLProvider) Start(ctx context.Context) error {
	_, err := p.runWSLAsRoot(ctx, p.configuredDistro(), "systemctl", "start", "docker")
	return err
}

func (p *WindowsWSLProvider) Stop(ctx context.Context) error {
	_, err := p.runWSLAsRoot(ctx, p.configuredDistro(), "systemctl", "stop", "docker")
	return err
}

func (p *WindowsWSLProvider) Restart(ctx context.Context) error {
	_, err := p.runWSLAsRoot(ctx, p.configuredDistro(), "systemctl", "restart", "docker")
	return err
}

func (p *WindowsWSLProvider) DockerHost(context.Context) (string, error) {
	return wslDockerSocketHost, nil
}

func (p *WindowsWSLProvider) DockerDialContext(ctx context.Context) (func(context.Context, string, string) (net.Conn, error), error) {
	command, err := p.dockerDialCommand(ctx)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return p.stdioDialer(ctx, command)
	}, nil
}

// DialStream dials a TCP connection to a published port inside the selected WSL
// distro. The address can change across WSL restarts, so it is resolved fresh
// per connection.
func (p *WindowsWSLProvider) DialStream(ctx context.Context, port int) (net.Conn, error) {
	return p.dialBackendPort(ctx, "tcp", port)
}

// DialPacket dials a UDP datagram connection to a published port inside the
// selected WSL distro. UDP cannot be relayed over a stdio stream without losing
// datagram boundaries, so it dials the distro IP directly. The address can
// change across WSL restarts, so it is resolved fresh per session.
func (p *WindowsWSLProvider) DialPacket(ctx context.Context, port int) (net.Conn, error) {
	return p.dialBackendPort(ctx, "udp", port)
}

func (p *WindowsWSLProvider) dialBackendPort(ctx context.Context, network string, port int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, wslBackendPortDialTimeout)
	defer cancel()
	ip, err := p.backendIP(ctx)
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip, strconv.Itoa(port)))
	if err == nil {
		return conn, nil
	}
	p.clearBackendIPCache()
	ip, resolveErr := p.backendIP(ctx)
	if resolveErr != nil {
		return nil, err
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort(ip, strconv.Itoa(port)))
}

func (p *WindowsWSLProvider) backendIP(ctx context.Context) (string, error) {
	// A browser commonly opens several forwarded connections at once. Only
	// one of them needs to launch WSL to refresh an expired address.
	select {
	case p.ipResolveGate <- struct{}{}:
		defer func() { <-p.ipResolveGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	distro := p.configuredDistro()
	p.ipCacheMu.Lock()
	if p.ipCache.distro == distro && p.ipCache.value != "" && time.Now().Before(p.ipCache.expiresAt) {
		value := p.ipCache.value
		p.ipCacheMu.Unlock()
		return value, nil
	}
	p.ipCacheMu.Unlock()

	if output, ok := p.runWSLText(ctx, distro, "sh", "-lc", wslDefaultRouteIPCommand); ok {
		if value := firstUsableBackendIPv4(output); value != "" {
			p.cacheBackendIP(distro, value)
			return value, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if output, ok := p.runWSLText(ctx, distro, "sh", "-lc", wslHostnameIPsCommand); ok {
		if value := firstUsableBackendIPv4(output); value != "" {
			p.cacheBackendIP(distro, value)
			return value, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "", apperror.New(apperror.ProviderNotReady, "Could not resolve the WSL distro IP for port forwarding")
}

func (p *WindowsWSLProvider) cacheBackendIP(distro, value string) {
	p.ipCacheMu.Lock()
	p.ipCache = cachedBackendIP{
		distro:    distro,
		value:     value,
		expiresAt: time.Now().Add(wslBackendIPCacheTTL),
	}
	p.ipCacheMu.Unlock()
}

func firstUsableBackendIPv4(output string) string {
	for field := range strings.FieldsSeq(output) {
		if ip := net.ParseIP(strings.TrimSpace(field)); ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	return ""
}

func (p *WindowsWSLProvider) clearBackendIPCache() {
	p.ipCacheMu.Lock()
	p.ipCache = cachedBackendIP{}
	p.ipCacheMu.Unlock()
}

func (p *WindowsWSLProvider) DockerContext(context.Context) (string, error) {
	return p.backendIdentity(), nil
}

func (p *WindowsWSLProvider) BackendIdentity(context.Context) (string, error) {
	return p.backendIdentity(), nil
}

func (p *WindowsWSLProvider) backendIdentity() string {
	identity, ok := runtimescope.WindowsWSLContextV1(p.configuredDistro())
	if !ok {
		return ""
	}
	return identity
}

func (p *WindowsWSLProvider) RunDocker(ctx context.Context, args ...string) (*CommandResult, error) {
	command := []string{"docker", "--host", wslDockerSocketHost}
	return p.runWSLWithTimeout(ctx, dockerOperationTimeout, p.configuredDistro(), append(command, escapeWSLArgs(args)...)...)
}

func (p *WindowsWSLProvider) RunDockerWithInput(ctx context.Context, input string, args ...string) (*CommandResult, error) {
	command := []string{"docker", "--host", wslDockerSocketHost}
	return p.runWSLWithOptions(ctx, dockerOperationTimeout, input, p.configuredDistro(), append(command, escapeWSLArgs(args)...)...)
}

func (p *WindowsWSLProvider) RunBackendCommand(ctx context.Context, input string, args ...string) (*CommandResult, error) {
	if len(args) == 0 {
		return nil, apperror.New(apperror.Conflict, "Backend command is required")
	}
	return p.runWSLWithOptions(ctx, wslCommandTimeout, input, p.configuredDistro(), args...)
}

func (p *WindowsWSLProvider) RunCompose(ctx context.Context, workdir string, args ...string) (*CommandResult, error) {
	return p.RunComposeEnv(ctx, workdir, nil, args...)
}

func (p *WindowsWSLProvider) RunComposeEnv(ctx context.Context, workdir string, env []string, args ...string) (*CommandResult, error) {
	composeArgs := append([]string{"--host", wslDockerSocketHost, "compose"}, args...)
	timeout := composeTimeoutForArgs(args)
	if strings.TrimSpace(workdir) == "" {
		if len(env) == 0 {
			return p.runWSLWithTimeout(ctx, timeout, p.configuredDistro(), append([]string{"docker"}, composeArgs...)...)
		}
		shellCommand := shellEnvExports(env) + "exec docker " + shellJoin(composeArgs)
		return p.runWSLWithTimeout(ctx, timeout, p.configuredDistro(), "sh", "-lc", shellCommand)
	}
	backendWorkdir, err := p.MapPathToBackend(workdir)
	if err != nil {
		return nil, err
	}
	shellCommand := shellEnvExports(env) + "cd " + shellQuote(backendWorkdir) + " && exec docker " + shellJoin(composeArgs)
	result, err := p.runWSLWithTimeout(ctx, timeout, p.configuredDistro(), "sh", "-lc", shellCommand)
	if result != nil {
		result.Workdir = backendWorkdir
	}
	return result, err
}

func (p *WindowsWSLProvider) HostShellCommand(models.TerminalOptions) ([]string, error) {
	if _, err := p.runner.LookPath("pwsh"); err == nil {
		return []string{"pwsh"}, nil
	}
	return []string{"powershell.exe"}, nil
}

func (p *WindowsWSLProvider) BackendShellCommand(opts models.TerminalOptions) ([]string, error) {
	shell := strings.TrimSpace(opts.Shell)
	if shell == "" {
		shell = "/bin/bash"
	}
	argv := []string{wslCommandName, "-d", p.configuredDistro()}
	if workdir := strings.TrimSpace(opts.WorkingDir); workdir != "" {
		backendWorkdir, err := p.MapPathToBackend(workdir)
		if err != nil {
			return nil, err
		}
		argv = append(argv, "--cd", backendWorkdir)
	}
	argv = append(argv, "--", shell)
	return argv, nil
}

func (p *WindowsWSLProvider) MapPathToBackend(hostPath string) (string, error) {
	value := strings.TrimSpace(hostPath)
	if value == "" {
		return "", errors.New("path is empty")
	}
	if strings.HasPrefix(value, "/") {
		return value, nil
	}
	if backend, ok := p.mapWSLUNCToBackend(value); ok {
		return backend, nil
	}
	if backend, ok := normalizeBackslashBackendPath(value); ok {
		return backend, nil
	}
	if windowsDrivePathPattern.MatchString(value) {
		drive := strings.ToLower(value[:1])
		rest := strings.TrimLeft(value[2:], `\/`)
		rest = strings.ReplaceAll(rest, `\`, "/")
		if rest == "" {
			return "/mnt/" + drive, nil
		}
		return "/mnt/" + drive + "/" + rest, nil
	}
	return "", fmt.Errorf("cannot map host path %q to WSL backend path", hostPath)
}

func (p *WindowsWSLProvider) MapPathToHost(backendPath string) (string, error) {
	value := strings.TrimSpace(backendPath)
	if value == "" {
		return "", errors.New("path is empty")
	}
	if windowsDrivePathPattern.MatchString(value) || strings.HasPrefix(value, `\\`) {
		return value, nil
	}
	if backend, ok := normalizeBackslashBackendPath(value); ok {
		value = backend
	}
	if strings.HasPrefix(value, "/mnt/") && len(value) >= len("/mnt/x") {
		drive := value[len("/mnt/")]
		if isASCIILetter(drive) && (len(value) == len("/mnt/x") || value[len("/mnt/x")] == '/') {
			prefix := strings.ToUpper(string(drive)) + `:\`
			rest := strings.TrimPrefix(value[len("/mnt/x"):], "/")
			if rest == "" {
				return prefix, nil
			}
			return prefix + strings.ReplaceAll(rest, "/", `\`), nil
		}
	}
	if trimmed, ok := strings.CutPrefix(value, "/"); ok {
		if trimmed == "" {
			return `\\wsl$\` + p.configuredDistro(), nil
		}
		return `\\wsl$\` + p.configuredDistro() + `\` + strings.ReplaceAll(trimmed, "/", `\`), nil
	}
	return "", fmt.Errorf("cannot map backend path %q to Windows host path", backendPath)
}

func normalizeBackslashBackendPath(value string) (string, bool) {
	if !strings.HasPrefix(value, `\`) || strings.HasPrefix(value, `\\`) {
		return "", false
	}
	normalized := "/" + strings.ReplaceAll(strings.TrimLeft(value, `\`), `\`, "/")
	if normalized == "/" {
		return normalized, true
	}
	return normalized, true
}

func (p *WindowsWSLProvider) configuredDistro() string {
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	if strings.TrimSpace(p.distro) != "" {
		return strings.TrimSpace(p.distro)
	}
	return defaultWSLDistro
}

func (p *WindowsWSLProvider) detectDefaultWSLVersion(ctx context.Context) (int, bool) {
	result, err := p.runner.Run(ctx, wslCommandTimeout, wslCommandName, "--status")
	if err != nil || result == nil || result.ExitCode != 0 || result.StdoutTruncated {
		return 0, false
	}
	return parseWSLDefaultVersion(result.Stdout)
}

func (p *WindowsWSLProvider) listDistrosForDetect(ctx context.Context) ([]wslDistro, bool, bool) {
	result, err := p.runner.Run(ctx, wslCommandTimeout, wslCommandName, "-l", "-v")
	if isWSLInvocationFailure(result, err) {
		return nil, false, true
	}
	if err != nil || result == nil || result.ExitCode != 0 || result.StdoutTruncated {
		return nil, false, false
	}
	distros, err := parseWSLListVerbose(result.Stdout)
	return distros, err == nil, false
}

func (p *WindowsWSLProvider) runWSLOK(ctx context.Context, distro string, args ...string) bool {
	result, err := p.runWSL(ctx, distro, args...)
	return err == nil && result != nil && result.ExitCode == 0
}

func (p *WindowsWSLProvider) runWSLText(ctx context.Context, distro string, args ...string) (string, bool) {
	result, err := p.runWSL(ctx, distro, args...)
	if err != nil || result == nil || result.ExitCode != 0 || result.StdoutTruncated {
		return "", false
	}
	return strings.TrimSpace(decodeWSLOutput(result.Stdout)), true
}

func (p *WindowsWSLProvider) detectDockerPackageUpdates(ctx context.Context, distro string) ([]string, bool) {
	command := "apt-cache policy " + strings.Join(dockerAptPackages, " ")
	output, ok := p.runWSLText(ctx, distro, "sh", "-lc", command)
	if !ok {
		return nil, false
	}
	return aptPolicyOutdatedPackages(output), true
}

func (p *WindowsWSLProvider) wslNVIDIAGPUAvailable(ctx context.Context, distro string) bool {
	return p.runWSLOK(ctx, distro, "sh", "-lc", wslNVIDIAGPUCheckCommand)
}

func (p *WindowsWSLProvider) wslDockerNVIDIARuntimeAvailable(ctx context.Context, distro string) bool {
	return p.runWSLOK(ctx, distro, "sh", "-lc", wslNVIDIARuntimeCheckCommand)
}

func (p *WindowsWSLProvider) runWSL(ctx context.Context, distro string, args ...string) (*CommandResult, error) {
	return p.runWSLWithTimeout(ctx, wslCommandTimeout, distro, args...)
}

func (p *WindowsWSLProvider) runWSLAsRoot(ctx context.Context, distro string, args ...string) (*CommandResult, error) {
	return p.runWSLWithOptionsAndUser(ctx, wslCommandTimeout, "", distro, "root", args...)
}

func (p *WindowsWSLProvider) runWSLWithTimeout(ctx context.Context, timeout time.Duration, distro string, args ...string) (*CommandResult, error) {
	return p.runWSLWithOptions(ctx, timeout, "", distro, args...)
}

func (p *WindowsWSLProvider) runWSLWithOptions(ctx context.Context, timeout time.Duration, input string, distro string, args ...string) (*CommandResult, error) {
	return p.runWSLWithOptionsAndUser(ctx, timeout, input, distro, "", args...)
}

func (p *WindowsWSLProvider) runWSLWithOptionsAndUser(ctx context.Context, timeout time.Duration, input string, distro string, user string, args ...string) (*CommandResult, error) {
	wslArgs := []string{"-d", distro}
	if strings.TrimSpace(user) != "" {
		wslArgs = append(wslArgs, "-u", strings.TrimSpace(user))
	}
	wslArgs = append(wslArgs, "--")
	wslArgs = append(wslArgs, args...)
	if runner, ok := p.runner.(OptionsCommandRunner); ok {
		return runner.RunWithOptions(ctx, CommandRunOptions{
			Timeout: timeout,
			Stdin:   input,
		}, wslCommandName, wslArgs...)
	}
	return p.runner.Run(ctx, timeout, wslCommandName, wslArgs...)
}

func isWSLInvocationFailure(result *CommandResult, err error) bool {
	if err == nil {
		return false
	}
	if result == nil || result.ExitCode == -1 {
		return true
	}
	detail := strings.ToLower(decodeWSLOutput(commandFailureDetail(result, err)))
	return strings.Contains(detail, "wsl/service/") ||
		strings.Contains(detail, "lacked sufficient buffer space") ||
		strings.Contains(detail, "queue was full")
}

func (p *WindowsWSLProvider) dockerDialCommand(ctx context.Context) ([]string, error) {
	// Both transports need the same WSL launcher. A stalled launcher must
	// not trigger a second full timeout while checking the fallback.
	ctx, cancel := context.WithTimeout(ctx, wslCommandTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	distro := p.configuredDistro()
	result, err := p.runWSL(ctx, distro, "docker", "--host", wslDockerSocketHost, "system", "dial-stdio", "--help")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && result != nil && result.ExitCode == 0 {
		return []string{wslCommandName, "-d", distro, "--", "docker", "--host", wslDockerSocketHost, "system", "dial-stdio"}, nil
	}
	if isWSLInvocationFailure(result, err) {
		return nil, apperror.Wrap(apperror.ProviderNotReady, "WSL could not start the Docker API transport", err)
	}
	hasSocat := p.runWSLOK(ctx, distro, "sh", "-lc", "command -v socat >/dev/null 2>&1")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hasSocat {
		return []string{wslCommandName, "-d", distro, "--", "socat", "UNIX-CONNECT:/var/run/docker.sock", "-"}, nil
	}
	return nil, apperror.New(
		apperror.ProviderNotReady,
		"WSL Docker API transport is not available",
		apperror.WithRepairHints(
			"Install or upgrade the Docker CLI inside the selected WSL distro.",
			"Install socat inside the selected WSL distro if docker system dial-stdio is unavailable.",
		),
	)
}

func (p *WindowsWSLProvider) mapWSLUNCToBackend(value string) (string, bool) {
	normalized := strings.ReplaceAll(value, "/", `\`)
	if !strings.HasPrefix(normalized, `\\`) {
		return "", false
	}
	parts := strings.Split(normalized, `\`)
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			filtered = append(filtered, part)
		}
	}
	if len(filtered) < 2 {
		return "", false
	}
	server := strings.ToLower(filtered[0])
	if server != "wsl$" && server != "wsl.localhost" {
		return "", false
	}
	if !strings.EqualFold(filtered[1], p.configuredDistro()) {
		return "", false
	}
	if len(filtered) == 2 {
		return "/", true
	}
	return "/" + strings.Join(filtered[2:], "/"), true
}

func parseWSLDefaultVersion(output string) (int, bool) {
	decoded := decodeWSLOutput(output)
	for line := range strings.SplitSeq(decoded, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "Default Version") {
			continue
		}
		version, err := strconv.Atoi(strings.TrimSpace(value))
		return version, err == nil
	}
	return 0, false
}

func parseWSLListVerbose(output string) ([]wslDistro, error) {
	decoded := decodeWSLOutput(output)
	distros := []wslDistro{}
	for line := range strings.SplitSeq(decoded, "\n") {
		line = strings.TrimSpace(strings.Trim(line, "\ufeff"))
		if line == "" || isWSLListVerboseHeader(line) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		distro := wslDistro{}
		if fields[0] == "*" {
			distro.Default = true
			fields = fields[1:]
		} else if strings.HasPrefix(fields[0], "*") {
			distro.Default = true
			fields[0] = strings.TrimPrefix(fields[0], "*")
		}
		if len(fields) < 3 {
			continue
		}
		version, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil {
			continue
		}
		distro.Version = version
		distro.State = fields[len(fields)-2]
		distro.Name = strings.Join(fields[:len(fields)-2], " ")
		if isDockerDesktopDistro(distro.Name) {
			continue
		}
		distros = append(distros, distro)
	}
	if len(distros) == 0 {
		return nil, errors.New("no WSL distros parsed")
	}
	return distros, nil
}

func isWSLListVerboseHeader(line string) bool {
	fields := strings.Fields(strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(line, "*"))))
	return len(fields) >= 3 && fields[0] == "NAME" && fields[1] == "STATE" && fields[2] == "VERSION"
}

func selectWSLDistro(distros []wslDistro, configured string) (wslDistro, bool) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		for _, distro := range distros {
			if strings.EqualFold(distro.Name, configured) {
				return distro, true
			}
		}
		if !strings.EqualFold(configured, defaultWSLDistro) {
			return wslDistro{}, false
		}
	}
	for _, distro := range distros {
		if strings.EqualFold(distro.Name, defaultWSLDistro) {
			return distro, true
		}
	}
	for _, distro := range distros {
		if strings.Contains(strings.ToLower(distro.Name), "ubuntu") {
			return distro, true
		}
	}
	for _, distro := range distros {
		if distro.Default {
			return distro, true
		}
	}
	return distros[0], len(distros) > 0
}

func isDockerDesktopDistro(name string) bool {
	normalized := strings.ToLower(strings.TrimSpace(name))
	return normalized == "docker-desktop" || normalized == "docker-desktop-data"
}

func isUbuntuOSRelease(output string) bool {
	values := map[string]string{}
	for line := range strings.SplitSeq(decodeWSLOutput(output), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		values[strings.ToUpper(key)] = strings.ToLower(value)
	}
	if values["ID"] == "ubuntu" {
		return true
	}
	return strings.Contains(values["ID_LIKE"], "ubuntu")
}

func isDockerDesktopWSLProxy(target string) bool {
	return strings.HasPrefix(strings.TrimSpace(target), "/mnt/wsl/docker-desktop/")
}

func decodeWSLOutput(output string) string {
	raw := []byte(output)
	if len(raw) < 2 || !looksUTF16LE(raw) {
		return strings.ReplaceAll(output, "\x00", "")
	}
	if len(raw)%2 == 1 {
		raw = raw[:len(raw)-1]
	}
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		unit := binary.LittleEndian.Uint16(raw[i : i+2])
		if unit == utf8.RuneError || unit == 0 {
			continue
		}
		if len(units) == 0 && unit == 0xfeff {
			continue
		}
		units = append(units, unit)
	}
	return string(utf16.Decode(units))
}

func looksUTF16LE(raw []byte) bool {
	if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xfe {
		return true
	}
	nuls := 0
	for i := 1; i < len(raw); i += 2 {
		if raw[i] == 0 {
			nuls++
		}
	}
	return nuls > len(raw)/4
}

func isASCIILetter(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z')
}

func shellJoin(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func shellEnvExports(env []string) string {
	exports := make([]string, 0, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		if !ok || !isShellEnvName(key) {
			continue
		}
		exports = append(exports, "export "+key+"="+shellQuote(value))
	}
	if len(exports) == 0 {
		return ""
	}
	return strings.Join(exports, "; ") + "; "
}

func isShellEnvName(value string) bool {
	if value == "" {
		return false
	}
	for index, r := range value {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		if index > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func buildWSLInstallSteps(distro string) []wslInstallStep {
	return buildWSLInstallStepsFor(distro, defaultWSLDistro)
}

func buildWSLInstallStepsFor(distro string, distribution string) []wslInstallStep {
	if strings.TrimSpace(distro) == "" {
		distro = defaultWSLDistro
	}
	if strings.TrimSpace(distribution) == "" {
		distribution = defaultWSLDistro
	}
	systemdCommand := strings.Join([]string{
		`set -e`,
		`rm -f /etc/wsl.conf.cairn-tmp`,
		`trap 'rm -f /etc/wsl.conf.cairn-tmp' EXIT`,
		`if [ -f /etc/wsl.conf ]; then awk 'BEGIN{inboot=0;wrote=0;sawboot=0} /^\[boot\][[:space:]]*$/{if(inboot&&!wrote){print "systemd=true";wrote=1} inboot=1;sawboot=1;print;next} /^\[.*\][[:space:]]*$/{if(inboot&&!wrote){print "systemd=true";wrote=1} inboot=0;print;next} inboot&&/^[[:space:]]*systemd[[:space:]]*=/{if(!wrote){print "systemd=true";wrote=1} next} {print} END{if(inboot&&!wrote) print "systemd=true"; if(!sawboot) print "[boot]\nsystemd=true"}' /etc/wsl.conf > /etc/wsl.conf.cairn-tmp; else printf "[boot]\nsystemd=true\n" > /etc/wsl.conf.cairn-tmp; fi`,
		`install -m 0644 /etc/wsl.conf.cairn-tmp /etc/wsl.conf`,
	}, " && ")
	dockerAptCommand := strings.Join([]string{
		"set -e",
		dockerAptSourceCleanupCommand(),
		"apt-get update",
		"apt-get install -y ca-certificates curl gnupg",
		"install -m 0755 -d /etc/apt/keyrings",
		"rm -f /etc/apt/keyrings/docker.gpg",
		"curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg",
		"chmod a+r /etc/apt/keyrings/docker.gpg",
		dockerAptSourceWriteCommand(),
		"apt-get update",
		// socat backs the Docker socket dial-stdio fallback on older engines, so
		// install it unconditionally.
		"apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin socat",
	}, " && ")
	nvidiaToolkitCommand := strings.Join([]string{
		"set -e",
		`if ! ` + wslNVIDIAGPUCheckCommand + `; then echo "No NVIDIA GPU is exposed to WSL; skipping NVIDIA Container Toolkit."; exit 0; fi`,
		`if ` + wslNVIDIARuntimeCheckCommand + `; then echo "NVIDIA container runtime is already configured."; exit 0; fi`,
		"apt-get update",
		"apt-get install -y --no-install-recommends ca-certificates curl gnupg",
		"rm -f /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg /etc/apt/sources.list.d/nvidia-container-toolkit.list",
		"curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey | gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg",
		`curl -s -L https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' > /etc/apt/sources.list.d/nvidia-container-toolkit.list`,
		"apt-get update",
		"apt-get install -y --no-install-recommends nvidia-container-toolkit",
		"nvidia-ctk runtime configure --runtime=docker",
		"systemctl restart docker",
		wslNVIDIARuntimeCheckCommand,
	}, " && ")
	groupCommand := `user="$(getent passwd 1000 | cut -d: -f1)"; if [ -z "$user" ]; then echo "No non-root WSL user was found for docker group membership." >&2; exit 1; fi; usermod -aG docker "$user"`
	verifyCommand := strings.Join([]string{
		"docker --host " + wslDockerSocketHost + " info >/dev/null",
		"docker --host " + wslDockerSocketHost + " compose version",
		"docker --host " + wslDockerSocketHost + " buildx version",
		"docker --host " + wslDockerSocketHost + " run --rm hello-world",
	}, " && ")
	return []wslInstallStep{
		{
			Message: "Enable WSL without installing a distribution",
			Timeout: 5 * time.Minute,
			Command: powerShellCommand(wslEnableScript()),
			RepairHints: []string{
				"Approve the Windows elevation prompt if it appears.",
				"Restart Windows if WSL reports that a reboot is required, then reopen Cairn and run the installer again.",
			},
		},
		{
			Message: "Install the selected Ubuntu WSL distribution",
			Timeout: 20 * time.Minute,
			Command: powerShellCommand(wslInstallDistroScript(distro, distribution)),
			RepairHints: []string{
				"Check network access to the Microsoft Store or use the WSL web-download option outside Cairn.",
				"If the distro setup window asks for a UNIX user, finish that setup and then retry the install plan.",
			},
		},
		{
			Message: "Ensure the selected distribution runs as WSL2",
			Timeout: 10 * time.Minute,
			Command: powerShellCommand(wslEnsureVersion2Script(distro)),
			RepairHints: []string{
				"Enable virtualization in firmware and make sure the Virtual Machine Platform Windows feature is installed.",
				"Restart Windows after changing WSL feature or virtualization settings.",
			},
		},
		{
			Message: "Enable systemd inside the selected distribution",
			Timeout: wslCommandTimeout,
			Command: []string{wslCommandName, "-d", distro, "-u", "root", "--", "sh", "-lc", systemdCommand},
			RepairHints: []string{
				"Initialize the Ubuntu distro if WSL reports that the distribution is not ready.",
				"Retry after closing all shells that are currently using the distro.",
			},
		},
		{
			Message: "Restart WSL so systemd configuration takes effect",
			Timeout: wslCommandTimeout,
			Command: []string{wslCommandName, "--shutdown"},
			RepairHints: []string{
				"Close running shells or terminals attached to WSL, then retry.",
			},
		},
		{
			Message: "Install or upgrade Docker Engine, containerd, Compose, and Buildx from Docker's apt repository",
			Timeout: wslInstallTimeout,
			Command: []string{wslCommandName, "-d", distro, "-u", "root", "--", "sh", "-lc", escapeWSLCommandDollars(dockerAptCommand)},
			RepairHints: []string{
				"Check internet access from inside WSL and retry.",
				"If apt is locked, wait for the other package operation to finish and retry.",
			},
		},
		{
			Message: "Add the WSL user to the docker group",
			Timeout: wslCommandTimeout,
			Command: []string{wslCommandName, "-d", distro, "-u", "root", "--", "sh", "-lc", escapeWSLCommandDollars(groupCommand)},
			RepairHints: []string{
				"Finish the Ubuntu first-run user setup, then retry.",
				"Restart WSL after the group change if Docker access is still denied.",
			},
		},
		{
			Message: "Restart the selected WSL distro so docker group membership applies",
			Timeout: wslCommandTimeout,
			Command: []string{wslCommandName, "--terminate", distro},
			RepairHints: []string{
				"Close running shells or terminals attached to the selected WSL distro, then retry.",
			},
		},
		{
			Message: "Enable and start the Docker service",
			Timeout: wslServiceTimeout,
			Command: []string{wslCommandName, "-d", distro, "-u", "root", "--", "sh", "-lc", "systemctl enable --now docker"},
			RepairHints: []string{
				"Make sure systemd is enabled in /etc/wsl.conf, terminate the distro, and retry.",
			},
		},
		{
			Message: "Install NVIDIA Container Toolkit when a WSL GPU is available",
			Timeout: wslInstallTimeout,
			Command: []string{wslCommandName, "-d", distro, "-u", "root", "--", "sh", "-lc", escapeWSLCommandDollars(nvidiaToolkitCommand)},
			RepairHints: []string{
				"Install or update the Windows NVIDIA driver; do not install Linux NVIDIA display drivers inside WSL.",
				"Check internet access to nvidia.github.io from inside WSL and retry.",
				"Run `nvidia-smi` inside WSL to confirm the GPU is exposed before retrying.",
			},
		},
		{
			Message: "Verify Docker Engine, Compose, Buildx, and hello-world",
			Timeout: 5 * time.Minute,
			Command: []string{wslCommandName, "-d", distro, "--", "sh", "-lc", verifyCommand},
			RepairHints: []string{
				"Restart the selected WSL distro so docker group membership applies, then retry verification.",
				"Run `docker info` inside the WSL distro to inspect daemon or permission errors.",
			},
		},
	}
}

func displayCommand(command []string) string {
	return shellJoin(command)
}

func powerShellCommand(script string) []string {
	return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script}
}

func wslEnableScript() string {
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`$wsl = (Get-Command wsl.exe -ErrorAction Stop).Source`,
		`& $wsl --status *> $null`,
		`if ($LASTEXITCODE -eq 0) { Write-Output 'WSL is already available.'; exit 0 }`,
		`& $wsl --install --no-distribution`,
		`exit $LASTEXITCODE`,
	}, "; ")
}

func wslInstallDistroScript(distro string, distribution string) string {
	name := psSingleQuote(distro)
	source := psSingleQuote(distribution)
	args := fmt.Sprintf(`$wslArgs = @('--install', %s)`, source)
	if !strings.EqualFold(strings.TrimSpace(distro), strings.TrimSpace(distribution)) {
		args += fmt.Sprintf(`; $wslArgs += @('--name', %s)`, name)
	}
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`$wsl = (Get-Command wsl.exe -ErrorAction Stop).Source`,
		fmt.Sprintf(`$name = %s`, name),
		`$distros = @(& $wsl -l -q 2>$null | ForEach-Object { ($_ -replace [char]0, '').Trim() } | Where-Object { $_ })`,
		`if ($distros -contains $name) { Write-Output "WSL distro '$name' is already installed."; exit 0 }`,
		args,
		`& $wsl @wslArgs`,
		`exit $LASTEXITCODE`,
	}, "; ")
}

func wslEnsureVersion2Script(distro string) string {
	name := psSingleQuote(distro)
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`$wsl = (Get-Command wsl.exe -ErrorAction Stop).Source`,
		fmt.Sprintf(`$name = %s`, name),
		`$found = $null`,
		`for ($i = 0; $i -lt 60; $i++) { $rows = @(& $wsl -l -v 2>$null | ForEach-Object { ($_ -replace [char]0, '').Trim() } | Where-Object { $_ }); foreach ($row in $rows) { $clean = ($row -replace '^\*\s*', '').Trim(); if ($clean -eq $name -or $clean -like "$name *") { $found = $clean; break } }; if ($found) { break }; Start-Sleep -Seconds 1 }`,
		`if (-not $found) { Write-Error "WSL distro '$name' was not found after installation."; exit 1 }`,
		`$columns = @($found -split '\s+' | Where-Object { $_ })`,
		`$versionText = if ($columns.Count -gt 0) { $columns[$columns.Count - 1] } else { '' }`,
		`if ($versionText -eq '2') { Write-Output "WSL distro '$name' is already version 2."; exit 0 }`,
		`& $wsl --set-version $name 2`,
		`exit $LASTEXITCODE`,
	}, "; ")
}

func psSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func escapeWSLCommandDollars(command string) string {
	return strings.ReplaceAll(command, "$", `\$`)
}

func escapeWSLArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = escapeWSLCommandDollars(arg)
	}
	return escaped
}

func sendInstallProgress(progress chan<- InstallProgress, step int, totalSteps int, message string, done bool) {
	if progress == nil {
		return
	}
	progress <- InstallProgress{Step: step, TotalSteps: totalSteps, Message: message, Done: done}
}
