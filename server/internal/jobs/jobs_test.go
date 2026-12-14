package jobs

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

// A job that panics must fail on its own, not crash the server.
func TestPanickingJobFails(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, EtcDir: dir, LogDir: dir}

	st, err := store.Open(dir + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()

	tid, err := st.SaveTenant(ctx, store.Tenant{Name: "t", AzureTenant: "a", ClientID: "c"})
	if err != nil {
		t.Fatal(err)
	}

	m := NewManager(st, nil, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// GraphFor unset: discovery must fail cleanly.
	j := store.Job{ID: 1, Kind: KindDiscovery, TenantID: &tid}
	if err := m.safeRun(ctx, &j, dir+"/1.log"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("want not-configured error, got %v", err)
	}

	// A real panic (nil store) is recovered and becomes the job's error.
	bad := &Manager{Log: m.Log}
	j2 := store.Job{ID: 2, Kind: KindDiscovery, TenantID: &tid}

	func() {
		defer func() {
			if recover() != nil {
				t.Fatal("safeRun let a panic escape")
			}
		}()

		if err := bad.safeRun(ctx, &j2, dir+"/2.log"); err == nil || !strings.Contains(err.Error(), "internal error") {
			t.Fatalf("want internal error, got %v", err)
		}
	}()

	b, _ := os.ReadFile(dir + "/2.log")
	if !strings.Contains(string(b), "internal error") {
		t.Fatalf("panic not written to the job log: %q", b)
	}
}
