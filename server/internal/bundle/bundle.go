// Package bundle exports and imports the encrypted config bundle: everything
// needed to rebuild a server on a new VM (database, master key, repo configs),
// sealed with a key derived from the bundle password.
//
// File layout: one line of plaintext JSON header, then the sealed body (a
// gzipped tar). The header lets the installer show what a bundle is before
// asking for the password.
package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/product"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

const Format = "librearca-bundle"

type Header struct {
	Format    string            `json:"format"`
	Version   int               `json:"version"`
	App       string            `json:"app"`
	Schema    int               `json:"schema"`
	CreatedAt string            `json:"createdAt"`
	Host      string            `json:"host"`
	KDF       secrets.KDFParams `json:"kdf"`
}

type manifestEntry struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// FileName is the conventional name for a bundle created now.
func FileName(host string, t time.Time) string {
	return fmt.Sprintf("%s-config-%s-%s.bundle", product.Slug, safe(host), t.UTC().Format("20060102T150405Z"))
}

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.' {
			return r
		}

		return '_'
	}, s)
}

// Export builds a bundle from the live database and files.
func Export(ctx context.Context, s *store.Store, cfg config.Config, password string) ([]byte, Header, error) {
	if len(password) < 8 {
		return nil, Header{}, errors.New("bundle password must be at least 8 characters")
	}

	host, _ := os.Hostname()
	schema, _ := s.SchemaVersion(ctx)

	files := map[string][]byte{}

	// Consistent DB snapshot.
	tmp := filepath.Join(cfg.DataDir, ".bundle-snapshot.db")
	_ = os.Remove(tmp)

	if _, err := s.DB.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return nil, Header{}, fmt.Errorf("snapshotting database: %w", err)
	}

	db, err := os.ReadFile(tmp)
	_ = os.Remove(tmp)

	if err != nil {
		return nil, Header{}, err
	}

	files["app.db"] = db

	key, err := os.ReadFile(cfg.MasterKeyPath())
	if err != nil {
		return nil, Header{}, fmt.Errorf("reading master key: %w", err)
	}

	files["master.key"] = key

	repos, _ := s.Repos(ctx)
	for _, r := range repos {
		p := filepath.Join(cfg.RepoDir(r.ID), ".corso.toml")
		if b, err := os.ReadFile(p); err == nil {
			files[fmt.Sprintf("repos/%d/corso.toml", r.ID)] = b
		}
	}

	var manifest []manifestEntry

	for name, b := range files {
		sum := sha256.Sum256(b)
		manifest = append(manifest, manifestEntry{Name: name, SHA256: hex.EncodeToString(sum[:]), Size: len(b)})
	}

	mb, _ := json.MarshalIndent(manifest, "", "  ")
	files["manifest.json"] = mb

	var body bytes.Buffer

	gz := gzip.NewWriter(&body)
	tw := tar.NewWriter(gz)

	for name, b := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
			return nil, Header{}, err
		}

		if _, err := tw.Write(b); err != nil {
			return nil, Header{}, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, Header{}, err
	}

	if err := gz.Close(); err != nil {
		return nil, Header{}, err
	}

	kdf, err := secrets.NewKDFParams()
	if err != nil {
		return nil, Header{}, err
	}

	box, err := secrets.FromPassword(password, kdf)
	if err != nil {
		return nil, Header{}, err
	}

	sealed, err := box.SealBytes(body.Bytes())
	if err != nil {
		return nil, Header{}, err
	}

	h := Header{
		Format: Format, Version: 1, App: product.Version, Schema: schema,
		CreatedAt: time.Now().UTC().Format(time.RFC3339), Host: host, KDF: kdf,
	}

	hb, _ := json.Marshal(h)

	var out bytes.Buffer
	out.Write(hb)
	out.WriteByte('\n')
	out.Write(sealed)

	return out.Bytes(), h, nil
}

// ReadHeader returns a bundle's header without decrypting it.
func ReadHeader(r io.Reader) (Header, []byte, error) {
	br := bufio.NewReader(r)

	line, err := br.ReadBytes('\n')
	if err != nil {
		return Header{}, nil, errors.New("not a bundle file (no header)")
	}

	var h Header
	if err := json.Unmarshal(line, &h); err != nil || h.Format != Format {
		return Header{}, nil, errors.New("not a " + product.Name + " bundle file")
	}

	rest, err := io.ReadAll(br)

	return h, rest, err
}

// Contents is a decrypted bundle.
type Contents struct {
	Header Header
	Files  map[string][]byte
}

// Open decrypts and verifies a bundle.
func Open(data []byte, password string) (Contents, error) {
	h, sealed, err := ReadHeader(bytes.NewReader(data))
	if err != nil {
		return Contents{}, err
	}

	if h.Version != 1 {
		return Contents{}, fmt.Errorf("bundle format version %d is not supported by this build", h.Version)
	}

	if h.Schema > store.LatestSchemaVersion() {
		return Contents{}, fmt.Errorf("bundle is from a newer %s (schema v%d, this build supports v%d): install that version or newer",
			product.Name, h.Schema, store.LatestSchemaVersion())
	}

	box, err := secrets.FromPassword(password, h.KDF)
	if err != nil {
		return Contents{}, err
	}

	body, err := box.OpenBytes(sealed)
	if err != nil {
		return Contents{}, errors.New("wrong bundle password, or the file is damaged")
	}

	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return Contents{}, err
	}

	tr := tar.NewReader(gz)
	files := map[string][]byte{}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return Contents{}, err
		}

		b, err := io.ReadAll(io.LimitReader(tr, 1<<30))
		if err != nil {
			return Contents{}, err
		}

		files[hdr.Name] = b
	}

	var manifest []manifestEntry
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		return Contents{}, errors.New("bundle manifest is missing or damaged")
	}

	for _, m := range manifest {
		sum := sha256.Sum256(files[m.Name])
		if hex.EncodeToString(sum[:]) != m.SHA256 {
			return Contents{}, fmt.Errorf("bundle file %s failed its checksum", m.Name)
		}
	}

	if files["app.db"] == nil || files["master.key"] == nil {
		return Contents{}, errors.New("bundle is missing the database or key")
	}

	return Contents{Header: h, Files: files}, nil
}

// Install writes a decrypted bundle into place. The server must not be
// running. Existing files are moved aside with a .before-restore suffix.
func Install(c Contents, cfg config.Config) error {
	if err := cfg.EnsureDirs(); err != nil {
		return err
	}

	backup := func(p string) {
		if _, err := os.Stat(p); err == nil {
			_ = os.Rename(p, p+".before-restore")
		}
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		backup(cfg.DBPath() + suffix)
	}

	backup(cfg.MasterKeyPath())

	if err := os.WriteFile(cfg.MasterKeyPath(), c.Files["master.key"], 0o400); err != nil {
		return err
	}

	if err := os.WriteFile(cfg.DBPath(), c.Files["app.db"], 0o600); err != nil {
		return err
	}

	for name, b := range c.Files {
		if !strings.HasPrefix(name, "repos/") || !strings.HasSuffix(name, "/corso.toml") {
			continue
		}

		id := strings.TrimSuffix(strings.TrimPrefix(name, "repos/"), "/corso.toml")
		if strings.ContainsAny(id, "/.\\") {
			continue
		}

		dir := filepath.Join(cfg.DataDir, "repos", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}

		if err := os.WriteFile(filepath.Join(dir, ".corso.toml"), b, 0o600); err != nil {
			return err
		}
	}

	// Open once to run migrations and mark everything paused for review.
	s, err := store.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("opening restored database: %w", err)
	}
	defer s.Close()

	ctx := context.Background()
	_ = s.SetSetting(ctx, "paused", "1")
	_ = s.SetSetting(ctx, "restored_from", c.Header.Host+" at "+c.Header.CreatedAt)
	_, _ = s.DB.ExecContext(ctx, `UPDATE repos SET status = 'new', status_detail = 'restored from bundle: connect to verify' WHERE archive = 0`)
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM sessions`)
	s.LogChange(ctx, "installer", "restored config bundle from "+c.Header.Host+" ("+c.Header.CreatedAt+")")

	return nil
}
