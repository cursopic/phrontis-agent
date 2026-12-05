package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// S95: the owner index marks a ReplicaSet owned by Flux and a StatefulSet owned by Argo CD, and leaves a Helm-labeled one alone.
func TestOwnerIndexManagedInGit(t *testing.T) {
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-1", Labels: map[string]string{
		"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}}}
	st := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "db", Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "db:apps/StatefulSet:shop/db"}}}
	helm := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "q", Labels: map[string]string{"app.kubernetes.io/instance": "q"}}}
	_, _, owned, err := ownerIndex(context.Background(), fake.NewClientset(rs, st, helm), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"shop/ReplicaSet/web-1": "flux", "shop/StatefulSet/db": "argocd"}
	if !reflect.DeepEqual(owned, want) {
		t.Errorf("owned = %v, want %v", owned, want)
	}
}

// S106: the owner index reads GitOps from the Deployment that owns a ReplicaSet.
func TestOwnerIndexDeploymentGitOps(t *testing.T) {
	dep := func(name string, l, a map[string]string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, UID: types.UID("uid-" + name), Labels: l, Annotations: a}}
	}
	yes := true
	rs := func(name string) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name + "-1",
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: name, UID: types.UID("uid-" + name), Controller: &yes}}}}
	}
	objs := []runtime.Object{
		dep("kz", map[string]string{"kustomize.toolkit.fluxcd.io/name": "a", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}, nil), rs("kz"),
		dep("hm", map[string]string{"helm.toolkit.fluxcd.io/name": "a", "helm.toolkit.fluxcd.io/namespace": "flux-system"}, nil), rs("hm"),
		dep("ar", nil, map[string]string{"argocd.argoproj.io/tracking-id": "x"}), rs("ar"),
		dep("none", nil, nil), rs("none"),
	}
	_, _, owned, err := ownerIndex(context.Background(), fake.NewClientset(objs...), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"kz": "flux", "hm": "flux", "ar": "argocd", "none": ""} {
		if got := owned["shop/ReplicaSet/"+name+"-1"]; got != want {
			t.Errorf("%s: ReplicaSet gitops = %q, want %q", name, got, want)
		}
	}
}

// S106: no right to list Deployments (an older chart) warns, does not fail, and other sources still work.
func TestOwnerIndexDeploymentsForbidden(t *testing.T) {
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-1", Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "x"}}}
	cs := fake.NewClientset(rs)
	cs.PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "", errors.New("no"))
	})
	var w bytes.Buffer
	_, _, owned, err := ownerIndex(context.Background(), cs, &w)
	if err != nil {
		t.Fatal(err)
	}
	if owned["shop/ReplicaSet/web-1"] != "argocd" || !strings.Contains(w.String(), "Deployments") {
		t.Errorf("owned = %v, warn = %q", owned, w.String())
	}
}
