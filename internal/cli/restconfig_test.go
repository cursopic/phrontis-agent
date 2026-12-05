package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// An empty --context (what the MCP Bundle passes when the user leaves "Kubernetes context" blank) means the
// kubeconfig's current context; a named one wins over it.
func TestRestConfigEmptyContextIsCurrent(t *testing.T) {
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := `apiVersion: v1
kind: Config
current-context: b
clusters:
- {name: a, cluster: {server: "http://127.0.0.1:1"}}
- {name: b, cluster: {server: "http://127.0.0.1:2"}}
contexts:
- {name: a, context: {cluster: a, user: u}}
- {name: b, context: {cluster: b, user: u}}
users:
- {name: u, user: {}}
`
	if err := os.WriteFile(kc, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kc)
	for _, c := range []struct{ flag, ctx, host string }{{"", "b", "http://127.0.0.1:2"}, {"a", "a", "http://127.0.0.1:1"}} {
		rc, got, err := RestConfig(c.flag)
		if err != nil {
			t.Fatalf("--context %q: %v", c.flag, err)
		}
		if got != c.ctx || rc.Host != c.host {
			t.Errorf("--context %q: got context %q host %q, want %q %q", c.flag, got, rc.Host, c.ctx, c.host)
		}
	}
}
