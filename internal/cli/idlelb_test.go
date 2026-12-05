package cli

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLoadBalancersCountReadyPods(t *testing.T) {
	sel := func(s *corev1.Service, k, v string) *corev1.Service {
		s.Spec.Selector = map[string]string{k: v}
		return s
	}
	pod := func(name, app string, ok corev1.ConditionStatus) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Labels: map[string]string{"app": app}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ok}}}}
	}
	cs := fake.NewSimpleClientset(sel(svc("web", "", "", "", true), "app", "web"), sel(svc("dead", "", "", "", true), "app", "dead"), svc("manual", "", "", "", true))
	pods := []corev1.Pod{pod("w1", "web", corev1.ConditionTrue), pod("w2", "web", corev1.ConditionFalse), pod("d1", "dead", corev1.ConditionFalse)}
	got, err := loadBalancers(context.Background(), cs, pods)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string][2]int{}
	for _, l := range got {
		n := 0
		if l.HasSelector {
			n = 1
		}
		byName[l.Name] = [2]int{n, l.Ready}
	}
	if byName["web"] != [2]int{1, 1} || byName["dead"] != [2]int{1, 0} || byName["manual"] != [2]int{0, 0} {
		t.Fatalf("got %v", byName)
	}
}
