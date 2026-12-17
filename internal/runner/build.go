package runner

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxLogSize = 2 << 20
	statusMax  = 1 << 20
)

type boundedLog struct {
	w io.Writer
	n int
	m sync.Mutex
}

func (b *boundedLog) Write(p []byte) (int, error) {
	b.m.Lock()
	defer b.m.Unlock()
	original := len(p)
	residue := b.n
	if residue == 0 {
		return original, nil
	}
	if len(p) < residue {
		b.n -= len(p)
		_, err := b.w.Write(p)
		return original, err
	}
	b.n = 0
	_, error1 := b.w.Write(p[:residue])
	_, error2 := io.WriteString(b.w, "\n[runner log limit reached; further output omitted]\n")
	return original, errors.Join(error1, error2)
}

func loreCmd(ctx context.Context, c Config, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.LoreBinary, append([]string{"--non-interactive", "--no-pager", "--no-gc"}, args...)...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, 2*time.Second
	return cmd
}

func checkLoreVersion(parent context.Context, c Config) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := loreCmd(ctx, c, c.StateDirectory, loreEnvironment(c.StateDirectory, c.CAFile), "--version")
	out := &cappedBuffer{max: 4096}
	cmd.Stdout = out
	expected := "lore " + strings.TrimSpace(stockLoreVersion)
	if err := cmd.Run(); err != nil {
		return errors.New("the pinned stock Lore CLI could not be started")
	}
	version := strings.TrimSpace(out.data.String())
	if version != expected && !strings.HasPrefix(version, expected+"+") {
		return errors.New("runner Lore binary does not match the release pinned by this runner")
	}
	return nil
}

func checkOut(ctx context.Context, c Config, j job, scratch string) (string, error) {
	token, err := readSecret(c.LoreToken, 4096)
	if err != nil {
		return "", errors.New("could not load native read credential")
	}
	home := filepath.Join(scratch, "lore-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return "", errors.New("could not create native credential workspace")
	}
	return checkOutWithHome(ctx, c, j, scratch, home, scratch, token)
}

// Report only fixed classes; the native login stream can contain account or
// endpoint details and must never be printed to a log.
func loreLoginFailure(text string) error {
	output := strings.ToLower(text)
	switch {
	case strings.Contains(output, "too long"), strings.Contains(output, "os error 206"):
		return errors.New("stock Lore login failed: native path too long")
	case strings.Contains(output, "unknownissuer"), strings.Contains(output, "invalid peer certificate"), strings.Contains(output, "certificate verify"):
		return errors.New("stock Lore login failed: server certificate could not be verified")
	case strings.Contains(output, "connection refused"), strings.Contains(output, "failed to connect"), strings.Contains(output, "actively refused"), strings.Contains(output, "dns error"):
		return errors.New("stock Lore login failed: could not connect to the auth service")
	case strings.Contains(output, "unauthenticated"), strings.Contains(output, "invalid token"), strings.Contains(output, "permission denied"):
		return errors.New("stock Lore login failed: credential or local access refused")
	case strings.Contains(output, "not found"), strings.Contains(output, "path specified"):
		return errors.New("stock Lore login failed: required path or service not found")
	case strings.Contains(output, "unknown argument"), strings.Contains(output, "unexpected argument"):
		return errors.New("stock Lore login failed: native command rejected an argument")
	default:
		return errors.New("stock Lore login failed")
	}
}

func checkOutWithHome(ctx context.Context, c Config, j job, scratch, home, loginDir, token string) (string, error) {
	defer os.RemoveAll(home)
	env := loreEnvironment(home, c.CAFile)
	login := loreCmd(ctx, c, loginDir, append(env, "LORE_TOKEN="+token),
		"auth", "login", c.LoreURL, "--token-type", "api-key", "--auth-url", c.authURL(), "--no-browser")
	var loginOutput bytes.Buffer
	login.Stdout = &boundedLog{w: &loginOutput, n: 8192}
	login.Stderr = login.Stdout
	if err := login.Run(); err != nil {
		return "", loreLoginFailure(loginOutput.String())
	}
	checkout := filepath.Join(scratch, "source")
	if err := loreCmd(ctx, c, scratch, env, "clone", "--revision", j.Branch+"@"+j.Revision, c.LoreURL, checkout).Run(); err != nil {
		return "", errors.New("stock Lore could not clone the exact requested pin")
	}
	verify := loreCmd(ctx, c, checkout, env, "--json", "--offline", "status")
	out := &cappedBuffer{max: statusMax}
	verify.Stdout = out
	if err := verify.Run(); err != nil || !verifiedStatus(out.data.Bytes(), c.LoreRepositoryID, j) {
		return "", errors.New("stock Lore could not verify repository, branch and revision")
	}
	if err := os.RemoveAll(home); err != nil {
		return "", errors.New("could not remove native credential workspace")
	}
	// The build must not see native tracking or credentials. Stock Lore's
	// checkout is disposable. Do not mount the clone's private parent.
	admin := filepath.Join(checkout, ".lore")
	st, err := os.Lstat(admin)
	if err != nil || !st.IsDir() || os.RemoveAll(admin) != nil {
		return "", errors.New("could not remove native checkout metadata")
	}
	if err := filepath.WalkDir(checkout, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, 0o755)
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected nonregular source file")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		return os.Chmod(path, mode)
	}); err != nil {
		return "", errors.New("checkout contains unsupported source paths")
	}
	return checkout, nil
}

type cappedBuffer struct {
	data bytes.Buffer
	max  int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.max-b.data.Len() {
		return 0, errors.New("native status output exceeds bound")
	}
	return b.data.Write(p)
}

func verifiedStatus(out []byte, repository string, j job) bool {
	found, complete := false, false
	d := json.NewDecoder(bytes.NewReader(out))
	for {
		var e struct {
			Tag  string `json:"tagName"`
			Data json.RawMessage
		}
		if err := d.Decode(&e); errors.Is(err, io.EOF) {
			return found && complete
		} else if err != nil {
			return false
		}
		switch e.Tag {
		case "repositoryStatusRevision":
			var match struct{ Repository, Branch, Revision, RevisionLocal, RevisionStaged string }
			if found || json.Unmarshal(e.Data, &match) != nil || match.Repository != repository || match.Branch != j.Branch ||
				match.Revision != j.Revision || match.RevisionLocal != j.Revision || match.RevisionStaged != strings.Repeat("0", 64) {
				return false
			}
			found = true
		case "complete":
			var done struct{ Status *int }
			if json.Unmarshal(e.Data, &done) != nil || done.Status == nil || *done.Status != 0 {
				return false
			}
			complete = true
		}
	}
}

func dockerBuildArgs(c Config, checkout, name string) []string {
	mem := strconv.Itoa(c.MemoryMiB) + "m"
	args := []string{"run", "--rm", "--pull=never", "--name", name, "--network=none", "--log-driver=none",
		"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=256",
		"--user=65532:65532", "--memory=" + mem, "--memory-swap=" + mem, "--cpus=" + strconv.Itoa(c.CPUs),
		"--env=HOME=/tmp", "--tmpfs=/tmp:rw,noexec,nosuid,nodev,size=64m,mode=1777",
		fmt.Sprintf("--tmpfs=/work:rw,exec,nosuid,nodev,size=%dm,mode=1777", c.WorkMiB),
		"--mount=type=bind,src=" + checkout + ",dst=/source,readonly,bind-recursive=disabled"}
	script := `exec "$@"`
	if c.ArtifactMiB > 0 {
		args = append(args, "--env=SOURCELAB_ARTIFACT_DIR=/artifacts",
			fmt.Sprintf("--tmpfs=/artifacts:rw,noexec,nosuid,nodev,size=%dm,nr_inodes=%d,mode=1777", c.ArtifactMiB, maxArtifactEntries+1))
		// The build's output is log-only. The trusted image's tar writes the
		// separate stream, which the runner still treats as untrusted data.
		script = `result=0; "$@" >&2 || result=1; tar -C /artifacts -cf - . || exit 125; exit "$result"`
	}
	if c.jobCache != nil {
		args = append(args, "--env=SOURCELAB_CACHE_DIR=/cache",
			fmt.Sprintf("--tmpfs=/cache:rw,noexec,nosuid,nodev,size=4m,nr_inodes=%d,mode=1777", maxArtifactEntries+1))
		if c.jobCache.input != "" {
			args = append(args, "--mount=type=bind,src="+c.jobCache.input+",dst=/cache-seed,readonly,bind-recursive=disabled")
		}
		script = cacheWorkloadScript(c.jobCache.input != "")
	}
	if len(c.jobVariables) > 0 {
		args = append(args, "--interactive", "--ulimit=core=0")
		script = dockerVariableBootstrap + script
	}
	script = "cp -R /source/. /work; " + script
	args = append(args, "--workdir=/work", "--entrypoint=/bin/sh", c.Image, "-ec", script, "sourcelab-build")
	return append(args, c.Command...)
}

func dockerCommand(ctx context.Context, c Config, args ...string) *exec.Cmd {
	// An explicit local Unix socket and empty Docker config prevent ambient
	// contexts and CLI automatic proxy environment injection.
	fixed := []string{"--config", filepath.Join(c.StateDirectory, "docker-config"), "--host", "unix://" + c.DockerSocket}
	cmd := exec.CommandContext(ctx, c.DockerBinary, append(fixed, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// Some Docker setups silently ignore resource flags when a controller is
// missing (especially rootless installs without delegation). Refuse intake.
func checkDocker(parent context.Context, c Config) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	const checks = "{{.OSType}} {{.CgroupVersion}} {{.MemoryLimit}} {{.SwapLimit}} {{.CPUCfsQuota}} {{.PidsLimit}}"
	out := &cappedBuffer{max: 4096}
	info := dockerCommand(ctx, c, "info", "--format", checks)
	info.Stdout = out
	if err := info.Run(); err != nil || strings.TrimSpace(out.data.String()) != "linux 2 true true true true" {
		return errors.New("runner requires local Docker with cgroup v2 CPU, memory, swap, and PID limits")
	}
	out.data.Reset()
	image := dockerCommand(ctx, c, "image", "inspect", "--format", "{{.Id}}", c.Image)
	image.Stdout = out
	if err := image.Run(); err != nil {
		return errors.New("configured digest-pinned build image is not present locally")
	}
	actual := strings.TrimSpace(out.data.String())
	if !strings.HasPrefix(actual, "sha256:") || !hexID(strings.TrimPrefix(actual, "sha256:"), 64) ||
		(strings.HasPrefix(c.Image, "sha256:") && c.Image != actual) {
		return errors.New("configured digest-pinned build image is not present locally")
	}
	return nil
}

var errDockerCleanup = errors.New("could not clean the disposable build container")

func dockerCleanup(c Config, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := &cappedBuffer{max: 8192}
	cmd := dockerCommand(ctx, c, "rm", "-f", name)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil && !strings.Contains(out.data.String(), "No such container: "+name) {
		return errDockerCleanup
	}
	return nil
}

func dockerBuild(ctx context.Context, c Config, j job, checkout string, log io.Writer) error {
	if c.jobCache != nil && (c.ArtifactMiB > 0 || len(c.jobVariables) > 0) {
		return errors.New("cache cannot share the Docker output stream or be combined with managed variables")
	}
	name := containerName(c.StateDirectory, j.ID)
	cmd := dockerCommand(ctx, c, dockerBuildArgs(c, checkout, name)...)
	cmd.Stdout, cmd.Stderr = log, log
	if len(c.jobVariables) > 0 {
		if err := validateCIVariables(c.jobVariables); err != nil {
			return err
		}
		cmd.Stdin = encodeCIVariables(c.jobVariables)
	}
	var file *os.File
	var capture *artifactWriter
	if c.ArtifactMiB > 0 {
		var err error
		file, err = os.OpenFile(filepath.Join(filepath.Dir(checkout), artifactCapture), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return errArtifactExport
		}
		capture = &artifactWriter{file: file, left: artifactLimit(c)}
		cmd.Stdout = capture
	}
	var cacheFile *os.File
	var cacheWriter *artifactWriter
	if c.jobCache != nil {
		var err error
		cacheFile, err = os.OpenFile(filepath.Join(filepath.Dir(checkout), pipelineCacheCapture), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		cacheWriter = &artifactWriter{file: cacheFile, left: maxPipelineCacheArchive}
		cmd.Stdout = cacheWriter
	}
	err := cmd.Run()
	if cacheFile != nil {
		if closeErr := cacheFile.Close(); closeErr != nil || cacheWriter.exceeded || cacheWriter.failed {
			_ = os.Remove(cacheFile.Name())
		}
	}
	if file != nil {
		var exit *exec.ExitError
		if closeErr := file.Close(); closeErr != nil || capture.exceeded || capture.failed || errors.As(err, &exit) && exit.ExitCode() == 125 {
			err = errors.Join(err, errArtifactExport)
		}
	}
	return errors.Join(err, dockerCleanup(c, name))
}

// Probe the complete bootstrap in the operator's pinned image before advertising
// capability. Older images lacking the required utilities can still run jobs
// that do not request variables. Probe data is synthetic, never a job secret.
func checkDockerVariables(parent context.Context, c Config) error {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	root, err := os.MkdirTemp(c.StateDirectory, "variable-probe-")
	if err != nil {
		return errors.New("could not prepare private Docker probe workspace")
	}
	defer os.RemoveAll(root)
	// The real checkout exposes only its normalized 0755 source subtree to
	// UID 65532. Match that boundary without exposing the private outer
	// directory. Explicit chmod handles the service's restrictive umask.
	source := filepath.Join(root, "source")
	if os.Mkdir(source, 0o700) != nil || os.Chmod(source, 0o755) != nil {
		return errors.New("could not prepare readable synthetic Docker probe source")
	}
	c.ArtifactMiB = 0
	c.jobVariables = []ciVariable{{Key: "VARIABLE_PROBE", Value: "value", Kind: "variable"}, {Key: "FILE_PROBE", Value: "file value", Kind: "file"}}
	c.Command = []string{"/bin/sh", "-ec", `test "$VARIABLE_PROBE" = value && test "$(cat "$FILE_PROBE")" = "file value"`}
	if err := dockerBuild(ctx, c, job{ID: "variables-probe"}, source, io.Discard); err != nil {
		// Never log raw container output or command arguments. Phase and
		// exit status are sufficient to distinguish basic probe failures.
		if errors.Is(err, errDockerCleanup) {
			return errors.New("could not verify cleanup of the synthetic Docker probe container")
		}
		if ctx.Err() != nil {
			return errors.New("Docker variable probe did not complete before the deadline")
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("Docker variable probe exited with status %d", exit.ExitCode())
		}
		return errors.New("could not run the synthetic Docker variable probe")
	}
	return nil
}

//go:embed lore.version
var stockLoreVersion string
