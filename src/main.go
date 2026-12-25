package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	logLib "log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const servicePrefix = "dynamic-hostports-service"
const annotationPrefix = "dynamic-hostports.k8s"
const labelKey = "dynamic-hostports"

const managedByLabelKey = "app.kubernetes.io/managed-by"
const managedByLabelValue = annotationPrefix
const forPodLabelKey = "dynamic-hostports.k8s/for-pod"

// Optional node annotation listing the node ports that are reachable from outside, e.g. "10450,10451" or "10450-10457".
// When a pod's node has it, node ports are only allocated from this pool (instead of randomly by the apiserver).
// Used by vendor-kind on vast.ai, where only the "identity" ports of the instance are forwarded (external port == internal port).
const nodePortPoolAnnotation = annotationPrefix + "/node-port-pool"

// Pods that failed to get their services (e.g. pool exhausted) are retried at this interval
const retryInterval = 30 * time.Second

var errNodePortPoolExhausted = errors.New("node port pool exhausted")

var log = logLib.New(os.Stdout, "", 0)
var logErr = logLib.New(os.Stderr, "", 0)

// Will split a string of '8080.8082' to int32 array [8080, 8082]
func splitHostportStrings(portsString string) ([]int32, error) {
	splitted := strings.Split(portsString, ".")
	mapped := make([]int32, len(splitted))

	for i, val := range splitted {
		port, err := strconv.Atoi(val)
		if err != nil {
			return nil, err
		}
		if port <= 0 || port >= 65536 {
			return nil, errors.New("Port is not in valid range")
		}
		mapped[i] = int32(port)
	}

	return mapped, nil
}

func podPortToAnnotation(requestedPort int32) string {
	return annotationPrefix + "/" + strconv.Itoa(int(requestedPort))
}

func podPortToServiceName(pod *v1.Pod, requestedPort int32) string {
	return pod.Name + "-" + strconv.Itoa(int(requestedPort))
}

func endpointDefinition(meta metav1.ObjectMeta, pod *v1.Pod, requestedPort int32) *v1.Endpoints {
	return &v1.Endpoints{
		ObjectMeta: meta,
		Subsets: []v1.EndpointSubset{
			{
				Addresses: []v1.EndpointAddress{
					{
						IP: pod.Status.PodIP,
					},
				},
				Ports: []v1.EndpointPort{
					{
						Port: requestedPort,
						// Protocol: TODO: Detect the type of port of the port and then use TCP/UDP
					},
				},
			},
		},
	}
}

func serviceDefinition(client kubernetes.Interface, meta metav1.ObjectMeta, pod *v1.Pod, requestedPort int32, cachedExternalIPs map[string]string) *v1.Service {
	serviceDef := &v1.Service{
		ObjectMeta: meta,
		Spec: v1.ServiceSpec{
			Type: v1.ServiceTypeNodePort,
			Ports: []v1.ServicePort{
				{
					Port:       requestedPort,
					TargetPort: intstr.FromInt(int(requestedPort)),
					// Protocol: TODO: Detect the type of port of the port and then use TCP/UDP
				},
			},
		},
	}

	externalIp := getOrFetchExternalNodeIp(client, pod.Spec.NodeName, cachedExternalIPs)
	if externalIp != "" {
		serviceDef.Spec.ExternalIPs = []string{
			externalIp,
		}
	} else {
		log.Printf("[%s] Got no ip of node '%s' are you using minikube? The service will exposed over all nodes.", pod.Name, pod.Spec.NodeName)
	}

	return serviceDef
}

func shouldRetryWithoutExternalIPs(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "Use of external IPs is denied by admission control")
}

func createServiceAllowingExternalIPFallback(client kubernetes.Interface, namespace string, desired *v1.Service, pod *v1.Pod) (*v1.Service, error) {
	newService, err := client.CoreV1().Services(namespace).Create(
		context.Background(),
		desired,
		metav1.CreateOptions{},
	)
	if err == nil {
		return newService, nil
	}
	if len(desired.Spec.ExternalIPs) == 0 || !shouldRetryWithoutExternalIPs(err) {
		return nil, err
	}

	log.Printf("[%s] ExternalIPs are denied by cluster admission. Retrying without ExternalIPs.", pod.Name)
	desired.Spec.ExternalIPs = nil
	return client.CoreV1().Services(namespace).Create(
		context.Background(),
		desired,
		metav1.CreateOptions{},
	)
}

func updateServiceAllowingExternalIPFallback(client kubernetes.Interface, namespace string, existing *v1.Service, desired *v1.Service, pod *v1.Pod) (*v1.Service, error) {
	existing.Labels = desired.Labels
	existing.Spec.Type = desired.Spec.Type
	existing.Spec.ExternalIPs = desired.Spec.ExternalIPs
	existing.Spec.Ports[0].Port = desired.Spec.Ports[0].Port
	existing.Spec.Ports[0].TargetPort = desired.Spec.Ports[0].TargetPort

	updated, err := client.CoreV1().Services(namespace).Update(context.Background(), existing, metav1.UpdateOptions{})
	if err == nil {
		return updated, nil
	}
	if len(existing.Spec.ExternalIPs) == 0 || !shouldRetryWithoutExternalIPs(err) {
		return nil, err
	}

	log.Printf("[%s] ExternalIPs are denied by cluster admission during update. Retrying without ExternalIPs.", pod.Name)
	existing.Spec.ExternalIPs = nil
	return client.CoreV1().Services(namespace).Update(context.Background(), existing, metav1.UpdateOptions{})
}

func ensureEndpoints(client kubernetes.Interface, meta metav1.ObjectMeta, pod *v1.Pod, requestedPort int32) error {
	desired := endpointDefinition(meta, pod, requestedPort)
	_, err := client.CoreV1().Endpoints(pod.Namespace).Create(
		context.Background(),
		desired,
		metav1.CreateOptions{},
	)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}

	existing, err := client.CoreV1().Endpoints(pod.Namespace).Get(context.Background(), meta.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	existing.Labels = desired.Labels
	existing.Subsets = desired.Subsets
	_, err = client.CoreV1().Endpoints(pod.Namespace).Update(context.Background(), existing, metav1.UpdateOptions{})
	return err
}

// Parses "10450,10451 10452-10455" into [10450 10451 10452 10453 10454 10455]
func parsePortPool(s string) ([]int32, error) {
	var pool []int32
	for _, item := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		lo, hi := item, item
		if i := strings.Index(item, "-"); i >= 0 {
			lo, hi = item[:i], item[i+1:]
		}
		from, err1 := strconv.Atoi(lo)
		to, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || from <= 0 || to >= 65536 || from > to {
			return nil, fmt.Errorf("invalid port pool item %q", item)
		}
		for p := from; p <= to; p++ {
			pool = append(pool, int32(p))
		}
	}
	return pool, nil
}

func getNodePortPool(client kubernetes.Interface, nodeName string) ([]int32, error) {
	node, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return parsePortPool(node.Annotations[nodePortPoolAnnotation])
}

// Node ports are cluster wide, so every service in every namespace counts
func usedNodePorts(client kubernetes.Interface) (map[int32]bool, error) {
	services, err := client.CoreV1().Services("").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	used := map[int32]bool{}
	for _, service := range services.Items {
		for _, port := range service.Spec.Ports {
			if port.NodePort != 0 {
				used[port.NodePort] = true
			}
		}
	}
	return used, nil
}

func isNodePortConflict(err error) bool {
	return apierrors.IsInvalid(err) && strings.Contains(err.Error(), "provided port is already allocated")
}

// Creates the service with a free node port from the node's pool, or lets the apiserver pick one if the node has no pool
func createServiceFromNodePortPool(client kubernetes.Interface, desired *v1.Service, pod *v1.Pod) (*v1.Service, error) {
	pool, err := getNodePortPool(client, pod.Spec.NodeName)
	if err != nil {
		return nil, err
	}
	if len(pool) == 0 {
		return createServiceAllowingExternalIPFallback(client, pod.Namespace, desired, pod)
	}

	used, err := usedNodePorts(client)
	if err != nil {
		return nil, err
	}
	for _, port := range pool {
		if used[port] {
			continue
		}
		desired.Spec.Ports[0].NodePort = port
		newService, err := createServiceAllowingExternalIPFallback(client, pod.Namespace, desired, pod)
		if err == nil {
			log.Printf("[%s] Allocated node port %d from the pool of node '%s'", pod.Name, port, pod.Spec.NodeName)
			return newService, nil
		}
		if isNodePortConflict(err) {
			continue // taken in the meantime
		}
		return nil, err // includes AlreadyExists, handled by the caller
	}
	return nil, fmt.Errorf("%w: node '%s' has %d ports, all in use", errNodePortPoolExhausted, pod.Spec.NodeName, len(pool))
}

func ensureService(client kubernetes.Interface, meta metav1.ObjectMeta, pod *v1.Pod, requestedPort int32, cachedExternalIPs map[string]string) (*v1.Service, error) {
	desired := serviceDefinition(client, meta, pod, requestedPort, cachedExternalIPs)
	newService, err := createServiceFromNodePortPool(client, desired, pod)
	if err == nil {
		return newService, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, err
	}

	existing, err := client.CoreV1().Services(pod.Namespace).Get(context.Background(), meta.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if len(existing.Spec.Ports) == 0 {
		return nil, errors.New("existing service has no ports")
	}

	existing, err = updateServiceAllowingExternalIPFallback(client, pod.Namespace, existing, desired, pod)
	if err != nil {
		return nil, err
	}

	return existing, nil
}

func reconcileService(client kubernetes.Interface, pod *v1.Pod, requestedPort int32, cachedExternalIPs map[string]string) error {
	serviceName := podPortToServiceName(pod, requestedPort)

	meta := metav1.ObjectMeta{
		Name:      serviceName,
		Namespace: pod.Namespace,
		Labels: map[string]string{
			managedByLabelKey: managedByLabelValue,
			forPodLabelKey:    pod.Name,
		},
	}

	if pod.Annotations[podPortToAnnotation(requestedPort)] != "" {
		// The service (and its node port) is kept, but the pod IP changes when the pod sandbox is recreated, e.g. after a node reboot
		log.Printf("[%s] Pod already has service annotation for port %d. Only updating endpoint to %s.", pod.Name, requestedPort, pod.Status.PodIP)
		return ensureEndpoints(client, meta, pod, requestedPort)
	}
	log.Printf("[%s] Reconcile service for port %d", pod.Name, requestedPort)

	err := ensureEndpoints(client, meta, pod, requestedPort)
	if err != nil {
		return err
	}

	newService, err := ensureService(client, meta, pod, requestedPort, cachedExternalIPs)
	if err != nil {
		return err
	}

	err = addPodPortAnnotation(client, pod, requestedPort, newService.Spec.Ports[0].NodePort)
	if err != nil {
		return err
	}

	return nil
}

func getOrFetchExternalNodeIp(client kubernetes.Interface, nodeName string, cachedExternalIPs map[string]string) string {
	ip := ""
	knowsIP := false
	if ip, knowsIP = cachedExternalIPs[nodeName]; !knowsIP {
		node, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			log.Printf("Got an error while fetching external ip of node '%s'. %s", nodeName, err)
			return ""
		}
		for _, addr := range node.Status.Addresses {
			if addr.Type == v1.NodeExternalIP {
				ip = addr.Address
				log.Printf("Caching ip of node '%s' => %s", nodeName, ip)
				cachedExternalIPs[nodeName] = ip
				break
			}
		}
	}

	return ip
}

func addPodPortAnnotation(client kubernetes.Interface, pod *v1.Pod, requestedPort int32, dynamicPort int32) error {
	// This is kinda hacky, since we need to ensure that .metadata.annotations is available
	serializedJson := []byte(`{
	"kind": "Pod",
	"apiVersion": "v1",
	"metadata": {
		"annotations": {
			"` + annotationPrefix + `/` + strconv.Itoa(int(requestedPort)) + `": "` + strconv.Itoa(int(dynamicPort)) + `"
		}
	}
}`)

	_, err := client.CoreV1().Pods(pod.Namespace).Patch(
		context.Background(),
		pod.Name,
		types.MergePatchType,
		serializedJson,
		metav1.PatchOptions{},
	)
	if err != nil {
		logErr.Printf("[%s] Adding annotation %d=>%d failed %s", pod.Name, requestedPort, dynamicPort, err)
	}

	return err
}

func deleteService(client kubernetes.Interface, namespace string, serviceName string) error {
	err := client.CoreV1().Services(namespace).Delete(context.Background(), serviceName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func deleteEndpoint(client kubernetes.Interface, namespace string, endpointName string) error {
	err := client.CoreV1().Endpoints(namespace).Delete(context.Background(), endpointName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func deletePodServices(client kubernetes.Interface, pod *v1.Pod) error {
	requestedPorts, err := splitHostportStrings(pod.Labels[labelKey])
	if err != nil {
		return err
	}

	for _, requestedPort := range requestedPorts {
		log.Printf("[%s] Deleting service for port %d.", pod.Name, requestedPort)
		err := deleteService(client, pod.Namespace, podPortToServiceName(pod, requestedPort))
		if err != nil {
			return err
		}

		log.Printf("[%s] Deleting endpoint for port %d.", pod.Name, requestedPort)
		err = deleteEndpoint(client, pod.Namespace, podPortToServiceName(pod, requestedPort))
		if err != nil {
			return err
		}
	}

	return nil
}

// Pods in a terminal phase never run again, but are not deleted automatically when owned by a ReplicaSet
// (e.g. pods rejected with UnexpectedAdmissionError after a kubelet restart), so their ports must be released early
func isPodTerminated(pod *v1.Pod) bool {
	return pod.Status.Phase == v1.PodFailed || pod.Status.Phase == v1.PodSucceeded
}

// Whether the event releases the pod's services (and therefore its node ports)
func isReleaseEvent(eventType watch.EventType, pod *v1.Pod) bool {
	return eventType == watch.Deleted || isPodTerminated(pod)
}

func handlePodEvent(client kubernetes.Interface, eventType watch.EventType, pod *v1.Pod, handledPods map[string]string, cachedExternalIPs map[string]string) error {
	namespacedPodName := pod.Namespace + "/" + pod.Name // Prevent multiple attempts of creating a service
	if isReleaseEvent(eventType, pod) {
		if eventType != watch.Deleted {
			log.Printf("[%s] Releasing services because the pod is %s.", pod.Name, pod.Status.Phase)
		}
		delete(handledPods, namespacedPodName)
		err := deletePodServices(client, pod)
		if err != nil {
			return err
		}
	} else {
		if pod.Status.PodIP == "" {
			log.Printf("[%s] Ignoring pod because it does not have an ip.", pod.Name)
			return nil
		}

		// Handle the pod again when its IP changed, otherwise the endpoints keep pointing to the old IP
		if handledPods[namespacedPodName] == pod.Status.PodIP {
			log.Printf("[%s] Ignoring pod because it was already handled.", pod.Name)
			return nil
		}

		if pod.Status.Phase != v1.PodRunning {
			log.Printf("[%s] Ignoring pod because it is not running.", pod.Name)
			return nil
		}

		requestedPorts, err := splitHostportStrings(pod.Labels[labelKey])
		if err != nil {
			return err
		}

		for _, requestedPort := range requestedPorts {
			err := reconcileService(client, pod, requestedPort, cachedExternalIPs)
			if err != nil {
				return err
			}
		}

		handledPods[namespacedPodName] = pod.Status.PodIP
	}

	return nil
}

// Retries pods whose services could not be created; a pod may not get another event for a long time
// (e.g. it waits for a pool port that is freed when another pod is deleted)
func retryFailedPods(client kubernetes.Interface, failedPods map[string]*v1.Pod, handledPods map[string]string, cachedExternalIPs map[string]string) {
	for key, old := range failedPods {
		// List instead of Get: the ClusterRole only grants list/watch/patch on pods
		pods, err := client.CoreV1().Pods(old.Namespace).List(context.Background(), metav1.ListOptions{
			FieldSelector: "metadata.name=" + old.Name,
		})
		if err != nil {
			logErr.Printf("[%s] Failed to get pod for retry %s", old.Name, err)
			continue
		}
		if len(pods.Items) == 0 {
			delete(failedPods, key)
			continue
		}
		pod := &pods.Items[0]
		if err := handlePodEvent(client, watch.Modified, pod, handledPods, cachedExternalIPs); err != nil {
			logErr.Printf("[%s] Retry failed %s", pod.Name, err)
			continue
		}
		delete(failedPods, key)
	}
}

func podManagerRoutine(client kubernetes.Interface, namespace string) {
	cachedExternalIPs := make(map[string]string)
	handledPods := make(map[string]string) // namespace/name => pod IP the endpoints point to
	failedPods := make(map[string]*v1.Pod)
	retryTicker := time.NewTicker(retryInterval)

	timeout := int64(60 * 60 * 24) // 24 hours
	log.Print("Watching pods")
	for {
		watcher, err := client.CoreV1().Pods(namespace).Watch(context.Background(), metav1.ListOptions{
			LabelSelector:  labelKey,
			TimeoutSeconds: &timeout,
		})
		if err != nil {
			logErr.Panicf("Error while create watch for pods %s", err)
		}
		eventChannel := watcher.ResultChan()
	events:
		for {
			select {
			case event, open := <-eventChannel:
				if !open {
					break events
				}
				pod, ok := event.Object.(*v1.Pod)
				if !ok {
					logErr.Panic("Unexpected watch object")
				}
				key := pod.Namespace + "/" + pod.Name
				err := handlePodEvent(client, event.Type, pod, handledPods, cachedExternalIPs)
				if err != nil {
					logErr.Printf("[%s] Failed to handle event %s", pod.Name, err)
				}
				if err != nil && event.Type != watch.Deleted {
					failedPods[key] = pod
				} else {
					delete(failedPods, key)
				}
				// A deleted or terminated pod frees its node ports, give waiting pods a chance right away
				if isReleaseEvent(event.Type, pod) && err == nil {
					retryFailedPods(client, failedPods, handledPods, cachedExternalIPs)
				}
			case <-retryTicker.C:
				retryFailedPods(client, failedPods, handledPods, cachedExternalIPs)
			}
		}
		log.Print("Restart loop")
	}
}

func deleteStaleResources(client kubernetes.Interface, namespace string) error {
	pods, err := client.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: labelKey,
	})
	if err != nil {
		return err
	}

	services, err := client.CoreV1().Services(namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: managedByLabelKey + "=" + managedByLabelValue,
	})
	if err != nil {
		return err
	}

	endpoints, err := client.CoreV1().Endpoints(namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: managedByLabelKey + "=" + managedByLabelValue,
	})
	if err != nil {
		return err
	}

	knownPods := make(map[string]bool, len(pods.Items))
	for _, pod := range pods.Items {
		if isPodTerminated(&pod) {
			continue
		}
		knownPods[pod.Namespace+"/"+pod.Name] = true
	}

	for _, service := range services.Items {
		forPod := service.Labels[forPodLabelKey]
		if !knownPods[service.Namespace+"/"+forPod] {
			log.Printf("Delete stale service '%s'", service.Name)
			localErr := deleteService(client, service.Namespace, service.Name)
			if localErr != nil {
				logErr.Printf("Failed to delete service %s", localErr)
			}
		}
	}

	for _, endpoint := range endpoints.Items {
		forPod := endpoint.Labels[forPodLabelKey]
		if !knownPods[endpoint.Namespace+"/"+forPod] {
			log.Printf("Delete stale endpoint '%s'", endpoint.Name)
			localErr := deleteEndpoint(client, endpoint.Namespace, endpoint.Name)
			if localErr != nil {
				logErr.Printf("Failed to delete endpoint %s", localErr)
			}
		}
	}

	return nil
}

func serviceManagerRoutine(client kubernetes.Interface, namespace string) {
	err := deleteStaleResources(client, namespace)
	if err != nil {
		logErr.Panicf("Error while deleting stale resources %s", err)
	}
}

// ----------------- Start stuff -----------------

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	return os.Getenv("USERPROFILE") // Windows
}

func getBestConfig() (*rest.Config, error) {
	var config *rest.Config
	var err error

	config, err = rest.InClusterConfig()
	if err == nil {
		return config, nil
	}
	if err != rest.ErrNotInCluster {
		return nil, err
	}

	// We have to fall back to the local kube config if we are not in a cluster
	var kubeconfig *string
	if home := homeDir(); home != "" {
		kubeconfig = flag.String("kubeconfig", filepath.Join(home, ".kube", "config"), "(optional) absolute path to the kubeconfig file")
	} else {
		kubeconfig = flag.String("kubeconfig", "", "absolute path to the kubeconfig file")
	}
	namespace := *flag.String("namespace", "", "The namespace that this should apply to (can also be set via KUBERNETES_NAMESPACE environment variable)")
	if namespace == "" {
		namespace = os.Getenv("KUBERNETES_NAMESPACE")
	}
	os.Setenv("KUBERNETES_NAMESPACE", namespace)
	flag.Parse()

	config, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		return nil, err
	}
	return config, nil
}

func createClientset() (*kubernetes.Clientset, error) {
	config, err := getBestConfig()
	if err != nil {
		return nil, err
	}

	return kubernetes.NewForConfig(config)
}

func main() {
	log.Print("Starting...")

	client, err := createClientset()
	if err != nil {
		panic(err.Error())
	}
	namespace := os.Getenv("KUBERNETES_NAMESPACE")

	serviceManagerRoutine(client, namespace)
	podManagerRoutine(client, namespace)
}
