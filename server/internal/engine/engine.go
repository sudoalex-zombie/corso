// Package engine runs the Corso engine binary. Every job is a fresh child
// process: settings come from the database each time (so edits apply to the
// next job without a restart), secrets are passed only through the child's
// environment, and the full terminal output is captured to the job log.
package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/product"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

type Engine struct {
	Cfg config.Config
	Box *secrets.Box
}

// Creds are the decrypted values for one tenant + repo.
type Creds struct {
	AzureTenant  string
	ClientID     string
	ClientSecret string
	Passphrase   string
	AccessKey    string
	SecretKey    string
}

func (e *Engine) Creds(t store.Tenant, r store.Repo) (Creds, error) {
	var (
		c   = Creds{AzureTenant: t.AzureTenant, ClientID: t.ClientID}
		err error
	)

	open := func(dst *string, v, what string) {
		if err != nil {
			return
		}

		*dst, err = e.Box.Open(v)
		if err != nil {
			err = fmt.Errorf("decrypting %s: %w", what, err)
		}
	}

	open(&c.ClientSecret, t.ClientSecret, "client secret")
	open(&c.Passphrase, r.Passphrase, "repo password")
	open(&c.AccessKey, r.AccessKey, "S3 access key")
	open(&c.SecretKey, r.SecretKey, "S3 secret key")

	return c, err
}

func (e *Engine) RepoDir(r store.Repo) string    { return e.Cfg.RepoDir(r.ID) }
func (e *Engine) ConfigFile(r store.Repo) string { return filepath.Join(e.RepoDir(r), ".corso.toml") }

// env builds the child environment. Nothing secret goes on the command line.
func (e *Engine) env(r store.Repo, c Creds) []string {
	dir := e.RepoDir(r)

	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + dir,
		"CORSO_CONFIG_DIR=" + dir,
		"XDG_CACHE_HOME=" + e.Cfg.CacheDir(),
		"AZURE_TENANT_ID=" + c.AzureTenant,
		"AZURE_CLIENT_ID=" + c.ClientID,
		"AZURE_CLIENT_SECRET=" + c.ClientSecret,
		"CORSO_PASSPHRASE=" + c.Passphrase,
		"AWS_ACCESS_KEY_ID=" + c.AccessKey,
		"AWS_SECRET_ACCESS_KEY=" + c.SecretKey,
	}
}

// StorageArgs are the flags that identify a repo's storage.
// NormalizeEndpoint strips a scheme and trailing slash from an S3 endpoint.
// plainHTTP is true when the user wrote http://.
func NormalizeEndpoint(ep string) (host string, plainHTTP bool) {
	ep = strings.TrimSpace(ep)
	lower := strings.ToLower(ep)

	switch {
	case strings.HasPrefix(lower, "http://"):
		ep, plainHTTP = ep[len("http://"):], true
	case strings.HasPrefix(lower, "https://"):
		ep = ep[len("https://"):]
	}

	return strings.TrimRight(ep, "/"), plainHTTP
}

func StorageArgs(r store.Repo) []string {
	if r.Kind == "filesystem" {
		return []string{"filesystem", "--path", r.Path}
	}

	a := []string{"s3", "--bucket", r.Bucket}

	ep, plain := NormalizeEndpoint(r.Endpoint)
	if plain {
		r.DisableTLS = true
	}

	if ep != "" {
		a = append(a, "--endpoint", ep)
	}

	if r.Prefix != "" {
		a = append(a, "--prefix", r.Prefix)
	}

	if r.Region != "" {
		a = append(a, "--region", r.Region)
	}

	if r.DisableTLS {
		a = append(a, "--disable-tls")
	}

	if r.SkipVerify {
		a = append(a, "--disable-tls-verification")
	}

	return a
}

// Services the engine supports and the flag naming the protected resource.
var ResourceFlag = map[string]string{
	"exchange":   "--mailbox",
	"onedrive":   "--user",
	"sharepoint": "--site",
	"groups":     "--group",
}

// Request describes one engine invocation.
type Request struct {
	Tenant store.Tenant
	Repo   store.Repo
	Args   []string // subcommand and its flags, without the common flags
	JSON   bool     // add --json and capture stdout for parsing
	Debug  bool
	// LogPath is the combined terminal log for the job.
	LogPath string
	// OnLine receives each output line as it is written.
	OnLine func(stream, line string)
}

type Result struct {
	ExitCode int
	Stdout   []byte
	Err      error
}

var secretFlag = regexp.MustCompile(`(?i)(--(?:passphrase|azure-client-secret|aws-secret-access-key|aws-access-key|aws-session-token|new-passphrase)\s+)\S+`)

// Redact masks secret flag values in a command line (none are passed today,
// but this keeps logs safe if one ever is).
func Redact(s string) string { return secretFlag.ReplaceAllString(s, "${1}****") }

// Run executes the engine and blocks until it exits or ctx is cancelled.
// Cancelling sends SIGINT to the process group, then SIGKILL after 60s.
func (e *Engine) Run(ctx context.Context, req Request) Result {
	c, err := e.Creds(req.Tenant, req.Repo)
	if err != nil {
		return Result{ExitCode: -1, Err: err}
	}

	if err := os.MkdirAll(e.RepoDir(req.Repo), 0o700); err != nil {
		return Result{ExitCode: -1, Err: err}
	}

	engineLog := strings.TrimSuffix(req.LogPath, ".log") + ".engine.log"

	args := append([]string{}, req.Args...)
	args = append(args,
		"--config-file", e.ConfigFile(req.Repo),
		"--hide-progress",
		"--log-file", engineLog,
		"--no-stats")

	if req.JSON {
		args = append(args, "--json")
	}

	if req.Debug {
		args = append(args, "--log-level", "debug", "--debug-api-calls")
	}

	if err := os.MkdirAll(filepath.Dir(req.LogPath), 0o700); err != nil {
		return Result{ExitCode: -1, Err: err}
	}

	logf, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Result{ExitCode: -1, Err: err}
	}
	defer logf.Close()

	var mu sync.Mutex

	write := func(stream, line string) {
		mu.Lock()
		defer mu.Unlock()

		fmt.Fprintf(logf, "%s %s\n", time.Now().UTC().Format("15:04:05"), line)

		if req.OnLine != nil {
			req.OnLine(stream, line)
		}
	}

	write("meta", fmt.Sprintf("== %s %s: %s %s", product.Name, product.Version, filepath.Base(e.Cfg.EnginePath), Redact(strings.Join(args, " "))))
	write("meta", "== engine detail log: "+engineLog)

	cmd := exec.Command(e.Cfg.EnginePath, args...)
	cmd.Env = e.env(req.Repo, c)
	cmd.Dir = e.RepoDir(req.Repo)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	start := time.Now()

	if err := cmd.Start(); err != nil {
		write("meta", "== failed to start engine: "+err.Error())
		return Result{ExitCode: -1, Err: err}
	}

	var (
		wg     sync.WaitGroup
		outBuf bytes.Buffer
	)

	pump := func(r io.Reader, stream string, keep *bytes.Buffer) {
		defer wg.Done()

		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)

		for sc.Scan() {
			line := sc.Text()
			if keep != nil {
				keep.WriteString(line)
				keep.WriteByte('\n')
			}

			write(stream, line)
		}
	}

	wg.Add(2)

	go pump(stdout, "stdout", &outBuf)
	go pump(stderr, "stderr", nil)

	done := make(chan error, 1)

	go func() {
		wg.Wait()
		done <- cmd.Wait()
	}()

	var waitErr error

	select {
	case waitErr = <-done:
	case <-ctx.Done():
		write("meta", "== cancelling: sending interrupt")
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)

		select {
		case waitErr = <-done:
		case <-time.After(60 * time.Second):
			write("meta", "== engine did not stop within 60s: killing")
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			waitErr = <-done
		}
	}

	code := 0

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code = exitErr.ExitCode()
	} else if waitErr != nil {
		code = -1
	}

	write("meta", fmt.Sprintf("== exit code %d after %s", code, time.Since(start).Round(time.Second)))

	res := Result{ExitCode: code, Stdout: outBuf.Bytes()}
	if code != 0 {
		res.Err = fmt.Errorf("engine exited with code %d", code)
	}

	if ctx.Err() != nil {
		res.Err = context.Canceled
	}

	return res
}

// PinOwner writes corso_user and corso_host into the repo's config file so
// the Kopia owner stays the same on any host (needed for maintenance after
// the server moves to a new VM).
func (e *Engine) PinOwner(r store.Repo) error {
	path := e.ConfigFile(r)

	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	lines := strings.Split(string(b), "\n")
	out := lines[:0]

	for _, l := range lines {
		k := strings.TrimSpace(strings.SplitN(l, "=", 2)[0])
		if k == "corso_user" || k == "corso_host" {
			continue
		}

		out = append(out, l)
	}

	text := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
	text = fmt.Sprintf("corso_user = %q\ncorso_host = %q\n", r.MaintUser, r.MaintHost) + text

	return os.WriteFile(path, []byte(text), 0o600)
}

// ConfigExists reports whether the repo has been connected on this host.
func (e *Engine) ConfigExists(r store.Repo) bool {
	_, err := os.Stat(e.ConfigFile(r))
	return err == nil
}

// ResetConfig removes the local config so the next connect starts clean
// (used after storage settings change).
func (e *Engine) ResetConfig(r store.Repo) error {
	dir := e.RepoDir(r)

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	for _, en := range entries {
		n := en.Name()
		if n == ".corso.toml" || strings.HasPrefix(n, "repository-") {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}

	return nil
}

// RepoIDFromConfig reads repo_id from the config file.
func (e *Engine) RepoIDFromConfig(r store.Repo) string {
	b, err := os.ReadFile(e.ConfigFile(r))
	if err != nil {
		return ""
	}

	for _, l := range strings.Split(string(b), "\n") {
		parts := strings.SplitN(l, "=", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[0]) == "repo_id" {
			return strings.Trim(strings.TrimSpace(parts[1]), `"'`)
		}
	}

	return ""
}
