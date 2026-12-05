package report

import "testing"

func TestGitOpsOf(t *testing.T) {
	for _, c := range []struct {
		name string
		in   map[string]string
		want string
	}{
		{"argo annotation", map[string]string{"argocd.argoproj.io/tracking-id": "app:apps/Deployment:shop/web"}, "argocd"},
		{"flux kustomize", map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}, "flux"},
		{"flux helm", map[string]string{"helm.toolkit.fluxcd.io/name": "web", "helm.toolkit.fluxcd.io/namespace": "shop"}, "flux"},
		{"flux half a pair", map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps"}, ""},
		{"helm instance label alone", map[string]string{"app.kubernetes.io/instance": "web"}, ""},
		{"none", nil, ""},
	} {
		if got := GitOpsOf(c.in); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := GitOpsOf(nil, map[string]string{"argocd.argoproj.io/tracking-id": "x"}); got != "argocd" {
		t.Errorf("second map ignored: %q", got)
	}
}
