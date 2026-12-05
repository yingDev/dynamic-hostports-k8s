package main

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

const testNamespace = "default"
const testNode = "worker"

func testPod(name string, phase v1.PodPhase) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: map[string]string{labelKey: "8080.2222"}},
		Spec:       v1.PodSpec{NodeName: testNode},
		Status:     v1.PodStatus{Phase: phase, PodIP: "10.0.0.1"},
	}
}

func testNodeWithPool(pool string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNode, Annotations: map[string]string{nodePortPoolAnnotation: pool}}}
}

func serviceExists(t *testing.T, client kubernetes.Interface, name string) bool {
	_, err := client.CoreV1().Services(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// The pool only fits one pod: a pod that turns Failed (but is not deleted) must hand its ports to a waiting pod
func TestTerminatedPodReleasesNodePorts(t *testing.T) {
	holder := testPod("holder", v1.PodRunning)
	waiting := testPod("waiting", v1.PodRunning)
	client := fake.NewSimpleClientset(testNodeWithPool("30001-30002"), holder, waiting)
	handled := map[string]bool{}
	ips := map[string]string{}

	if err := handlePodEvent(client, watch.Added, holder, handled, ips); err != nil {
		t.Fatal(err)
	}
	if err := handlePodEvent(client, watch.Added, waiting, handled, ips); !errors.Is(err, errNodePortPoolExhausted) {
		t.Fatalf("expected pool exhausted, got %v", err)
	}

	holder.Status.Phase = v1.PodFailed
	if err := handlePodEvent(client, watch.Modified, holder, handled, ips); err != nil {
		t.Fatal(err)
	}
	if serviceExists(t, client, "holder-8080") || serviceExists(t, client, "holder-2222") {
		t.Fatal("services of the failed pod were not released")
	}

	if err := handlePodEvent(client, watch.Modified, waiting, handled, ips); err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods(testNamespace).Get(context.Background(), "waiting", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Annotations[podPortToAnnotation(8080)] == "" || pod.Annotations[podPortToAnnotation(2222)] == "" {
		t.Fatalf("waiting pod got no ports: %v", pod.Annotations)
	}
}

func TestDeleteStaleResourcesReleasesTerminatedPods(t *testing.T) {
	managed := func(name, forPod string) *v1.Service {
		return &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: map[string]string{
			managedByLabelKey: managedByLabelValue,
			forPodLabelKey:    forPod,
		}}}
	}
	client := fake.NewSimpleClientset(
		testPod("running", v1.PodRunning), testPod("failed", v1.PodFailed),
		managed("running-8080", "running"), managed("failed-8080", "failed"),
	)

	if err := deleteStaleResources(client, testNamespace); err != nil {
		t.Fatal(err)
	}
	if !serviceExists(t, client, "running-8080") {
		t.Fatal("service of the running pod was deleted")
	}
	if serviceExists(t, client, "failed-8080") {
		t.Fatal("service of the failed pod was kept")
	}
}
