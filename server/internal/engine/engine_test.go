package engine

import (
	"strings"
	"testing"

	"github.com/sudoalex-zombie/corso/server/internal/store"
)

func TestStorageArgsEndpointScheme(t *testing.T) {
	for _, tc := range []struct {
		ep, want string
		plain    bool
	}{
		{"http://10.10.10.3:9000", "10.10.10.3:9000", true},
		{"HTTPS://nas.lan:3900/", "nas.lan:3900", false},
		{"nas.lan:3900", "nas.lan:3900", false},
	} {
		a := strings.Join(StorageArgs(store.Repo{Kind: "s3", Bucket: "b", Endpoint: tc.ep}), " ")
		if !strings.Contains(a, "--endpoint "+tc.want+" ") && !strings.HasSuffix(a, "--endpoint "+tc.want) {
			t.Errorf("%q: args %q", tc.ep, a)
		}

		if strings.Contains(a, "--disable-tls") != tc.plain {
			t.Errorf("%q: disable-tls mismatch in %q", tc.ep, a)
		}
	}
}
