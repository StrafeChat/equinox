package federation

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
)

// API replicas starting together on a fresh volume all end up with the one key on disk.
func TestKeyFileCreatedOnceByConcurrentReplicas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "federation.key")
	const n = 16
	pubs := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := LoadSigner(config.FederationConfig{KeyFile: path})
			if err != nil {
				t.Error(err)
				return
			}
			pubs[i] = s.PublicKeyBase64()
		}(i)
	}
	wg.Wait()
	again, err := LoadSigner(config.FederationConfig{KeyFile: path})
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range pubs {
		if p != again.PublicKeyBase64() {
			t.Fatalf("replica %d holds a key other than the one on disk", i)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".federation-key-*")); len(m) != 0 {
		t.Fatalf("temporary key files left behind: %v", m)
	}
}
