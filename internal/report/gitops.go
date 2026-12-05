package report

// GitOpsOf names the tool that owns an object, from its labels and annotations, or "". Only documented markers count:
//   - Argo CD: the annotation argocd.argoproj.io/tracking-id (default resource tracking,
//     https://argo-cd.readthedocs.io/en/stable/user-guide/resource_tracking/). The label app.kubernetes.io/instance is not
//     enough: Helm sets it too.
//   - Flux: the label pairs kustomize.toolkit.fluxcd.io/{name,namespace} (kustomize-controller) or
//     helm.toolkit.fluxcd.io/{name,namespace} (helm-controller): the owner labels the Flux docs select managed objects by.
//
// Several maps are read in order (object metadata, then pod template); the first hit wins.
func GitOpsOf(maps ...map[string]string) string {
	for _, m := range maps {
		switch {
		case m["argocd.argoproj.io/tracking-id"] != "":
			return "argocd"
		case m["kustomize.toolkit.fluxcd.io/name"] != "" && m["kustomize.toolkit.fluxcd.io/namespace"] != "",
			m["helm.toolkit.fluxcd.io/name"] != "" && m["helm.toolkit.fluxcd.io/namespace"] != "":
			return "flux"
		}
	}
	return ""
}
