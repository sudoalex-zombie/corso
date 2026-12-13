// Package config holds the server's bootstrap settings: where its files live
// and how it listens. Everything else is stored in the database and edited in
// the GUI.
package config

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"

	"github.com/sudoalex-zombie/corso/server/internal/product"
)

type Config struct {
	// DataDir holds the database, repo working dirs and the Kopia cache.
	DataDir string
	// EtcDir holds the master key and TLS material.
	EtcDir string
	// LogDir holds server and job logs.
	LogDir string
	// EnginePath is the Corso engine binary the server runs for every job.
	EnginePath string
	// Listen is host:port.
	Listen string
	// TLSMode is "self-signed", "files" or "off".
	TLSMode string
	TLSCert string
	TLSKey  string
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

// FromFlags reads flags with env var fallbacks (LIBREARCA_DATA_DIR etc).
func FromFlags(fs *flag.FlagSet, args []string) (Config, error) {
	var c Config

	p := "/" + product.Slug
	fs.StringVar(&c.DataDir, "data-dir", env("LIBREARCA_DATA_DIR", "/var/lib"+p), "data directory")
	fs.StringVar(&c.EtcDir, "etc-dir", env("LIBREARCA_ETC_DIR", "/etc"+p), "config and key directory")
	fs.StringVar(&c.LogDir, "log-dir", env("LIBREARCA_LOG_DIR", "/var/log"+p), "log directory")
	fs.StringVar(&c.EnginePath, "engine", env("LIBREARCA_ENGINE", defaultEngine()), "path to the engine binary")
	fs.StringVar(&c.Listen, "listen", env("LIBREARCA_LISTEN", ":8443"), "listen address")
	fs.StringVar(&c.TLSMode, "tls", env("LIBREARCA_TLS", "self-signed"), "self-signed | files | off")
	fs.StringVar(&c.TLSCert, "tls-cert", env("LIBREARCA_TLS_CERT", ""), "certificate file (tls=files)")
	fs.StringVar(&c.TLSKey, "tls-key", env("LIBREARCA_TLS_KEY", ""), "key file (tls=files)")

	if err := fs.Parse(args); err != nil {
		return c, err
	}

	return c, nil
}

// defaultEngine looks for the engine next to the server binary.
func defaultEngine() string {
	exe, err := os.Executable()
	if err != nil {
		return product.Slug + "-engine"
	}

	return filepath.Join(filepath.Dir(exe), product.Slug+"-engine")
}

func (c Config) DBPath() string        { return filepath.Join(c.DataDir, product.Slug+".db") }
func (c Config) MasterKeyPath() string { return filepath.Join(c.EtcDir, "master.key") }
func (c Config) SetupTokenPath() string {
	return filepath.Join(c.DataDir, "setup-token")
}
func (c Config) RepoDir(id int64) string {
	return filepath.Join(c.DataDir, "repos", strconv.FormatInt(id, 10))
}
func (c Config) CacheDir() string   { return filepath.Join(c.DataDir, "cache") }
func (c Config) JobLogDir() string  { return filepath.Join(c.LogDir, "jobs") }
func (c Config) BundleDir() string  { return filepath.Join(c.DataDir, "bundles") }
func (c Config) ExportsDir() string { return filepath.Join(c.DataDir, "exports") }

// EnsureDirs creates the directories the server writes to.
func (c Config) EnsureDirs() error {
	for _, d := range []string{c.DataDir, c.EtcDir, c.LogDir, c.JobLogDir(), c.CacheDir(), c.BundleDir(), c.ExportsDir(), filepath.Join(c.DataDir, "repos")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}

	return nil
}
