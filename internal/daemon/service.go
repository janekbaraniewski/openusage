package daemon

import (
	"context"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/janekbaraniewski/openusage/internal/telemetry"
	"github.com/janekbaraniewski/openusage/internal/version"
)

const (
	LaunchdDaemonLabel = "com.openusage.telemetryd"
	SystemdDaemonUnit  = "openusage-telemetry.service"
	// WindowsScheduledTask is the Task Scheduler task name used on Windows. A
	// logon-triggered scheduled task running in the user session is the analogue
	// of the launchd LaunchAgent / systemd --user unit on macOS / Linux.
	WindowsScheduledTask = "OpenUsage Telemetry Daemon"
)

type ServiceManager struct {
	Kind       string
	exePath    string
	socketPath string
	stateDir   string
	unitPath   string
}

func (m ServiceManager) StdoutLogPath() string {
	if strings.TrimSpace(m.stateDir) == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "daemon.stdout.log")
}

func (m ServiceManager) StderrLogPath() string {
	if strings.TrimSpace(m.stateDir) == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "daemon.stderr.log")
}

func (m ServiceManager) EnvFilePath() string {
	if strings.TrimSpace(m.stateDir) == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "daemon.env")
}

func (m ServiceManager) StatusHint() string {
	switch m.Kind {
	case "darwin":
		return "launchctl print gui/$(id -u)/" + LaunchdDaemonLabel
	case "linux":
		return "systemctl --user status " + SystemdDaemonUnit
	case "windows":
		return `schtasks /Query /TN "` + WindowsScheduledTask + `" /V /FO LIST`
	default:
		return ""
	}
}

// LoadServiceEnv loads KEY="value" pairs from the daemon env file written at
// install time (see writeServiceEnvFile) into the process environment, setting
// only variables that are not already present. On macOS/Linux the launchd/
// systemd unit injects this file directly; on Windows a scheduled task cannot,
// so the daemon loads it itself. Calling it on every platform is safe because it
// never overwrites an already-set variable. Missing/unreadable file is a no-op.
func LoadServiceEnv() {
	stateDir, err := telemetry.DefaultStateDir()
	if err != nil || strings.TrimSpace(stateDir) == "" {
		return
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "daemon.env"))
	if err != nil {
		return
	}
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, quoted, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, present := os.LookupEnv(key); present {
			continue
		}
		value := strings.TrimSpace(quoted)
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		}
		_ = os.Setenv(key, value)
	}
}

func NewServiceManager(socketPath string) (ServiceManager, error) {
	exePath, err := os.Executable()
	if err != nil {
		return ServiceManager{}, fmt.Errorf("resolve executable path: %w", err)
	}
	stateDir, err := telemetry.DefaultStateDir()
	if err != nil {
		return ServiceManager{}, err
	}

	manager := ServiceManager{
		Kind:       runtime.GOOS,
		exePath:    exePath,
		socketPath: strings.TrimSpace(socketPath),
		stateDir:   stateDir,
	}

	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return ServiceManager{}, fmt.Errorf("resolve home dir: %w", err)
		}
		manager.unitPath = filepath.Join(home, "Library", "LaunchAgents", LaunchdDaemonLabel+".plist")
	case "linux":
		home, err := os.UserHomeDir()
		if err != nil {
			return ServiceManager{}, fmt.Errorf("resolve home dir: %w", err)
		}
		manager.unitPath = filepath.Join(home, ".config", "systemd", "user", SystemdDaemonUnit)
	case "windows":
		// The scheduled task isn't a file; we write the generated task XML here
		// at install time so IsInstalled()/diagnostics have a stable marker.
		manager.unitPath = filepath.Join(stateDir, "daemon.task.xml")
	default:
		manager.Kind = "unsupported"
	}
	return manager, nil
}

func (m ServiceManager) IsSupported() bool {
	return m.Kind == "darwin" || m.Kind == "linux" || m.Kind == "windows"
}

func (m ServiceManager) IsInstalled() bool {
	if strings.TrimSpace(m.unitPath) == "" {
		return false
	}
	_, err := os.Stat(m.unitPath)
	return err == nil
}

func (m ServiceManager) InstallHint() string {
	return "openusage telemetry daemon install"
}

func (m ServiceManager) domainCandidates() []string {
	uid := fmt.Sprintf("%d", os.Getuid())
	return []string{"gui/" + uid, "user/" + uid}
}

func RunCommand(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(output))
	if err != nil {
		if trimmed != "" {
			return trimmed, fmt.Errorf("%s %s failed: %w (%s)", name, strings.Join(args, " "), err, trimmed)
		}
		return trimmed, fmt.Errorf("%s %s failed: %w", name, strings.Join(args, " "), err)
	}
	return trimmed, nil
}

func InstallService(socketPath string) error {
	manager, err := NewServiceManager(socketPath)
	if err != nil {
		return err
	}
	if !manager.IsSupported() {
		return fmt.Errorf("daemon service install is unsupported on %s", runtime.GOOS)
	}
	if err := manager.Install(); err != nil {
		return err
	}
	return verifyInstalledDaemon(context.Background(), NewClient(manager.socketPath), installVerifyTimeout)
}

var installVerifyTimeout = 12 * time.Second

// verifyInstalledDaemon confirms that, after a (re)install, the process
// answering on the socket is the build we just installed. A daemon that never
// becomes reachable is left to the regular startup diagnostics; a reachable
// daemon that stays on another build means something else (usually an older
// openusage dashboard still running) reinstalled the service, and saying so
// beats reporting success.
func verifyInstalledDaemon(ctx context.Context, client *Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last HealthResponse
	seen := false
	for time.Now().Before(deadline) {
		health, err := WaitForHealthInfo(ctx, client, 1500*time.Millisecond)
		if err == nil {
			if HealthCurrent(health) {
				return nil
			}
			last, seen = health, true
		}
		if ctx.Err() != nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !seen {
		return nil
	}
	return fmt.Errorf(
		"telemetry daemon service installed, but the socket is still served by openusage %s (expected %s); "+
			"another openusage process (often an older dashboard in another terminal) has probably reinstalled its own version. "+
			"Find it with `ps -axo pid,lstart,command | grep '[o]penusage'`, quit it, then run install again",
		HealthVersion(last), displayVersion(strings.TrimSpace(version.Version)),
	)
}

// unitProgram returns the executable the installed service unit launches
// (launchd ProgramArguments[0] or systemd ExecStart), or "" if unknown.
func unitProgram(unitPath string) string {
	data, err := os.ReadFile(strings.TrimSpace(unitPath))
	if err != nil {
		return ""
	}
	text := string(data)
	if idx := strings.Index(text, "<key>ProgramArguments</key>"); idx >= 0 {
		rest := text[idx:]
		start := strings.Index(rest, "<string>")
		end := strings.Index(rest, "</string>")
		if start >= 0 && end > start {
			return html.UnescapeString(rest[start+len("<string>") : end])
		}
		return ""
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "ExecStart="); ok {
			if fields := strings.Fields(after); len(fields) > 0 {
				return strings.Trim(fields[0], `"`)
			}
		}
	}
	return ""
}

func UninstallService(socketPath string) error {
	manager, err := NewServiceManager(socketPath)
	if err != nil {
		return err
	}
	if !manager.IsSupported() {
		return fmt.Errorf("daemon service uninstall is unsupported on %s", runtime.GOOS)
	}
	return manager.Uninstall()
}

func ServiceStatus(ctx context.Context, socketPath string, details bool) error {
	socketPath = strings.TrimSpace(socketPath)
	manager, err := NewServiceManager(socketPath)
	if err != nil {
		return err
	}

	supported := manager.IsSupported()
	installed := manager.IsInstalled()
	exePath := strings.TrimSpace(manager.exePath)
	exeExists := false
	if _, statErr := os.Stat(exePath); statErr == nil {
		exeExists = true
	}

	client := NewClient(socketPath)
	healthCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	health, healthErr := client.HealthInfo(healthCtx)

	fmt.Println("Telemetry Daemon Status")
	fmt.Printf("  Manager: %s (supported: %s)\n", manager.Kind, yesNo(supported))
	fmt.Printf("  Installed: %s\n", yesNo(installed))
	fmt.Printf("  Running: %s\n", yesNo(healthErr == nil))
	fmt.Printf("  Socket: %s\n", socketPath)
	fmt.Printf("  Unit file: %s\n", valueOrNA(strings.TrimSpace(manager.unitPath)))
	servicePath := unitProgram(manager.unitPath)
	fmt.Printf("  Service program: %s\n", valueOrNA(servicePath))
	fmt.Printf("  Executable: %s (this binary)\n", valueOrNA(exePath))
	fmt.Printf("  Executable exists: %s\n", yesNo(exeExists))
	fmt.Printf("  Executable transient: %s\n", yesNo(isTransientExecutablePath(manager.exePath)))

	if healthErr != nil {
		fmt.Printf("  Health error: %v\n", healthErr)
		if owner := SocketOwnerSummary(socketPath); strings.TrimSpace(owner) != "" {
			fmt.Printf("  Socket owner: %s\n", owner)
		}
		lastError := LastErrorLine(manager.StderrLogPath())
		if lastError != "" {
			fmt.Printf("  Last daemon error: %s\n", lastError)
		}
		fmt.Println("")
		fmt.Println("Next steps")
		if !installed {
			fmt.Println("  1. Install the service: ./bin/openusage telemetry daemon install")
		} else {
			fmt.Println("  1. Reinstall to refresh the unit and restart: ./bin/openusage telemetry daemon install")
		}
		fmt.Printf("  2. Check manager state: %s\n", manager.StatusHint())
		if stderrPath := strings.TrimSpace(manager.StderrLogPath()); stderrPath != "" {
			fmt.Printf("  3. Tail daemon logs: tail -n 80 %s\n", stderrPath)
		}
		if details {
			fmt.Println("")
			fmt.Println("Diagnostics")
			fmt.Println(StartupDiagnostics(manager, socketPath))
		} else {
			fmt.Println("")
			fmt.Println("Tip: rerun with --details for full diagnostics.")
		}
	} else {
		fmt.Printf("  Daemon version: %s\n", strings.TrimSpace(health.DaemonVersion))
		fmt.Printf("  API version: %s (compatible: %s)\n", strings.TrimSpace(health.APIVersion), yesNo(HealthAPICompatible(health)))
		fmt.Printf("  Integration version: %s\n", strings.TrimSpace(health.IntegrationVersion))
		fmt.Printf("  Provider registry: %s (compatible: %s)\n", strings.TrimSpace(health.ProviderRegistry), yesNo(HealthProviderRegistryCompatible(health)))
		fmt.Printf("  Overall compatibility: %s\n", yesNo(HealthCurrent(health)))
		if !HealthCurrent(health) {
			fmt.Println("")
			if servicePath != "" && exePath != "" && filepath.Clean(servicePath) != filepath.Clean(exePath) {
				fmt.Printf("  The service runs %s, not this binary.\n", servicePath)
			}
			fmt.Println("  If another openusage version keeps reinstalling the helper, find and quit it:")
			fmt.Println("    ps -axo pid,lstart,command | grep '[o]penusage'")
			fmt.Printf("  Then switch the helper to this binary: %s telemetry daemon install\n", valueOrNA(exePath))
		}
		if details {
			fmt.Println("")
			fmt.Println("Diagnostics")
			fmt.Println(StartupDiagnostics(manager, socketPath))
		}
	}
	return nil
}

func LastErrorLine(path string) string {
	tail := TailFile(strings.TrimSpace(path), 120)
	if strings.TrimSpace(tail) == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(tail, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "Error: ") {
			return strings.TrimPrefix(line, "Error: ")
		}
	}
	return ""
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

var daemonInstallEnvVars = []string{
	"OPENAI_API_KEY",
	"ANTHROPIC_API_KEY",
	"OPENROUTER_API_KEY",
	"GROQ_API_KEY",
	"MISTRAL_API_KEY",
	"DEEPSEEK_API_KEY",
	"MARTLLM_API_KEY",
	"MOONSHOT_API_KEY",
	"XAI_API_KEY",
	"ZAI_API_KEY",
	"ZHIPUAI_API_KEY",
	"ZEN_API_KEY",
	"OPENCODE_API_KEY",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"OLLAMA_API_KEY",
	"OLLAMA_HOST",
	"ALIBABA_CLOUD_API_KEY",
	"OPENUSAGE_DEBUG",
	// Hub exporter Bearer token. Captured at install time so the daemon's
	// exporter can authenticate to a remote hub without the operator having
	// to hand-edit the platform service file.
	"OPENUSAGE_HUB_TOKEN",
	"OPENUSAGE_ROUTINE_LISTEN_ADDR",
	"OPENUSAGE_ROUTINE_TOKEN",
}

func currentServiceEnvSnapshot() map[string]string {
	env := make(map[string]string)
	for _, key := range daemonInstallEnvVars {
		if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
			env[key] = value
		}
	}
	return env
}

func writeServiceEnvFile(path string, env map[string]string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create service env dir: %w", err)
	}

	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString("# Generated by `openusage telemetry daemon install`.\n")
	b.WriteString("# Re-run install after changing API key environment variables.\n")
	for _, key := range keys {
		b.WriteString(key)
		b.WriteString("=")
		b.WriteString(strconv.Quote(env[key]))
		b.WriteString("\n")
	}

	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write service env file: %w", err)
	}
	return nil
}

func valueOrNA(v string) string {
	if strings.TrimSpace(v) == "" {
		return "n/a"
	}
	return v
}

func SocketOwnerSummary(socketPath string) string {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return ""
	}
	if _, err := os.Stat(socketPath); err != nil {
		return ""
	}
	out, err := RunCommand("lsof", "-n", "-Fpcn", socketPath)
	if err == nil {
		if summary := parseLSOFFirstRecord(out); summary != "" {
			return summary
		}
	}

	out, err = RunCommand("lsof", "-n", socketPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(TailTextLines(out, 2))
}

func isTransientExecutablePath(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return true
	}
	normalized := filepath.ToSlash(strings.ToLower(filepath.Clean(p)))
	if strings.Contains(normalized, "/go-build") && strings.Contains(normalized, "/exe/") {
		return true
	}
	tmpRoot := filepath.ToSlash(strings.ToLower(filepath.Clean(os.TempDir())))
	if tmpRoot == "" || tmpRoot == "." {
		return false
	}
	return strings.HasPrefix(normalized, tmpRoot+"/go-build")
}

func parseLSOFFirstRecord(out string) string {
	var (
		pid  string
		cmd  string
		name string
	)
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			if pid == "" {
				pid = strings.TrimSpace(line[1:])
			}
		case 'c':
			if cmd == "" {
				cmd = strings.TrimSpace(line[1:])
			}
		case 'n':
			if name == "" {
				name = strings.TrimSpace(line[1:])
			}
		}
		if pid != "" && cmd != "" && name != "" {
			break
		}
	}
	var parts []string
	if pid != "" {
		parts = append(parts, "pid="+pid)
	}
	if cmd != "" {
		parts = append(parts, "command="+cmd)
	}
	if name != "" {
		parts = append(parts, "socket="+name)
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}
