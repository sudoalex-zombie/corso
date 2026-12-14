// Command librearca is the LibreArca server: web GUI, API, scheduler and job
// runner around the backup engine. It also has the offline subcommands the
// installer uses (restore-bundle, import-corso, setup-token).
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/sudoalex-zombie/corso/server/internal/api"
	"github.com/sudoalex-zombie/corso/server/internal/bundle"
	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/product"
	"github.com/sudoalex-zombie/corso/server/internal/sched"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
	"github.com/sudoalex-zombie/corso/server/internal/webdist"
)

const usage = `LibreArca server

Usage:
  librearca serve           [flags]   run the server (systemd runs this)
  librearca setup-token     [flags]   print the first-run setup token
  librearca bundle-info     FILE      show what a config bundle contains (no password)
  librearca restore-bundle  [flags] FILE
                                      install a config bundle (server must be stopped)
  librearca fetch-bundle    --endpoint E --bucket B [--region R] [--name N] --out FILE
                                      download a config bundle from S3 (keys from
                                      AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY; newest if no name)
  librearca import-corso    [flags] --toml PATH [--env PATH] [--name NAME] [--archive]
                                      register an existing Corso repo
  librearca version

Common flags: --data-dir --etc-dir --log-dir --engine --listen --tls --tls-cert --tls-key
(or LIBREARCA_* environment variables).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	cmd, args := os.Args[1], os.Args[2:]

	var err error

	switch cmd {
	case "serve":
		err = serve(args)
	case "setup-token":
		err = setupToken(args)
	case "bundle-info":
		err = bundleInfo(args)
	case "restore-bundle":
		err = restoreBundle(args)
	case "import-corso":
		err = importCorso(args)
	case "fetch-bundle":
		err = fetchBundle(args)
	case "version", "--version", "-v":
		fmt.Println(product.Name, product.Version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func loadConfig(name string, args []string, extra func(fs *flag.FlagSet)) (config.Config, *flag.FlagSet, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	if extra != nil {
		extra(fs)
	}

	cfg, err := config.FromFlags(fs, args)

	return cfg, fs, err
}

// ---------------------------------------------------------------------------
// serve
// ---------------------------------------------------------------------------

func serve(args []string) error {
	cfg, _, err := loadConfig("serve", args, nil)
	if err != nil {
		return err
	}

	if err := cfg.EnsureDirs(); err != nil {
		return err
	}

	logFile, err := os.OpenFile(filepath.Join(cfg.LogDir, product.Slug+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer logFile.Close()

	log := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logFile), &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	box, err := secrets.LoadOrCreate(cfg.MasterKeyPath())
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if id, _ := st.Setting(ctx, "install_id"); id == "" {
		_ = st.SetSetting(ctx, "install_id", secrets.RandomToken(12))
	}

	if tok, err := api.EnsureSetupToken(ctx, st, cfg.SetupTokenPath()); err != nil {
		return err
	} else if tok != "" {
		log.Info("no admin user yet: open the web GUI and use the setup token", "file", cfg.SetupTokenPath())
	}

	if _, err := os.Stat(cfg.EnginePath); err != nil {
		log.Error("engine binary not found; jobs will fail until it is installed", "path", cfg.EnginePath)
	}

	eng := &engine.Engine{Cfg: cfg, Box: box}
	mgr := jobs.NewManager(st, eng, cfg, log)

	srv := &api.Server{
		Cfg: cfg, Store: st, Box: box, Engine: eng, Jobs: mgr, Log: log,
		Web: webdist.FS(), Started: time.Now(),
	}

	mgr.GraphFor = srv.GraphFor

	sc := &sched.Scheduler{Store: st, Jobs: mgr, Log: log, Bundle: srv.NightlyBundle}
	srv.Sched = sc

	restart := make(chan struct{}, 1)
	srv.Restart = func() {
		select {
		case restart <- struct{}{}:
		default:
		}
	}

	go mgr.Run(ctx) // marks interrupted jobs first

	if err := sc.Reload(ctx); err != nil {
		return err
	}

	go func() {
		time.Sleep(30 * time.Second) // let the dispatcher settle
		sc.CatchUp(ctx)
	}()

	go srv.ActiveHostLoop(ctx)

	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Router(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	errCh := make(chan error, 1)

	go func() {
		log.Info("starting", "name", product.Name, "version", product.Version, "listen", cfg.Listen, "tls", cfg.TLSMode)

		switch cfg.TLSMode {
		case "off":
			errCh <- hs.ListenAndServe()
		case "files":
			errCh <- hs.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
		default:
			cert, key, err := ensureSelfSigned(cfg)
			if err != nil {
				errCh <- err
				return
			}

			hs.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			errCh <- hs.ListenAndServeTLS(cert, key)
		}
	}()

	var restarting bool

	select {
	case <-ctx.Done():
	case <-restart:
		restarting = true
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	log.Info("shutting down", "restart", restarting)

	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_ = hs.Shutdown(sctx)

	if restarting {
		// systemd (Restart=always) starts us again with the new env file.
		os.Exit(75)
	}

	return nil
}

// ensureSelfSigned creates a long-lived self-signed certificate on first use.
func ensureSelfSigned(cfg config.Config) (string, string, error) {
	dir := filepath.Join(cfg.EtcDir, "tls")
	certPath, keyPath := filepath.Join(dir, "self-signed.crt"), filepath.Join(dir, "self-signed.key")

	if _, err := os.Stat(certPath); err == nil {
		return certPath, keyPath, nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}

	host, _ := os.Hostname()
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))

	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host, Organization: []string{product.Name}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(5, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host, "localhost"},
	}

	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				tpl.IPAddresses = append(tpl.IPAddresses, ipn.IP)
			}
		}
	}

	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}

	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}

	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return "", "", err
	}

	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return "", "", err
	}

	return certPath, keyPath, nil
}

// ---------------------------------------------------------------------------
// offline subcommands
// ---------------------------------------------------------------------------

func setupToken(args []string) error {
	cfg, _, err := loadConfig("setup-token", args, nil)
	if err != nil {
		return err
	}

	b, err := os.ReadFile(cfg.SetupTokenPath())
	if err != nil {
		if os.IsNotExist(err) {
			return errors.New("no setup token: an admin already exists, or the server has not started yet")
		}

		return err
	}

	fmt.Println(strings.TrimSpace(string(b)))

	return nil
}

func bundleInfo(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: librearca bundle-info FILE")
	}

	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()

	h, _, err := bundle.ReadHeader(f)
	if err != nil {
		return err
	}

	fmt.Printf("format:   %s v%d\napp:      %s\nschema:   %d (this build supports up to %d)\ncreated:  %s\nfrom host: %s\n",
		h.Format, h.Version, h.App, h.Schema, store.LatestSchemaVersion(), h.CreatedAt, h.Host)

	return nil
}

func readPassword(file, prompt string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}

		return strings.TrimRight(string(b), "\r\n"), nil
	}

	if v := os.Getenv("LIBREARCA_BUNDLE_PASSWORD"); v != "" {
		return v, nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		return strings.TrimRight(string(b), "\r\n"), err
	}

	fmt.Fprint(os.Stderr, prompt)

	b, err := term.ReadPassword(int(os.Stdin.Fd()))

	fmt.Fprintln(os.Stderr)

	return string(b), err
}

func restoreBundle(args []string) error {
	var pwFile string

	cfg, fs, err := loadConfig("restore-bundle", args, func(fs *flag.FlagSet) {
		fs.StringVar(&pwFile, "password-file", "", "file holding the bundle password (default: prompt)")
	})
	if err != nil {
		return err
	}

	if fs.NArg() != 1 {
		return errors.New("usage: librearca restore-bundle [--password-file F] FILE")
	}

	data, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}

	pw, err := readPassword(pwFile, "Bundle password: ")
	if err != nil {
		return err
	}

	c, err := bundle.Open(data, pw)
	if err != nil {
		return err
	}

	if err := bundle.Install(c, cfg); err != nil {
		return err
	}

	fmt.Printf("Restored the config from %s (%s).\nSchedules are paused. Start the server, sign in, review the settings and click Enable.\n",
		c.Header.Host, c.Header.CreatedAt)

	return nil
}

func importCorso(args []string) error {
	var in bundle.CorsoSetup

	cfg, _, err := loadConfig("import-corso", args, func(fs *flag.FlagSet) {
		fs.StringVar(&in.TOMLPath, "toml", "", "path to the existing .corso.toml")
		fs.StringVar(&in.EnvPath, "env", "", "optional KEY=VALUE file with AZURE_*, CORSO_PASSPHRASE and AWS_* values")
		fs.StringVar(&in.Name, "name", "", "display name")
		fs.BoolVar(&in.AsArchive, "archive", true, "register the repo read-only (recommended)")
	})
	if err != nil {
		return err
	}

	if in.TOMLPath == "" {
		return errors.New("--toml is required")
	}

	msg, err := bundle.ImportCorso(context.Background(), cfg, in)
	if err != nil {
		return err
	}

	fmt.Println(msg)

	return nil
}

func fetchBundle(args []string) error {
	var (
		t         bundle.S3Target
		name, out string
		list      bool
	)

	fs := flag.NewFlagSet("fetch-bundle", flag.ContinueOnError)
	fs.StringVar(&t.Endpoint, "endpoint", "", "S3 endpoint host:port (empty = AWS)")
	fs.StringVar(&t.Bucket, "bucket", "", "bucket")
	fs.StringVar(&t.Region, "region", "", "region")
	fs.BoolVar(&t.DisableTLS, "disable-tls", false, "use plain HTTP")
	fs.BoolVar(&t.SkipVerify, "skip-verify", false, "accept a self-signed certificate")
	fs.StringVar(&name, "name", "", "bundle name (default: newest)")
	fs.StringVar(&out, "out", "", "where to write the bundle")
	fs.BoolVar(&list, "list", false, "only list bundles")

	if err := fs.Parse(args); err != nil {
		return err
	}

	t.AccessKey, t.SecretKey = os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
	if t.Bucket == "" || t.AccessKey == "" || t.SecretKey == "" {
		return errors.New("--bucket and the AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY environment variables are required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	all, err := t.List(ctx)
	if err != nil {
		return err
	}

	if list {
		for _, l := range all {
			fmt.Printf("%s\t%d\t%s\n", l.Name, l.Size, l.Modified.Format(time.RFC3339))
		}

		return nil
	}

	if name == "" {
		if len(all) == 0 {
			return errors.New("no config bundles in that bucket")
		}

		name = all[0].Name
	}

	if out == "" {
		return errors.New("--out is required")
	}

	data, err := t.Download(ctx, name)
	if err != nil {
		return err
	}

	if err := os.WriteFile(out, data, 0o600); err != nil {
		return err
	}

	if ah, err := t.ReadActiveHost(ctx); err == nil && ah != nil {
		fmt.Fprintf(os.Stderr, "note: server %s last used this bucket at %s. Stop it before enabling the new one.\n",
			ah.Host, ah.At.Local().Format(time.RFC1123))
	}

	fmt.Println(name)

	return nil
}
