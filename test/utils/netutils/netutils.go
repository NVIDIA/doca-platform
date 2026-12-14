/*
Copyright 2025 NVIDIA

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package netutils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// throughputThreshold is the minimum throughput required for the test to pass.
	throughputThreshold = 8e9
)

// TestPodConfig represents the configuration for a test pod
type TestPodConfig struct {
	Name          string
	Namespace     string
	NADName       string
	InterfaceName string
	IP            string
	DST           string
	GW            string
	NodeName      string
	VFIndex       int
	CIDR          string
	Labels        map[string]string
	CommandArgs   []string
}

// IperfResult is used to parse the traffic test result of an iperf3 command
type IperfResult struct {
	Start struct {
		Connected []struct {
			LocalHost  string `json:"local_host"`
			RemoteHost string `json:"remote_host"`
		} `json:"connected"`
		TCPMSSDefault int64 `json:"tcp_mss_default"`
	} `json:"start"`
	Intervals []struct {
		Sum struct {
			BitsPerSecond float64 `json:"bits_per_second"`
		} `json:"sum"`
	} `json:"intervals"`
	End struct {
		SumSent struct {
			BitsPerSecond float64 `json:"bits_per_second"`
			Bytes         int64   `json:"bytes"`
		} `json:"sum_sent"`
	} `json:"end"`
}

// IBWriteBWResult is used to parse the traffic test result of an ib_write_bw command
// Example output:
/*
{
  "test_info": {
    "test": "RDMA_Write_BW_Test",
    "Dual_port": "OFF",
    "Device": "mlx5_11",
    "Number_of_qps": 1,
    "Transport_type": "IB",
    "Connection_type": "RC",
    "Using_SRQ": "OFF",
    "PCIe_relax_order": "ON",
    "ibv_wr_API": "ON",
    "TX_depth": 128,
    "CQ_Moderation": 1,
    "Mtu": 1024,
    "Link_type": "Ethernet",
    "GID_index": 1,
    "Max_inline_data": 0,
    "rdma_cm_QPs": "OFF",
    "Use_ROCm_memory": "OFF",
    "Data_ex_method": "Ethernet"
  },
  "results": {
    "MsgSize": 65536,
    "n_iterations": 5000,
    "BW_peak": 5293.52,
    "BW_average": 2229.27,
    "MsgRate": 0.035668
  }
}
*/
type IBWriteBWResult struct {
	TestInfo *struct {
		Device *string `json:"Device,omitempty"`
	} `json:"test_info,omitempty"`
	Results *struct {
		BWPeak    *float32 `json:"BW_peak,omitempty"`
		BWAverage *float32 `json:"BW_average,omitempty"`
	} `json:"results,omitempty"`
}

const (
	networkAnnotationKey = "k8s.v1.cni.cncf.io/networks"
	// NetshootImage is nicolaka/netshoot, used for tests that need tools netutils does not ship.
	NetshootImage = "mirror.gcr.io/nicolaka/netshoot:v0.13"
	// Defines the timeout for the EXEC command to complete
	DefaultExecTimeout = 2 * time.Minute

	// pingAttemptTimeout bounds a single ping exec attempt. It must stay well below pingRetryTimeout so a
	// hung attempt (e.g. exec-ing through a port-forward tunnel that is being torn down and rebuilt) fails
	// fast enough to leave room for further attempts within the outer retry window, instead of consuming
	// the whole budget on one stuck call.
	pingAttemptTimeout = 10 * time.Second

	// pingRetryTimeout bounds the outer ping retry loop. It must comfortably exceed the time the background
	// tunnel health-check goroutine can take to detect a broken tunnel and rebuild the client (up to the 3
	// minute budget used by getDPUClusterClient in test/e2e/system_setup.go), so a transient port-forward
	// failure has a chance to recover and retry with the refreshed client before the assertion gives up.
	pingRetryTimeout = 4 * time.Minute

	pingTotalHeaderSize = 20 + 8 // IP Header + ICMP Header
)

var (
	ErrCreateExecutor = errors.New("failed to create executor")
	ErrExecFailed     = errors.New("exec failed")
)

// ErrorParserFunc defines a function type for parsing command output errors.
type ErrorParserFunc func(stdout, stderr string) string

// DefaultErrorParser is the default error parsing function that truncates output.
func DefaultErrorParser(stdout, stderr string) string {
	errorOutput := ""
	if stderr != "" {
		errorOutput += fmt.Sprintf("Stderr: %s\n", stderr)
	}

	if stdout != "" {
		// Truncate output to 200 characters to avoid overwhelming the log
		output := stdout
		if len(stdout) > 200 {
			output = stdout[:200] + "..."
		}
		errorOutput += fmt.Sprintf("Output: %s\n", output)
	}
	return errorOutput
}

// StderrOnlyErrorParser formats stderr without exposing stdout.
func StderrOnlyErrorParser(_ string, stderr string) string {
	return DefaultErrorParser("", stderr)
}

// IperfErrorParser is an error parsing function that extracts errors from Iperf3 JSON output.
func IperfErrorParser(stdout, stderr string) string {
	errorOutput := ""
	if stderr != "" {
		errorOutput += fmt.Sprintf("Stderr: %s\n", stderr)
	}

	if stdout != "" {
		// Try to extract error from iperf3 JSON output
		var jsonData map[string]interface{}
		err := json.Unmarshal([]byte(stdout), &jsonData)
		if err == nil {
			errorMsg, exists := jsonData["error"]
			if exists {
				errorStr, ok := errorMsg.(string)
				if ok {
					errorOutput += fmt.Sprintf("Error: %s\n", errorStr)
				}
			}
		}
	}

	return errorOutput
}

// MTUErrorParserGenerator creates an error parser that extracts MTU error messages from the output.
// The returned parser returns the MTU error message if it exists in the output, otherwise an empty string.
func MTUErrorParserGenerator(expectedMTU int) ErrorParserFunc {
	expectedMTUStr := fmt.Sprintf("mtu=%d", expectedMTU)
	return func(stdout, stderr string) string {
		// Check if the MTU error exists in the output (stdout or stderr)
		// Return the error output containing the MTU if found
		if strings.Contains(stderr, expectedMTUStr) {
			return stderr
		}
		if strings.Contains(stdout, expectedMTUStr) {
			return stdout
		}
		// MTU error not found - return empty string
		return ""
	}
}

// PodOptions supplies image and source pull-secret settings.
type PodOptions struct {
	Image            string
	PullSecret       client.ObjectKey
	PullSecretLabels map[string]string
}

// CreateAndWaitForPods creates traffic pods and waits for all of them
// to be ready using the caller's timeout.
func CreateAndWaitForPods(ctx context.Context, c client.Client, configs []*TestPodConfig, options PodOptions, timeout time.Duration) {
	CreatePods(ctx, c, configs, options)
	WaitForPodsReady(ctx, c, configs, timeout)
}

// CreatePods copies image pull secrets and creates traffic pods.
func CreatePods(ctx context.Context, c client.Client, configs []*TestPodConfig, options PodOptions) {
	Expect(options.Image).NotTo(BeEmpty(), "netutils image must be set")
	copyPullSecretToNamespaces(ctx, c, configs, options)

	for _, config := range configs {
		pod := NewPod(*config, options.Image).
			WithImagePullSecret(options.PullSecret.Name).
			Build()
		CreateHostPod(ctx, c, pod)
	}
}

// copyPullSecretToNamespaces copies the required secret once per pod namespace,
// preserving source labels and adding the supplied labels.
func copyPullSecretToNamespaces(ctx context.Context, c client.Client, configs []*TestPodConfig, options PodOptions) {
	sourceSecret := &corev1.Secret{}
	Expect(c.Get(ctx, options.PullSecret, sourceSecret)).To(Succeed(),
		"required image pull secret %s must exist before creating netutils pods", options.PullSecret)

	copiedNamespaces := map[string]struct{}{}
	for _, config := range configs {
		if _, copied := copiedNamespaces[config.Namespace]; copied {
			continue
		}
		labels := map[string]string{}
		maps.Copy(labels, sourceSecret.Labels)
		maps.Copy(labels, options.PullSecretLabels)
		secret := sourceSecret.DeepCopy()
		secret.ObjectMeta = metav1.ObjectMeta{
			Name:      options.PullSecret.Name,
			Namespace: config.Namespace,
			Labels:    labels,
		}
		Expect(client.IgnoreAlreadyExists(c.Create(ctx, secret))).To(Succeed(),
			"copying image pull secret to namespace %s", config.Namespace)
		copiedNamespaces[config.Namespace] = struct{}{}
	}
}

// WaitForPodsReady waits for multiple pods to be running
func WaitForPodsReady(ctx context.Context, client client.Client, configs []*TestPodConfig, timeout time.Duration) {
	Eventually(func(g Gomega) {
		for _, podConfig := range configs {
			g.Expect(isPodRunning(ctx, g, client, podConfig.Namespace, podConfig.Name)).To(BeTrue())
		}
	}, timeout).Should(Succeed())
}

func CreateNadsFromConfig(ctx context.Context, client client.Client, configs []*TestPodConfig) {
	for _, podConfig := range configs {
		addIPCIDR := func(ip string) string {
			return fmt.Sprintf("%s/%s", ip, podConfig.CIDR)
		}

		podConfig.NADName = createNetworkAttachmentDefinition(ctx, client, podConfig.Namespace, podConfig.Name,
			podConfig.VFIndex, addIPCIDR(podConfig.IP), addIPCIDR(podConfig.DST), podConfig.GW)
	}
}

// TrafficTestResult holds the parsed iperf3 results for both directions of a bidirectional run:
// Forward is podName1 -> podName2, Reverse is podName2 -> podName1.
type TrafficTestResult struct {
	Forward IperfResult
	Reverse IperfResult
}

// RunTrafficTest runs a bidirectional iperf3 throughput test and asserts the threshold in both
// directions. Use RunTrafficTestWithResult if you also need the parsed iperf results.
func RunTrafficTest(restClient **rest.RESTClient, restConfig **rest.Config, hostNamespace string, podName1, podName2, pod2IP string) {
	RunTrafficTestWithResult(restClient, restConfig, hostNamespace, podName1, podName2, pod2IP)
}

// RunTrafficTestWithResult runs a bidirectional iperf3 throughput test, asserts the threshold in both
// directions and returns the parsed results for both directions.
func RunTrafficTestWithResult(restClient **rest.RESTClient, restConfig **rest.Config, hostNamespace string, podName1, podName2, pod2IP string) TrafficTestResult {
	startIperf3Server(restClient, restConfig, hostNamespace, podName2)
	defer stopIperf3Server(restClient, restConfig, hostNamespace, podName2)

	forwardResult := ParseIperfResult(runIperf3Client(restClient, restConfig, hostNamespace, podName1, pod2IP))
	AnalyzeIperfResults(forwardResult, false)
	reverseResult := ParseIperfResult(runIperf3ClientReverse(restClient, restConfig, hostNamespace, podName1, pod2IP))
	AnalyzeIperfResults(reverseResult, true)

	return TrafficTestResult{Forward: forwardResult, Reverse: reverseResult}
}

func RunRDMATrafficTest(restClient **rest.RESTClient, restConfig **rest.Config, hostNamespace string, podName1, podName2, pod2IP string) {
	startRDMAServer(restClient, restConfig, hostNamespace, podName2)
	defer stopRDMAServer(restClient, restConfig, hostNamespace, podName2)

	output := runRDMAClient(restClient, restConfig, hostNamespace, podName1, pod2IP)
	AnalyzeIBWriteBWResult(output, 0)
}

func createNetworkAttachmentDefinition(ctx context.Context, testClient client.Client, namespace string, podName string, vfIndex int, ipAddress string, dst string, gw string) string {
	nadName := fmt.Sprintf("nad-%s", podName)
	name := fmt.Sprintf("hostpf0vf%d", vfIndex)
	hostDevice := fmt.Sprintf("enp8s0f0v%d", vfIndex)
	optionalRoutes := ""
	if dst != "" && gw != "" {
		optionalRoutes = fmt.Sprintf(`,"routes": [{"dst": "%s","gw": "%s"}]`, dst, gw)
	}

	nad := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "k8s.cni.cncf.io/v1",
			"kind":       "NetworkAttachmentDefinition",
			"metadata": map[string]interface{}{
				"name":      nadName,
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"config": fmt.Sprintf(`{
					"cniVersion": "0.3.1",
					"name": "%s",
					"type": "host-device",
					"device": "%s",
					"ipam": {
						"type": "static",
						"addresses": [
							{
								"address": "%s"
							}
						]%s
					}
				}`, name, hostDevice, ipAddress, optionalRoutes),
			},
		},
	}

	Expect(testClient.Create(ctx, nad)).To(Succeed())
	return nadName
}

// PodBuilder builds netutils pods. Construct with NewHostPod
// (or NewPod), chain With* calls, then Build.
type PodBuilder struct {
	pod *corev1.Pod
}

// NewPod starts a builder for a pod-networked netutils pod with
// NET_ADMIN capability. It does not run privileged.
func NewPod(config TestPodConfig, image string) *PodBuilder {
	Expect(image).NotTo(BeEmpty(), "netutils image must be set")

	commands := append([]string{}, config.CommandArgs...)
	// Add tail -F /dev/null to block the pod from terminating.
	commands = append(commands, "tail -F /dev/null")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.Name,
			Namespace: config.Namespace,
			Labels:    config.Labels,
		},
		Spec: corev1.PodSpec{
			NodeName: config.NodeName,
			Containers: []corev1.Container{{
				Name:    "netutils",
				Image:   image,
				Command: []string{"/bin/sh", "-c"},
				Args:    []string{strings.Join(commands, "\n")},
				SecurityContext: &corev1.SecurityContext{
					Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}},
				},
			}},
		},
	}
	if config.NADName != "" {
		pod.Annotations = map[string]string{networkAnnotationKey: config.NADName}
	}
	return &PodBuilder{pod: pod}
}

// NewHostPod starts a builder for a netutils pod named name in
// namespace, scheduled on nodeName, running image (full "repository:tag" ref).
func NewHostPod(name, namespace, nodeName, image string) *PodBuilder {
	return &PodBuilder{
		pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: corev1.PodSpec{
				NodeName:      nodeName,
				HostNetwork:   true,
				DNSPolicy:     corev1.DNSClusterFirstWithHostNet,
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:    "netutils",
					Image:   image,
					Command: []string{"/bin/sh", "-c", "sleep infinity"},
					SecurityContext: &corev1.SecurityContext{
						Privileged: ptr.To(true),
					},
				}},
			},
		},
	}
}

// WithLabels sets the pod's labels.
func (b *PodBuilder) WithLabels(labels map[string]string) *PodBuilder {
	b.pod.Labels = labels
	return b
}

// WithImagePullSecret sets the pull secret used to fetch the netutils image.
func (b *PodBuilder) WithImagePullSecret(secret string) *PodBuilder {
	b.pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: secret}}
	return b
}

// WithHostPathMount adds a HostPath volume named name (path hostPath on the
// host) and mounts it at mountPath in the netutils container. hostPathType
// may be nil to leave the HostPath type unset.
func (b *PodBuilder) WithHostPathMount(name, hostPath, mountPath string, readOnly bool, hostPathType *corev1.HostPathType) *PodBuilder {
	b.pod.Spec.Volumes = append(b.pod.Spec.Volumes, corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: hostPathType},
		},
	})
	b.pod.Spec.Containers[0].VolumeMounts = append(b.pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: name, MountPath: mountPath, ReadOnly: readOnly,
	})
	return b
}

// WithSysMount is a convenience for the common read-only "/sys" mount.
func (b *PodBuilder) WithSysMount() *PodBuilder {
	return b.WithHostPathMount("sys", "/sys", "/sys", true, nil)
}

// WithLifecycle sets the netutils container's lifecycle hooks (e.g. PreStop).
func (b *PodBuilder) WithLifecycle(lifecycle *corev1.Lifecycle) *PodBuilder {
	b.pod.Spec.Containers[0].Lifecycle = lifecycle
	return b
}

// WithTerminationGracePeriod sets the pod's termination grace period.
func (b *PodBuilder) WithTerminationGracePeriod(seconds int64) *PodBuilder {
	b.pod.Spec.TerminationGracePeriodSeconds = ptr.To(seconds)
	return b
}

// Build returns the constructed pod.
func (b *PodBuilder) Build() *corev1.Pod {
	return b.pod
}

// CreateHostPod creates pod and returns it without waiting for readiness.
func CreateHostPod(ctx context.Context, testClient client.Client, pod *corev1.Pod) *corev1.Pod {
	Expect(client.IgnoreAlreadyExists(testClient.Create(ctx, pod))).To(Succeed(), "creating pod %s/%s", pod.Namespace, pod.Name)
	return pod
}

// WaitForPodReady waits for pod to become Running and Ready, failing
// fast if it goes Failed. Failure messages include pod.Spec.NodeName, if set,
// so per-node loops (e.g. one pod per DPU cluster node) point at the right node.
func WaitForPodReady(ctx context.Context, testClient client.Client, pod *corev1.Pod, timeout time.Duration) {
	podDesc := fmt.Sprintf("pod %s/%s", pod.Namespace, pod.Name)
	if pod.Spec.NodeName != "" {
		podDesc += fmt.Sprintf(" on node %s", pod.Spec.NodeName)
	}

	Eventually(func(g Gomega) {
		g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		g.Expect(pod.Status.Phase).NotTo(Equal(corev1.PodFailed), "%s is in Failed phase", podDesc)
		g.Expect(IsPodRunningAndReady(pod)).To(BeTrue(), "%s not ready", podDesc)
	}).WithTimeout(timeout).WithPolling(1 * time.Second).Should(Succeed())
}

// CreateAndWaitForHostPod creates pod and waits for it to be ready.
func CreateAndWaitForHostPod(ctx context.Context, testClient client.Client, pod *corev1.Pod, timeout time.Duration) *corev1.Pod {
	pod = CreateHostPod(ctx, testClient, pod)
	WaitForPodReady(ctx, testClient, pod, timeout)
	return pod
}

// DeletePodBestEffort deletes pod without ever failing the spec. Use it from
// DeferCleanup for test pods on a DPU cluster.
//
// A DPU cluster is reached through a port forward that may already be closing by
// the time cleanup runs, and a torn down tunnel must not fail a spec whose
// assertions have all passed. A Pod left behind is idle and goes away with the
// cluster it sits on, so the error is only logged.
func DeletePodBestEffort(ctx context.Context, testClient client.Client, pod *corev1.Pod) {
	By(fmt.Sprintf("Deleting pod %s/%s", pod.Namespace, pod.Name))
	if err := client.IgnoreNotFound(testClient.Delete(ctx, pod)); err != nil {
		GinkgoWriter.Printf("failed to delete pod %s/%s, leaving it behind: %v\n", pod.Namespace, pod.Name, err)
	}
}

// IsPodRunningAndReady returns true if the pod is Running and has PodReady condition true.
func IsPodRunningAndReady(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// GetReadyPodsMatchingLabels waits for expected pods matching the given labels to be running and ready.
func GetReadyPodsMatchingLabels(ctx context.Context, c client.Client, namespace string, matchingLabels map[string]string, expected int) []*corev1.Pod {
	var matched []*corev1.Pod
	Eventually(func(g Gomega) {
		pods := &corev1.PodList{}
		g.Expect(c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels(matchingLabels))).To(Succeed())
		matched = nil
		for i := range pods.Items {
			p := &pods.Items[i]
			if IsPodRunningAndReady(p) {
				matched = append(matched, p)
			}
		}
		g.Expect(matched).To(HaveLen(expected), "expected %d ready pods matching %v in %s, got %d of %d",
			expected, matchingLabels, namespace, len(matched), len(pods.Items))
	}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
	return matched
}

// GetPodOnNode returns the first pod in the list scheduled on the given node name, or nil if none match.
func GetPodOnNode(pods []*corev1.Pod, nodeName string) *corev1.Pod {
	for _, p := range pods {
		if p.Spec.NodeName == nodeName {
			return p
		}
	}
	return nil
}

func isPodRunning(ctx context.Context, g Gomega, testClient client.Client, namespace, podName string) bool {
	pod := &corev1.Pod{}
	g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: podName}, pod)).To(Succeed())
	return IsPodRunningAndReady(pod)
}

func GetPodIP(ctx context.Context, testClient client.Client, namespace, podName string) string {
	pod := &corev1.Pod{}
	Expect(testClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: podName}, pod)).To(Succeed())
	return pod.Status.PodIP
}

func startIperf3Server(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string) {
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"iperf3", "-s", "-D"}, 30*time.Second, WithExecTimeout(5*time.Second))
}

func stopIperf3Server(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string) {
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"pkill", "iperf3"}, 30*time.Second, WithExecTimeout(5*time.Second))
}

func startRDMAServer(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string) {
	// This complex command is needed so that we can run ib_write_bw in background. ib_write_bw doesn't have a flag to
	// keep the process running after the first client has finished the test.
	// The timeout here needs to be higher than 30 because in case the client used is tunneled, and is broken, it has an
	// internal timeout of 30s to re-create itself.
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"bash", "-c", "nohup bash -c 'while true; do ib_write_bw; done' >/dev/null 2>&1 < /dev/null & exit"}, 120*time.Second, WithExecTimeout(5*time.Second))
}

func stopRDMAServer(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string) {
	// The timeout here needs to be higher than 30 because in case the client used is tunneled, and is broken, it has an
	// internal timeout of 30s to re-create itself.
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"pkill", "bash"}, 120*time.Second, WithExecTimeout(5*time.Second))
	// The timeout here needs to be higher than 30 because in case the client used is tunneled, and is broken, it has an
	// internal timeout of 30s to re-create itself.
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"pkill", "ib_write_bw"}, 120*time.Second, WithExecTimeout(5*time.Second))
}

func runRDMAClient(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string, serverIP string) string {
	fileName := fmt.Sprintf("ib_write_bw-result-%s", utilrand.String(6))
	// The timeout here needs to be higher than 30 because in case the client used is tunneled, and is broken, it has an
	// internal timeout of 30s to re-create itself.
	execCommandEventually(restClient, restConfig, namespace, podName, []string{"ib_write_bw", serverIP, "--report_gbit", "--out_json", fmt.Sprintf("--out_json_file=%s", fileName)}, 120*time.Second, WithExecTimeout(5*time.Second))
	output := execCommandEventually(restClient, restConfig, namespace, podName, []string{"cat", fileName}, 120*time.Second, WithExecTimeout(5*time.Second))
	return output
}

func runIperf3Client(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string, iperf3ServerIP string) string {
	return execCommandEventually(restClient, restConfig, namespace, podName, []string{"iperf3", "-c", iperf3ServerIP, "-J"}, 500*time.Second, WithErrorParser(IperfErrorParser))
}

func runIperf3ClientReverse(restClient **rest.RESTClient, restConfig **rest.Config, namespace string, podName string, iperf3ServerIP string) string {
	return execCommandEventually(restClient, restConfig, namespace, podName, []string{"iperf3", "-c", iperf3ServerIP, "-R", "-J"}, 500*time.Second, WithErrorParser(IperfErrorParser))
}

// ParseIperfResult unmarshals iperf3 --json output into an IperfResult and validates that connection
// information is present.
func ParseIperfResult(output string) IperfResult {
	var result IperfResult
	err := json.Unmarshal([]byte(output), &result)
	Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("failed to parse iperf3 output: %v", err))

	Expect(result.Start.Connected).ShouldNot(BeEmpty(), "no connection information found. output: %s", output)
	return result
}

// AnalyzeIperfResults logs the transfer and asserts the throughput threshold for a parsed iperf3 result.
func AnalyzeIperfResults(result IperfResult, reverse bool) {
	Expect(result.Start.Connected).ShouldNot(BeEmpty(), "no connection information found: %+v", result.Start)
	localIP := result.Start.Connected[0].LocalHost
	remoteIP := result.Start.Connected[0].RemoteHost

	if reverse {
		fmt.Printf("Reverse traffic sent from %s to %s\n", remoteIP, localIP)
	} else {
		fmt.Printf("Traffic sent from %s to %s\n", localIP, remoteIP)
	}

	bitrate := result.End.SumSent.BitsPerSecond
	intervalCount := len(result.Intervals)
	fmt.Printf("Bitrate: %.2f Gbit/sec over %d intervals\n", bitrate/1e9, intervalCount)
	Expect(bitrate).Should(BeNumerically(">=", throughputThreshold), "bitrate is below %d Gbit/sec", throughputThreshold/1e9)
}

// AnalyzeIBWriteBWResult parses ib_write_bw --out_json output and asserts BWAverage > minAvg.
// Values are assumed Gbit/sec, callers must run ib_write_bw with --report_gbit. BWPeak is logged
// only (perftest zeroes it on -D runs once iters > 20000), the average assertion is the gate.
func AnalyzeIBWriteBWResult(output string, minAvg float32) {
	var result IBWriteBWResult
	err := json.Unmarshal([]byte(output), &result)
	Expect(err).NotTo(HaveOccurred(), "failed to parse ib_write_bw output: %v\nraw output:\n%s", err, output)

	Expect(result.Results).ToNot(BeNil(), "no results found. output: %s", output)
	Expect(result.Results.BWAverage).ToNot(BeNil(), "no BW average reported. output: %s", output)

	fmtBW := func(bw *float32) string {
		if bw == nil {
			return "N/A"
		}
		return fmt.Sprintf("%.2f Gbit/sec", *bw)
	}
	avg := *result.Results.BWAverage
	By(fmt.Sprintf("ib_write_bw result: BW average %s, BW peak %s, expected threshold %.2f Gbit/sec",
		fmtBW(result.Results.BWAverage), fmtBW(result.Results.BWPeak), minAvg))

	Expect(avg).Should(BeNumerically(">", minAvg),
		"ib_write_bw average %.2f Gbit/sec is not above threshold %.2f Gbit/sec", avg, minAvg)
}

// execCommandEventually executes a command on a pod repeatedly until it succeeds or the timeout is reached.
// opts tune each individual attempt, see WithExecTimeout and WithErrorParser in particular.
func execCommandEventually(restClient **rest.RESTClient, config **rest.Config, namespace string, podName string, command []string, timeout time.Duration, opts ...ExecOption) string {
	o := newExecOptions(opts...)
	fmt.Printf("Executing command %v on pod '%s' in namespace '%s' (timeout: %v, exec timeout: %v)\n", command, podName, namespace, timeout, o.execTimeout)
	if o.execTimeout > timeout {
		// A single stuck attempt (e.g. a broken port-forward tunnel) can then block for longer than the
		// whole retry budget, leaving no room for a retry against a freshly recreated client.
		fmt.Printf("WARNING: execTimeout (%v) is greater than timeout (%v); a single attempt may consume the entire retry budget\n", o.execTimeout, timeout)
	}

	var output string
	var attemptCount int
	var err error

	Eventually(func(g Gomega) {
		attemptCount++
		// We pass the value of the pointer and not the pointer to the pointer to avoid race conditions with pointers
		// being updated while execution happens. Assuming this function is wrapped in an Eventually, in case of an
		// error, the next run should pass the up to date pointer and work as expected.
		output, err = executeCommandOnce(*restClient, *config, namespace, podName, command, opts...)
		if err != nil {
			fmt.Printf("Attempt %d failed, retrying in 5 seconds...\n", attemptCount)
		}
		g.Expect(err).NotTo(HaveOccurred(), "command %v execution failed: %v", command, output)
	}, timeout, 5*time.Second).Should(Succeed())

	return output
}

// execCommandFailConsistently executes a command on a pod repeatedly, expecting it to fail, until it
// unexpectly succeeds or the timeout is reached. opts tune each individual attempt.
func execCommandFailConsistently(restClient *rest.RESTClient, config *rest.Config, namespace string, podName string, command []string, expectFailure error, timeout time.Duration, opts ...ExecOption) {
	fmt.Printf("Executing command %v on pod '%s' in namespace '%s' (timeout: %v) - expecting failure\n", command, podName, namespace, timeout)

	Consistently(func(g Gomega) {
		_, err := executeCommandOnce(restClient, config, namespace, podName, command, opts...)
		g.Expect(err).To(HaveOccurred(), "command %v should consistently fail", command)
		g.Expect(errors.Is(err, expectFailure)).To(BeTrue(), "command %v should fail with %v, but failed with %v", command, expectFailure, err)
	}, timeout, 5*time.Second).Should(Succeed())
}

// ExecInPodOnce runs a command in a pod once and returns stdout and any error. Uses DefaultErrorParser for error output.
func ExecInPodOnce(restClient *rest.RESTClient, config *rest.Config, namespace, podName string, command []string) (string, error) {
	return executeCommandOnce(restClient, config, namespace, podName, command)
}

// ExecInPodOnceWithTimeout runs a command in a pod once, bounding the attempt to execTimeout.
// Prefer it over ExecInPodOnce when the caller retries.
func ExecInPodOnceWithTimeout(restClient *rest.RESTClient, config *rest.Config, namespace, podName string, command []string, execTimeout time.Duration) (string, error) {
	return executeCommandOnce(restClient, config, namespace, podName, command, WithExecTimeout(execTimeout))
}

// ExecInPodOnceWithErrorParser runs a command in a pod once and returns stdout and any error.
// It uses the provided error parser for error output.
func ExecInPodOnceWithErrorParser(restClient *rest.RESTClient, config *rest.Config, namespace, podName string, command []string, errorParser ErrorParserFunc) (string, error) {
	return executeCommandOnce(restClient, config, namespace, podName, command, WithErrorParser(errorParser))
}

// ExecInPodOnceWithStdin runs a command in a pod once with stdin and returns stdout and any error.
// Uses DefaultErrorParser for error output.
func ExecInPodOnceWithStdin(restClient *rest.RESTClient, config *rest.Config, namespace, podName string, command []string, stdin io.Reader) (string, error) {
	return executeCommandOnce(restClient, config, namespace, podName, command, WithStdin(stdin))
}

// ExecInContainerOnce executes a command in a specific container of a pod and returns the output and error.
// Use this instead of ExecInPodOnce when the pod has multiple containers.
func ExecInContainerOnce(restClient *rest.RESTClient, config *rest.Config, namespace, podName, containerName string, command []string) (string, error) {
	return executeCommandOnce(restClient, config, namespace, podName, command, WithContainer(containerName))
}

// execOptions holds the tunable knobs for a single executeCommandOnce call. Unset fields are filled in
// with defaults by newExecOptions before the exec runs.
type execOptions struct {
	containerName string
	stdin         io.Reader
	execTimeout   time.Duration
	errorParser   ErrorParserFunc
}

// ExecOption configures an executeCommandOnce call. See WithContainer, WithStdin, WithExecTimeout and
// WithErrorParser.
type ExecOption func(*execOptions)

// WithContainer targets a specific container in the pod. Defaults to the pod's only/first container.
func WithContainer(containerName string) ExecOption {
	return func(o *execOptions) { o.containerName = containerName }
}

// WithStdin attaches a stdin stream to the exec session. Defaults to no stdin.
func WithStdin(stdin io.Reader) ExecOption {
	return func(o *execOptions) { o.stdin = stdin }
}

// WithExecTimeout bounds how long a single attempt may block (e.g. waiting on a broken port-forward)
// before it is aborted. Defaults to DefaultExecTimeout.
func WithExecTimeout(execTimeout time.Duration) ExecOption {
	return func(o *execOptions) { o.execTimeout = execTimeout }
}

// WithErrorParser overrides how stdout/stderr are inspected to enrich the returned error. Defaults to
// DefaultErrorParser.
func WithErrorParser(errorParser ErrorParserFunc) ExecOption {
	return func(o *execOptions) { o.errorParser = errorParser }
}

// newExecOptions applies opts on top of the default execOptions.
func newExecOptions(opts ...ExecOption) execOptions {
	o := execOptions{
		execTimeout: DefaultExecTimeout,
		errorParser: DefaultErrorParser,
	}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// executeCommandOnce executes a command on a pod once and returns the output and error. Behavior is
// tuned via ExecOptions, see WithContainer, WithStdin, WithExecTimeout and WithErrorParser.
func executeCommandOnce(restClient *rest.RESTClient, config *rest.Config, namespace, podName string, command []string, opts ...ExecOption) (string, error) {
	o := newExecOptions(opts...)

	req := restClient.Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: o.containerName,
			Command:   command,
			Stdin:     o.stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(config, "POST", req.URL())
	if err != nil {
		fmt.Printf("failed to create executor: %v", err)
		return "", ErrCreateExecutor
	}

	var stdout, stderr bytes.Buffer

	ctx, cancel := context.WithTimeout(context.Background(), o.execTimeout)
	defer cancel()

	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  o.stdin,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	stdoutStr := stdout.String()
	stderrStr := stderr.String()

	if err != nil {
		parserOutput := o.errorParser(stdoutStr, stderrStr)
		if parserOutput != "" {
			// Parser found something (e.g., MTU error) - include it in the output
			fmt.Print(parserOutput)
			return fmt.Sprintf("%v (stderr: %s, stdout: %s)", err, stderrStr, stdoutStr), ErrExecFailed
		}
		// Parser didn't find anything (e.g., connection error) - return without parser output
		return fmt.Sprintf("%v (stderr: %s, stdout: %s)", err, stderrStr, stdoutStr), ErrExecFailed
	}

	return stdoutStr, nil
}

// AssertPingSuccess asserts that ping between pods succeeds
func AssertPingSuccess(restClient **rest.RESTClient, config **rest.Config, namespace, fromPod, toPodIP string) {
	execCommandEventually(restClient, config, namespace, fromPod, []string{"ping", "-c", "2", toPodIP}, pingRetryTimeout, WithExecTimeout(pingAttemptTimeout))
}

// AssertPingFailure asserts that ping between pods fails with ErrExecFailed error
func AssertPingFailure(restClient **rest.RESTClient, config **rest.Config, namespace, fromPod, toPodIP string) {
	execCommandFailConsistently(*restClient, *config, namespace, fromPod, []string{"ping", "-c", "2", toPodIP}, ErrExecFailed, 30*time.Second, WithExecTimeout(pingAttemptTimeout))
}

// AssertPingSuccessWithMTU asserts that ping between pods succeeds with the specified MTU
func AssertPingSuccessWithMTU(restClient **rest.RESTClient, config **rest.Config, namespace, fromPod, toPodIP string, mtu int) {
	mtu = calculatePacketSize(mtu)
	command := []string{"ping", "-M", "do", "-s", strconv.Itoa(mtu), "-c", "2", toPodIP}

	fmt.Printf("Executing command %v on pod '%s' in namespace '%s' with MTU %d\n", command, fromPod, namespace, mtu)

	// Use Eventually to handle transient client recreation during port forwarding
	Eventually(func(g Gomega) {
		// Dereference pointers to get current client/config (may be updated if port forward breaks)
		output, err := executeCommandOnce(*restClient, *config, namespace, fromPod, command, WithExecTimeout(pingAttemptTimeout))
		g.Expect(err).NotTo(HaveOccurred(), "ping command should succeed, output: %s", output)
	}, 1*time.Minute, 5*time.Second).Should(Succeed())
}

// AssertPingFailureWithMTU asserts that ping between pods fails with the specified MTU (MTU too large)
// and verifies that the MTU value in the error response matches the expected MTU
func AssertPingFailureWithMTU(restClient **rest.RESTClient, config **rest.Config, namespace, fromPod, toPodIP string, mtu, expectedNetworkMTU int) {
	mtu = calculatePacketSize(mtu)
	mtuErrorParser := MTUErrorParserGenerator(expectedNetworkMTU)
	expectedMTUStr := fmt.Sprintf("mtu=%d", expectedNetworkMTU)
	command := []string{"ping", "-M", "do", "-s", strconv.Itoa(mtu), "-c", "2", toPodIP}

	// Use Eventually to wait for the MTU error to appear, ignoring transient connection errors and client recreation
	// The parser returns non-empty string only when MTU error is found, empty string otherwise
	// This will naturally retry on connection errors until the pod is reachable, then verify MTU error
	Eventually(func(g Gomega) {
		// Dereference pointers to get current client/config (may be updated if port forward breaks)
		output, err := executeCommandOnce(*restClient, *config, namespace, fromPod, command,
			WithExecTimeout(pingAttemptTimeout), WithErrorParser(mtuErrorParser))
		// Only succeed if we got an error AND the output contains the expected MTU string
		// This handles both connection errors (will retry) and actual ping failures (will verify MTU)
		if err == nil {
			// Command succeeded but we expect it to fail - retry
			return
		}
		// Check if output contains the MTU error - if not, retry (might be connection error or wrong error)
		if !strings.Contains(output, expectedMTUStr) {
			// Not the error we're looking for - retry (could be connection error or transient issue)
			return
		}
		// We have the MTU error - verify it's the right type of error
		g.Expect(errors.Is(err, ErrExecFailed)).To(BeTrue(), "ping should fail with exec error")
		g.Expect(output).To(ContainSubstring(expectedMTUStr), "Expected ping failure to indicate MTU=%d in error message", expectedNetworkMTU)
	}, 5*time.Minute, 5*time.Second).Should(Succeed())
}

// PingBurst sends count ICMP echo requests (fast interval, short per-packet wait) from a pod to dstIP
// and returns the ping output and error.
func PingBurst(restClient *rest.RESTClient, config *rest.Config, namespace, podName, dstIP string, count int) (string, error) {
	return ExecInPodOnce(restClient, config, namespace, podName,
		[]string{"ping", "-c", strconv.Itoa(count), "-i", "0.2", "-W", "1", dstIP})
}

// calculatePacketSize gets the ping MTU for the given MTU
// Validation is needed because the ping command will fail if the MTU is less than the total header size (20 bytes for IP header + 8 bytes for ICMP header)
// Since there is a minimum packet size of the header size, we add 1 to the MTU to make it valid.
func calculatePacketSize(mtu int) int {
	if mtu < pingTotalHeaderSize {
		fmt.Printf("Warning: Requested MTU (%d) is smaller than the minimal header size (%d). Using minimum allowed size 1.\n", mtu, pingTotalHeaderSize)
		return 1
	}
	return mtu - pingTotalHeaderSize
}
