package bundle

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

// CorsoSetup is a plain Corso install as found on an existing VM.
type CorsoSetup struct {
	TOMLPath string // .corso.toml
	EnvPath  string // optional KEY=VALUE file with AZURE_*, CORSO_PASSPHRASE, AWS_*
	Name     string // display name for the tenant and repo
	// AsArchive registers the repo read-only (the recommended path: new
	// backups go to a fresh repo, the old one stays browsable).
	AsArchive bool
}

func parseKV(path string, sep string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := map[string]string{}
	sc := bufio.NewScanner(f)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}

		line = strings.TrimPrefix(line, "export ")

		k, v, ok := strings.Cut(line, sep)
		if !ok {
			continue
		}

		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		out[strings.TrimSpace(k)] = v
	}

	return out, sc.Err()
}

// ImportCorso creates a tenant and repo from a plain Corso config. The
// server must not be running. Returns a short report.
func ImportCorso(ctx context.Context, cfg config.Config, in CorsoSetup) (string, error) {
	tv, err := parseKV(in.TOMLPath, "=")
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", in.TOMLPath, err)
	}

	env := map[string]string{}
	if in.EnvPath != "" {
		if env, err = parseKV(in.EnvPath, "="); err != nil {
			return "", fmt.Errorf("reading %s: %w", in.EnvPath, err)
		}
	}

	get := func(keys ...string) string {
		for _, k := range keys {
			if v := env[k]; v != "" {
				return v
			}

			if v := tv[k]; v != "" {
				return v
			}

			if k == strings.ToUpper(k) {
				if v := os.Getenv(k); v != "" {
					return v
				}
			}
		}

		return ""
	}

	if err := cfg.EnsureDirs(); err != nil {
		return "", err
	}

	box, err := secrets.LoadOrCreate(cfg.MasterKeyPath())
	if err != nil {
		return "", err
	}

	s, err := store.Open(cfg.DBPath())
	if err != nil {
		return "", err
	}
	defer s.Close()

	name := in.Name
	if name == "" {
		name = "Imported"
	}

	azTenant := get("AZURE_TENANT_ID", "azure_tenantid")
	clientID := get("AZURE_CLIENT_ID")
	secret := get("AZURE_CLIENT_SECRET")
	pass := get("CORSO_PASSPHRASE", "passphrase")

	var missing []string

	for k, v := range map[string]string{"Azure tenant ID": azTenant, "Azure client ID": clientID, "Azure client secret": secret, "repo password (CORSO_PASSPHRASE)": pass} {
		if v == "" {
			missing = append(missing, k)
		}
	}

	sealedSecret, _ := box.Seal(secret)

	tid, err := s.SaveTenant(ctx, store.Tenant{
		Name: name, AzureTenant: azTenant, ClientID: clientID, ClientSecret: sealedSecret,
	})
	if err != nil {
		return "", err
	}

	kind := "s3"
	if strings.EqualFold(tv["provider"], "filesystem") {
		kind = "filesystem"
	}

	seal := func(v string) string { x, _ := box.Seal(v); return x }

	r := store.Repo{
		TenantID:    tid,
		Name:        name + " (imported Corso repo)",
		Kind:        kind,
		Endpoint:    tv["endpoint"],
		Bucket:      tv["bucket"],
		Prefix:      tv["prefix"],
		Region:      tv["region"],
		DisableTLS:  tv["disable_tls"] == "true",
		SkipVerify:  tv["disable_tls_verification"] == "true",
		Path:        tv["path"],
		AccessKey:   seal(get("AWS_ACCESS_KEY_ID", "aws_access_key_id")),
		SecretKey:   seal(get("AWS_SECRET_ACCESS_KEY", "aws_secret_access_key")),
		Passphrase:  seal(pass),
		CorsoRepoID: tv["repo_id"],
		MaintUser:   tv["corso_user"],
		MaintHost:   tv["corso_host"],
		Archive:     in.AsArchive,
		Status:      "new",
	}

	if r.MaintUser == "" || r.MaintHost == "" {
		// Kopia recorded the old VM's user@host; keep it so maintenance
		// on the archive (if ever run) is still owned by the same identity.
		r.StatusDetail = "imported: maintenance owner unknown (old VM's user@host); set it in the repo settings if you run maintenance"
	} else {
		r.StatusDetail = "imported: connect to verify"
	}

	if kind == "s3" && r.Bucket == "" {
		return "", errors.New("the Corso config has no bucket; is this the right .corso.toml?")
	}

	if _, err := s.SaveRepo(ctx, r); err != nil {
		return "", err
	}

	_ = s.SetSetting(ctx, "paused", "1")
	s.LogChange(ctx, "installer", "imported plain Corso config from "+in.TOMLPath)

	report := fmt.Sprintf("Imported tenant %q and repo (%s, bucket %q, endpoint %q).", name, kind, r.Bucket, r.Endpoint)
	if in.AsArchive {
		report += " The repo is registered as a read-only archive."
	}

	if len(missing) > 0 {
		report += " Missing values to fill in under Settings: " + strings.Join(missing, ", ") + "."
	}

	return report, nil
}
