package runner

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

// Configuration is trusted operator input, separate from the build checkout.
type Config struct {
	jobCache                    *pipelineCacheWorkload // Per-attempt input, never persisted or read from TOML.
	jobVariables                []ciVariable           // In-memory leased inputs, never configuration or receipt data.
	Windows                     *WindowsNativeConfig   `toml:"windows_native"`
	Executor                    string                 `toml:"executor"`
	Kubernetes                  *KubernetesConfig      `toml:"kubernetes"`
	CheckoutCredentialDirectory string                 `toml:"checkout_credential_directory"`
	PipelineCache               bool                   `toml:"pipeline_cache"`
	RepositoryPipeline          bool                   `toml:"repository_pipeline"`

	Listen           string   `toml:"listen"`
	Trigger          string   `toml:"trigger"`
	PollSeconds      int      `toml:"poll_interval_seconds"`
	StateDirectory   string   `toml:"state_directory"`
	SourceLabURL     string   `toml:"sourcelab_url"`
	LoreURL          string   `toml:"lore_url"`
	LoreAuthURL      string   `toml:"lore_auth_url"`
	LoreBinary       string   `toml:"lore_binary"`
	DockerBinary     string   `toml:"docker_binary"`
	DockerSocket     string   `toml:"docker_socket"`
	CAFile           string   `toml:"ca_file"`
	RepositoryID     string   `toml:"repository_id"`
	LoreRepositoryID string   `toml:"lore_repository_id"`
	Branches         []string `toml:"branches"`
	WebhookSecret    string   `toml:"webhook_secret_file"`
	LoreToken        string   `toml:"lore_token_file"`
	RunnerToken      string   `toml:"runner_token_file"`
	StatusToken      string   `toml:"status_token_file"`
	Image            string   `toml:"image"`
	Command          []string `toml:"command"`
	TimeoutSeconds   int      `toml:"timeout_seconds"`
	MemoryMiB        int      `toml:"memory_mib"`
	WorkMiB          int      `toml:"work_mib"`
	CPUs             int      `toml:"cpus"`
	PublishLogs      bool     `toml:"publish_logs"`
	PublishLiveLogs  bool     `toml:"publish_live_logs"`
	PublishArtifacts bool     `toml:"publish_artifacts"`
	ArtifactMiB      int      `toml:"artifact_mib"`
	RetainedMiB      int      `toml:"artifact_retained_mib"`
}

const maxConfig = 32 << 10

const (
	serverJobsTrigger       = "server_jobs"
	serverPoolJobsTrigger   = "server_pool_jobs"
	sharedJobsTrigger       = "server_shared_jobs"
	sharedRunnerTokenPrefix = "sl_shared_runner_"
	poolRunnerTokenPrefix   = "sl_pool_runner_"
)

var pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(?::[A-Za-z0-9][A-Za-z0-9._-]*)?@sha256:[0-9a-f]{64}$|^sha256:[0-9a-f]{64}$`)

func LoadConfig(path string) (Config, error) {
	b, err := readConfigInput(path)
	if err != nil {
		return Config{}, err
	}
	c := Config{Listen: "127.0.0.1:9088", PollSeconds: 60, TimeoutSeconds: 900, MemoryMiB: 2048, WorkMiB: 1024, CPUs: 2, RetainedMiB: 512}
	if err := toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&c); err != nil {
		return Config{}, errors.New("invalid runner TOML or unknown setting")
	}
	if c.nativeWindowsExecutor() {
		var options struct {
			WorkMiB    *int    `toml:"work_mib"`
			LoreBinary *string `toml:"lore_binary"`
		}
		if err := toml.Unmarshal(b, &options); err != nil {
			return Config{}, errors.New("invalid Windows Runner options")
		}
		if runtime.GOOS == "windows" && options.LoreBinary == nil {
			c.LoreBinary, err = platformBundledLore()
			if err != nil {
				return Config{}, err
			}
		}
		if options.WorkMiB == nil {
			c.WorkMiB = 0
		}
	}

	if !c.kubernetesExecutor() && !c.nativeWindowsExecutor() && c.DockerSocket == "" {
		c.DockerSocket = "/var/run/docker.sock"
	}
	if c.Trigger == "" {
		c.Trigger = serverJobsTrigger
		if c.StatusToken != "" && c.RunnerToken == "" {
			c.Trigger = "webhook" // compatibility with pre-queue TOML
		}
	}
	return c, c.validate()
}

func hexID(s string, n int) bool {
	if len(s) != n || s == strings.Repeat("0", n) {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' && c < 'a' || c > 'f' {
			return false
		}
	}
	return true
}

func uuidID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil && u.String() == s
}

func origin(raw, scheme string, requirePath bool) bool {
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs() && u.Scheme == scheme && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == "" && !strings.ContainsAny(raw, "#\r\n") &&
		((!requirePath && (u.Path == "" || u.Path == "/")) || (requirePath && len(u.Path) > 1))
}

func (c Config) authURL() string {
	if c.LoreAuthURL != "" {
		return strings.TrimRight(c.LoreAuthURL, "/")
	}
	return strings.TrimRight(c.SourceLabURL, "/")
}

func loopbackOrigin(raw string) bool {
	if !origin(raw, "http", false) {
		return false
	}
	u, _ := url.Parse(raw)
	return strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
}

// Native plaintext is for a worker sharing the forge's host. Require an
// IP literal so resolution cannot silently turn it into a remote connection.
func nativeRepositoryURL(raw string) bool {
	if origin(raw, "lores", true) {
		return true
	}
	if !origin(raw, "lore", true) {
		return false
	}
	u, _ := url.Parse(raw)
	return net.ParseIP(u.Hostname()).IsLoopback()
}

func cleanConfigPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsAny(p, ",\r\n\x00")
}

func (c Config) validate() error {
	if c.Executor != "" && c.Executor != "docker" && !c.kubernetesExecutor() && !c.nativeWindowsExecutor() {
		return errors.New("executor must be docker, kubernetes or windows-native")
	}
	if c.Windows != nil && !c.nativeWindowsExecutor() {
		return errors.New("windows_native settings require windows-native executor")
	}
	if c.nativeWindowsExecutor() {
		if runtime.GOOS != "windows" {
			return errors.New("windows-native executor requires Windows")
		}
		if c.Trigger != serverJobsTrigger || c.Image != "" || c.DockerBinary != "" || c.DockerSocket != "" ||
			c.PipelineCache || c.PublishLiveLogs || (!c.windowsOutputs() && (c.PublishLogs || c.PublishArtifacts || c.ArtifactMiB != 0)) ||
			(c.windowsOutputs() && (!c.PublishLogs || !c.PublishArtifacts || c.ArtifactMiB < 1 || c.ArtifactMiB > managedArtifactLimit>>20)) {
			return errors.New("windows-native permits only dedicated server_jobs and an operator executable, without Docker, live logs or unnegotiated managed outputs")
		}
		if c.WorkMiB != 0 {
			return errors.New("work_mib is not supported by windows-native; configure a dedicated managed workspace volume instead")
		}
		if err := c.validateWindowsNative(); err != nil {
			return err
		}
		if err := validateWindowsActions(c); err != nil {
			return err
		}
	}
	if !c.kubernetesExecutor() && c.Kubernetes != nil {
		return errors.New("kubernetes settings require the Kubernetes executor")
	}
	switch c.Trigger {
	case serverJobsTrigger, serverPoolJobsTrigger, sharedJobsTrigger:
		if c.StatusToken != "" || c.WebhookSecret != "" || len(c.Branches) != 0 {
			return fmt.Errorf("%s uses only the runner credential and branches selected in SourceLab", c.Trigger)
		}
		if c.poolJobs() && (!c.RepositoryPipeline || len(c.Command) != 0) {
			return errors.New(c.Trigger + " requires repository_pipeline = true and no operator command")
		}
	case "", "webhook":
		host, port, err := net.SplitHostPort(c.Listen)
		if err != nil || port == "" || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("listen must be a loopback IP and port")
		}
	case "lore_poll":
		if c.PollSeconds < 15 || c.PollSeconds > 1800 || c.WebhookSecret != "" {
			return errors.New("lore_poll requires a 15–1800 second interval and no webhook secret")
		}
	default:
		return errors.New("trigger must be server_jobs, server_pool_jobs, server_shared_jobs, webhook or lore_poll")
	}
	if !origin(c.SourceLabURL, "https", false) {
		return errors.New("set an HTTPS SourceLab origin")
	}
	if c.sharedJobs() {
		if !sharedNativeOrigin(c.LoreURL) || !origin(c.authURL(), "https", false) {
			return errors.New("shared runner requires a pinned lores:// authority (lore:// on literal loopback only) and HTTPS Lore auth")
		}
		if c.LoreToken != "" || c.RepositoryID != "" || c.LoreRepositoryID != "" {
			return errors.New("shared runner must not configure static repository IDs or a static native credential")
		}
	} else if !nativeRepositoryURL(c.LoreURL) || c.CheckoutCredentialDirectory != "" {
		return errors.New("set a lores:// repository URL, or lore:// with a literal loopback IP for a same-host worker; credential directory is shared-only")
	}
	if !origin(c.authURL(), "https", false) && !loopbackOrigin(c.authURL()) {
		return errors.New("Lore auth must use an HTTPS origin (HTTP only on loopback)")
	}
	paths := []string{c.StateDirectory, c.LoreBinary}
	if !c.kubernetesExecutor() && !c.nativeWindowsExecutor() {
		paths = append(paths, c.DockerBinary, c.DockerSocket)
	}
	if c.sharedJobs() {
		paths = append(paths, c.CheckoutCredentialDirectory)
	} else {
		paths = append(paths, c.LoreToken)
	}
	if c.serverJobs() {
		paths = append(paths, c.RunnerToken)
	} else {
		paths = append(paths, c.StatusToken)
	}
	if !c.pollsLore() && !c.serverJobs() {
		paths = append(paths, c.WebhookSecret)
	}
	for _, p := range paths {
		if !cleanConfigPath(p) {
			return errors.New("state, executable and secret paths must be clean absolute paths without commas")
		}
	}
	if c.CAFile != "" && (!filepath.IsAbs(c.CAFile) || filepath.Clean(c.CAFile) != c.CAFile || strings.ContainsAny(c.CAFile, "\r\n\x00")) {
		return errors.New("ca_file must be a clean absolute path")
	}
	if !c.sharedJobs() && (!uuidID(c.RepositoryID) || !hexID(c.LoreRepositoryID, 32)) || (!c.serverJobs() && len(c.Branches) == 0) || len(c.Branches) > 32 {
		return errors.New("configure the SourceLab and native repository IDs, and branch IDs for a legacy trigger")
	}
	seen := map[string]bool{}
	for _, id := range c.Branches {
		if !hexID(id, 32) || seen[id] {
			return errors.New("branch IDs must be unique 32-character lowercase native IDs")
		}
		seen[id] = true
	}
	if !c.nativeWindowsExecutor() && !pinnedImage.MatchString(c.Image) {
		return errors.New("set a digest-pinned build image")
	}
	if c.RepositoryPipeline {
		if !c.serverJobs() || len(c.Command) != 0 {
			return errors.New("repository_pipeline requires server job mode without an operator command")
		}
	} else if !pipeline.ValidCommand(c.Command) {
		return errors.New("set a valid operator build command")
	}
	if c.TimeoutSeconds < 15 || c.TimeoutSeconds > 7200 || c.MemoryMiB < 128 || c.MemoryMiB > 32768 ||
		(!c.nativeWindowsExecutor() && (c.WorkMiB < 64 || c.WorkMiB > c.MemoryMiB)) || c.CPUs < 1 || c.CPUs > 32 {
		return errors.New("invalid runner timeout, CPU, memory, or workdir limit")
	}
	if c.PipelineCache && (!c.sharedJobs() || !c.RepositoryPipeline || c.kubernetesExecutor() ||
		c.ArtifactMiB != 0 || c.PublishLogs || c.PublishLiveLogs || c.PublishArtifacts) {
		return errors.New("pipeline_cache requires shared Linux Docker repository pipelines without managed output")
	}
	if (c.PublishLogs || c.PublishArtifacts) && c.Trigger != serverJobsTrigger && !(c.sharedJobs() && c.RepositoryPipeline && !c.kubernetesExecutor()) {
		return errors.New("managed output requires server_jobs or shared Docker repository pipelines")
	}
	if c.PublishLiveLogs && (!c.PublishLogs || !c.sharedJobs() || !c.RepositoryPipeline || c.kubernetesExecutor()) {
		return errors.New("publish_live_logs requires publish_logs and shared Docker repository pipeline mode")
	}
	if c.PublishArtifacts && c.ArtifactMiB == 0 {
		return errors.New("publish_artifacts requires local artifact retention")
	}
	if c.ArtifactMiB < 0 || c.ArtifactMiB > maxArtifactMiB || c.ArtifactMiB > c.MemoryMiB ||
		c.RetainedMiB < 0 || c.RetainedMiB > 16384 ||
		c.ArtifactMiB > 0 && c.RetainedMiB < c.ArtifactMiB+artifactOverheadMiB {
		return errors.New("invalid per-build or retained artifact limit")
	}
	if c.kubernetesExecutor() {
		return c.validateKubernetesConfig()
	}
	return nil
}

func readSecret(path string, maximum int) (string, error) {
	b, err := readSecretInput(path, maximum)
	if err != nil {
		return "", err
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if len(value) < 32 || len(value) > maximum || strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("invalid runner secret format")
	}
	return value, nil
}

func (c Config) pollsLore() bool { return c.Trigger == "lore_poll" }

func (c Config) timeout() time.Duration { return time.Duration(c.TimeoutSeconds) * time.Second }

func containerName(dir, id string) string {
	return fmt.Sprintf("sourcelab-runner-%x", stableID(dir+"\x00"+id))
}

func (c Config) serverJobs() bool { return c.Trigger == serverJobsTrigger || c.poolJobs() }

func (c Config) poolJobs() bool { return c.Trigger == serverPoolJobsTrigger || c.sharedJobs() }

func (c Config) sharedJobs() bool { return c.Trigger == sharedJobsTrigger }

func (c Config) readRunnerToken() (string, error) {
	token, err := readSecret(c.RunnerToken, 4096)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(token, sharedRunnerTokenPrefix) != c.sharedJobs() || strings.HasPrefix(token, poolRunnerTokenPrefix) != (c.Trigger == serverPoolJobsTrigger) {
		return "", errors.New("runner credential does not match the configured job mode")
	}
	return token, nil
}

func (c Config) nativeWindowsExecutor() bool { return c.Executor == "windows-native" }

// WindowsNativeConfig is trusted operator configuration for a dedicated host.
type WindowsNativeConfig struct {
	WorkerAccount      string              `toml:"worker_account"`
	WorkerPasswordFile string              `toml:"worker_password_file"`
	WorkDirectory      string              `toml:"work_directory"`
	CheckoutMiB        int                 `toml:"checkout_mib"`
	Actions            map[string][]string `toml:"actions"`
}

func (c Config) validateWindowsNative() error {
	w := c.Windows
	if w == nil || !windowsNativeAccount.MatchString(w.WorkerAccount) || !cleanConfigPath(w.WorkerPasswordFile) ||
		!cleanConfigPath(w.WorkDirectory) || w.CheckoutMiB < 1 || w.CheckoutMiB > 32768 {
		return errors.New("windows_native requires a local worker account, absolute protected credential and work paths, and checkout_mib in 1..32768")
	}
	if pathsOverlapFold(w.WorkDirectory, c.StateDirectory) || pathsOverlapFold(w.WorkDirectory, w.WorkerPasswordFile) ||
		pathsOverlapFold(w.WorkDirectory, c.LoreToken) || pathsOverlapFold(w.WorkDirectory, c.RunnerToken) || len(c.Command) > 0 && pathsOverlapFold(w.WorkDirectory, c.Command[0]) {
		return errors.New("Windows workspace must be separate from Runner state and credentials")
	}
	return nil
}

var windowsNativeAccount = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,19}$`)

func pathsOverlapFold(a, b string) bool {
	a = strings.TrimSuffix(strings.ToLower(filepath.Clean(a)), string(filepath.Separator))
	b = strings.TrimSuffix(strings.ToLower(filepath.Clean(b)), string(filepath.Separator))
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}
