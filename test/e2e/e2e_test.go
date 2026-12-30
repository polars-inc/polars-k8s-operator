//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	nanookv1 "github.com/polars-inc/polars-k8s-operator/api/v1"
	"github.com/polars-inc/polars-k8s-operator/test/utils"
)

// namespace where the project is deployed in
const namespace = "polars-k8s-operator-system"

const clusterNamespace = "polars-k8s-operator-e2e-clusters"

// metricsServiceName is the name of the metrics service of the project
const metricsServiceName = "polars-k8s-operator-controller-manager-metrics-service"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating manager namespace")
		cmd := exec.Command("kubectl", "create", "ns", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the manager namespace to enforce the restricted security policy")
		cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("creating the namespace for PolarsNanookClusters")
		cmd = exec.Command("kubectl", "create", "ns", clusterNamespace)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create cluster namespace")

		By("installing the Helm chart")
		cmd = exec.Command("make", "helm-deploy", fmt.Sprintf("IMG=%s", managerImage), "HELM_NAMESPACE="+namespace)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install the Helm chart")
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespace.
	AfterAll(func() {
		By("cleaning up the curl pod for metrics")
		cmd := exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace)
		_, _ = utils.Run(cmd)

		By("uninstalling the Helm chart")
		cmd = exec.Command("make", "helm-uninstall", "HELM_NAMESPACE="+namespace)
		_, _ = utils.Run(cmd)

		By("uninstalling the CRDs the chart keeps")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)

		By("removing the PolarsNanookCluster namespace")
		cmd = exec.Command("kubectl", "delete", "ns", clusterNamespace)
		_, _ = utils.Run(cmd)

		By("removing manager namespace")
		cmd = exec.Command("kubectl", "delete", "ns", namespace)
		_, _ = utils.Run(cmd)
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			controllerLogs, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n %s", controllerLogs)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			for _, ns := range []string{namespace, clusterNamespace} {
				cmd = exec.Command("kubectl", "get", "events", "-n", ns, "--sort-by=.lastTimestamp")
				eventsOutput, err := utils.Run(cmd)
				if err == nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events in %s:\n%s", ns, eventsOutput)
				} else {
					_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events in %s: %s", ns, err)
				}
			}

			By("Fetching curl-metrics logs")
			cmd = exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
			metricsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Metrics logs:\n %s", metricsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get curl-metrics logs: %s", err)
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command("kubectl", "describe", "pod", controllerPodName, "-n", namespace)
			podDescription, err := utils.Run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Manager", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			Eventually(func(g Gomega) { controllerPodName = runningControllerPod(g) }).Should(Succeed())
		})

		It("should ensure the metrics endpoint is serving metrics", func() {
			By("validating that the metrics service is available")
			cmd := exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Metrics service should exist")

			By("ensuring the controller pod is ready")
			verifyControllerPodReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", controllerPodName, "-n", namespace,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"), "Controller pod not ready")
			}
			Eventually(verifyControllerPodReady, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying that the controller manager is serving the metrics server")
			verifyMetricsServerStarted := func(g Gomega) {
				cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("Serving metrics server"),
					"Metrics server not yet started")
			}
			Eventually(verifyMetricsServerStarted, 3*time.Minute, time.Second).Should(Succeed())

			// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness

			By("creating the curl-metrics pod to access the metrics endpoint")
			cmd = exec.Command("kubectl", "run", "curl-metrics", "--restart=Never",
				"--namespace", namespace,
				"--image=curlimages/curl:latest",
				"--overrides",
				fmt.Sprintf(`{
					"spec": {
						"containers": [{
							"name": "curl",
							"image": "curlimages/curl:latest",
							"command": ["/bin/sh", "-c"],
							"args": [
								"for i in $(seq 1 30); do curl -v http://%s.%s.svc.cluster.local:8080/metrics && exit 0 || sleep 2; done; exit 1"
							],
							"securityContext": {
								"readOnlyRootFilesystem": true,
								"allowPrivilegeEscalation": false,
								"capabilities": {
									"drop": ["ALL"]
								},
								"runAsNonRoot": true,
								"runAsUser": 1000,
								"seccompProfile": {
									"type": "RuntimeDefault"
								}
							}
						}]
					}
				}`, metricsServiceName, namespace))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create curl-metrics pod")

			By("waiting for the curl-metrics pod to complete.")
			verifyCurlUp := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "curl-metrics",
					"-o", "jsonpath={.status.phase}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Succeeded"), "curl pod in wrong status")
			}
			Eventually(verifyCurlUp, 5*time.Minute).Should(Succeed())

			By("getting the metrics by checking curl-metrics logs")
			verifyMetricsAvailable := func(g Gomega) {
				metricsOutput, err := getMetricsOutput()
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from curl pod")
				g.Expect(metricsOutput).NotTo(BeEmpty())
				g.Expect(metricsOutput).To(ContainSubstring("< HTTP/1.1 200 OK"))
			}
			Eventually(verifyMetricsAvailable, 2*time.Minute).Should(Succeed())
		})

		// +kubebuilder:scaffold:e2e-webhooks-checks

		itReconcilesWorkerPool(busyboxSpecConfig, polarsNanookClusterManifest(clusterNamespace, e2ePolarsNanookClusterName, 2), 2)

		itCreatesAndReadiesSchedulerPod(busyboxSpecConfig)

		It("should reflect computed env vars on the scheduler pod", func() {
			schedulerPod := schedulerPodNameForCluster(e2ePolarsNanookClusterName)

			By("verifying always-on computed env vars")
			rustBacktrace, err := containerEnvValue(clusterNamespace, schedulerPod, "RUST_BACKTRACE")
			Expect(err).NotTo(HaveOccurred())
			Expect(rustBacktrace).To(Equal("full"))

			schedulerEnabled, err := containerEnvValue(clusterNamespace, schedulerPod, "PC_CUBLET__scheduler__enabled")
			Expect(err).NotTo(HaveOccurred())
			Expect(schedulerEnabled).To(Equal("true"))

			By("verifying the license env vars were injected from the license fieldRef config")
			cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", clusterNamespace,
				"-o", "jsonpath={.spec.containers[0].env[?(@.name=='PC_CUBLET__license__on_prem__client_id')].valueFrom.fieldRef.fieldPath}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(Equal("metadata.name"))

			By("verifying the anonymous-results S3 endpoint was reflected from spec.anonymousResults")
			anonymousResultsURL, err := containerEnvValue(clusterNamespace, schedulerPod, "PC_CUBLET__scheduler__anonymous_result_location__s3__url")
			Expect(err).NotTo(HaveOccurred())
			Expect(anonymousResultsURL).To(Equal(anonymousResultsS3Endpoint))
		})

		It("should reflect computed env vars and volumes on worker pods", func() {
			selector, err := selectorForWorkerPool(clusterNamespace, e2ePolarsNanookClusterName)
			Expect(err).NotTo(HaveOccurred())
			names, err := podNamesForSelector(clusterNamespace, selector)
			Expect(err).NotTo(HaveOccurred())
			Expect(names).NotTo(BeEmpty())
			workerPod := names[0]

			By("verifying always-on computed env vars")
			rustBacktrace, err := containerEnvValue(clusterNamespace, workerPod, "RUST_BACKTRACE")
			Expect(err).NotTo(HaveOccurred())
			Expect(rustBacktrace).To(Equal("full"))

			workerEnabled, err := containerEnvValue(clusterNamespace, workerPod, "PC_CUBLET__worker__enabled")
			Expect(err).NotTo(HaveOccurred())
			Expect(workerEnabled).To(Equal("true"))

			By("verifying the default (unconfigured) shuffle-data location env var")
			shuffleLocalPath, err := containerEnvValue(clusterNamespace, workerPod, "PC_CUBLET__worker__shuffle_location__local__path")
			Expect(err).NotTo(HaveOccurred())
			Expect(shuffleLocalPath).To(Equal("/app/shuffle_data/shuffle_data"))

			By("verifying the always-present temporary-data volume is mounted")
			cmd := exec.Command("kubectl", "get", "pod", workerPod, "-n", clusterNamespace,
				"-o", "jsonpath={.spec.containers[0].volumeMounts[?(@.name=='temporary-data')].mountPath}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(Equal("/app/temporary_data"))

			By("verifying the checkpoint-data S3 endpoint was reflected from spec.checkpoint")
			checkpointURL, err := containerEnvValue(clusterNamespace, workerPod, "PC_CUBLET__worker__checkpoint_location__s3__url")
			Expect(err).NotTo(HaveOccurred())
			Expect(checkpointURL).To(Equal(checkpointDataS3Endpoint))
		})

		It("should mount the distribution image read-only when imageVolume is enabled, and copy it otherwise", func() {
			DeferCleanup(func() {
				for _, name := range []string{imageVolumeClusterName, imageCopyClusterName} {
					cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", name,
						"-n", clusterNamespace, "--ignore-not-found")
					_, _ = utils.Run(cmd)
				}
			})

			By("creating one PolarsNanookCluster with imageVolume enabled and one leaving it unset")
			Expect(kubectlApply(mustMarshalManifest(
				composedPolarsNanookCluster(clusterNamespace, imageVolumeClusterName, true)))).To(Succeed())
			Expect(kubectlApply(mustMarshalManifest(
				composedPolarsNanookCluster(clusterNamespace, imageCopyClusterName, false)))).To(Succeed())

			mountedPod := schedulerPodNameForCluster(imageVolumeClusterName)
			copiedPod := schedulerPodNameForCluster(imageCopyClusterName)

			By("waiting for both scheduler pods to be created")
			for _, pod := range []string{mountedPod, copiedPod} {
				Eventually(func(g Gomega) {
					name, err := podJSONPath(clusterNamespace, pod, "{.metadata.name}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(name).To(Equal(pod))
				}, time.Minute, time.Second).Should(Succeed())
			}

			By("verifying the mounted pod has no release init container")
			Expect(podJSONPath(clusterNamespace, mountedPod, "{.spec.initContainers[*].name}")).
				NotTo(ContainSubstring("release"))

			By("verifying release-data is an image volume referencing the dist image")
			Expect(podJSONPath(clusterNamespace, mountedPod,
				"{.spec.volumes[?(@.name=='release-data')].image.reference}")).
				To(Equal(composedDistRepository + ":" + composedDistTag))

			By("verifying the mount exposes the image's /opt read-only")
			Expect(podJSONPath(clusterNamespace, mountedPod,
				"{.spec.containers[0].volumeMounts[?(@.name=='release-data')].subPath}")).To(Equal("opt"))
			Expect(podJSONPath(clusterNamespace, mountedPod,
				"{.spec.containers[0].volumeMounts[?(@.name=='release-data')].readOnly}")).To(Equal("true"))

			By("verifying the copied pod still uses the release init container and an emptyDir")
			Expect(podJSONPath(clusterNamespace, copiedPod, "{.spec.initContainers[*].name}")).
				To(ContainSubstring("release"))
			Expect(podJSONPath(clusterNamespace, copiedPod,
				"{.spec.volumes[?(@.name=='release-data')].image.reference}")).To(BeEmpty())
			Expect(podJSONPath(clusterNamespace, copiedPod,
				"{.spec.containers[0].volumeMounts[?(@.name=='release-data')].subPath}")).To(BeEmpty())
		})

		It("should give an autoscaling scheduler its own ServiceAccount and the workers the default one when serviceAccount is unset", func() {
			schedulerSA, err := podServiceAccountName(clusterNamespace, schedulerPodNameForCluster(e2ePolarsNanookClusterName))
			Expect(err).NotTo(HaveOccurred())
			Expect(schedulerSA).To(Equal(e2ePolarsNanookClusterName + "-scheduler"))

			selector, err := selectorForWorkerPool(clusterNamespace, e2ePolarsNanookClusterName)
			Expect(err).NotTo(HaveOccurred())
			names, err := podNamesForSelector(clusterNamespace, selector)
			Expect(err).NotTo(HaveOccurred())
			Expect(names).NotTo(BeEmpty())

			workerSA, err := podServiceAccountName(clusterNamespace, names[0])
			Expect(err).NotTo(HaveOccurred())
			Expect(workerSA).To(Equal("default"))
		})

		itSetsOverallReadyCondition(busyboxSpecConfig)

		itRejectsInvalidPodTemplate("scheduler", "SchedulerReady", "scheduler.podTemplate",
			func() nanookv1.PolarsNanookClusterSpec {
				return nanookv1.PolarsNanookClusterSpec{
					License: nanookv1.LicenseSpec{
						OnPrem: &nanookv1.LicenseOnPremSpec{
							ClientID:     fieldRefValue("metadata.name"),
							ClientSecret: fieldRefValue("metadata.name"),
							WorkspaceID:  fieldRefValue("metadata.name"),
						},
					},
					Scheduler: &nanookv1.SchedulerSpec{},
				}
			},
			func(g Gomega, clusterName string) {
				cmd := exec.Command("kubectl", "get", "pod", schedulerPodNameForCluster(clusterName), "-n", clusterNamespace)
				_, err := utils.Run(cmd)
				g.Expect(err).To(HaveOccurred())
			},
		)

		itRejectsInvalidPodTemplate("worker", "WorkerPoolReady", "workerPool.podTemplate",
			func() nanookv1.PolarsNanookClusterSpec {
				return nanookv1.PolarsNanookClusterSpec{
					License: nanookv1.LicenseSpec{
						OnPrem: &nanookv1.LicenseOnPremSpec{
							ClientID:     fieldRefValue("metadata.name"),
							ClientSecret: fieldRefValue("metadata.name"),
							WorkspaceID:  fieldRefValue("metadata.name"),
						},
					},
					Scheduler: &nanookv1.SchedulerSpec{
						PodTemplate: ptr.To(busyboxPodTemplate("scheduler")),
					},
				}
			},
			func(g Gomega, clusterName string) {
				names, err := podNamesForSelector(clusterNamespace,
					fmt.Sprintf("nanook.polars.io/cluster=%s,nanook.polars.io/component=worker", clusterName))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(names).To(BeEmpty())
			},
		)

		It("should create the scheduler, internal, and observatory Services", func() {
			expected := map[string]string{
				e2ePolarsNanookClusterName + "-scheduler":          "5051",
				e2ePolarsNanookClusterName + "-scheduler-internal": "5050 5049",
				e2ePolarsNanookClusterName + "-observatory":        "3001",
			}

			for name, ports := range expected {
				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "service", name, "-n", clusterNamespace,
						"-o", "jsonpath={.spec.ports[*].port}")
					output, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal(ports))
				}).Should(Succeed())
			}
		})

		It("should point worker pods at the internal Service hostname", func() {
			selector, err := selectorForWorkerPool(clusterNamespace, e2ePolarsNanookClusterName)
			Expect(err).NotTo(HaveOccurred())
			names, err := podNamesForSelector(clusterNamespace, selector)
			Expect(err).NotTo(HaveOccurred())
			Expect(names).NotTo(BeEmpty())

			hostname, err := containerEnvValue(clusterNamespace, names[0], "PC_CUBLET__static_leader__scheduler_service__public_addr__hostname")
			Expect(err).NotTo(HaveOccurred())
			Expect(hostname).To(Equal(e2ePolarsNanookClusterName + "-scheduler-internal"))
		})

		itRecreatesDeletedScheduler(busyboxSpecConfig)
		itScalesTheWorkerPool(busyboxSpecConfig, "up", 3)
		itScalesTheWorkerPool(busyboxSpecConfig, "down", 1)

		// This keeps the checked-in sample manifest honest: the raw YAML a
		// user would apply must stay valid against the CRD schema.
		It("should accept the checked-in sample manifest", func() {
			By("applying config/samples/nanook_v1_polarsnanookcluster.yaml")
			cmd := exec.Command("kubectl", "apply", "-n", clusterNamespace,
				"-f", "config/samples/nanook_v1_polarsnanookcluster.yaml")
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "The checked-in sample manifest should be accepted")

			By("deleting the sample PolarsNanookCluster")
			cmd = exec.Command("kubectl", "delete", "-n", clusterNamespace,
				"-f", "config/samples/nanook_v1_polarsnanookcluster.yaml")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should garbage-collect owned pods (scheduler and worker) when the PolarsNanookCluster is deleted", func() {
			const clusterName = "e2e-cluster-gc"
			schedulerPod := schedulerPodNameForCluster(clusterName)

			By("creating a PolarsNanookCluster with a worker pool of 1 desired replica")
			Expect(kubectlApply(polarsNanookClusterManifest(clusterNamespace, clusterName, 1))).To(Succeed())

			var selector string
			By("waiting for its worker pod to be created")
			Eventually(func(g Gomega) {
				var err error
				selector, err = selectorForWorkerPool(clusterNamespace, clusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(selector).NotTo(BeEmpty())

				names, err := podNamesForSelector(clusterNamespace, selector)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(names).To(HaveLen(1))
			}, 3*time.Minute, time.Second).Should(Succeed())

			By("waiting for its scheduler pod to be created")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", clusterNamespace)
				_, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
			}, 3*time.Minute, time.Second).Should(Succeed())

			By("deleting the PolarsNanookCluster")
			cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", clusterName, "-n", clusterNamespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying its owned worker pod is garbage-collected")
			Eventually(func(g Gomega) {
				names, err := podNamesForSelector(clusterNamespace, selector)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(names).To(BeEmpty())
			}, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying its owned scheduler pod is garbage-collected")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", clusterNamespace)
				_, err := utils.Run(cmd)
				g.Expect(err).To(HaveOccurred())
			}, 3*time.Minute, time.Second).Should(Succeed())
		})

		It("should create and own the scheduler's ServiceAccount, and reuse an existing worker ServiceAccount without owning it", func() {
			By("creating the worker's pre-existing ServiceAccount")
			cmd := exec.Command("kubectl", "create", "serviceaccount", existingWorkerServiceAccountName, "-n", clusterNamespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a PolarsNanookCluster with scheduler.serviceAccount.create=true and workerPool.serviceAccount.name set to the existing ServiceAccount")
			Expect(kubectlApply(serviceAccountPolarsNanookClusterManifest(clusterNamespace, serviceAccountE2EClusterName))).To(Succeed())

			schedulerPod := schedulerPodNameForCluster(serviceAccountE2EClusterName)
			schedulerSAName := serviceAccountE2EClusterName + "-scheduler"

			By("verifying the operator created and owns the scheduler's ServiceAccount")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "serviceaccount", schedulerSAName, "-n", clusterNamespace,
					"-o", "jsonpath={.metadata.ownerReferences[0].kind} {.metadata.ownerReferences[0].name}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal(fmt.Sprintf("PolarsNanookCluster %s", serviceAccountE2EClusterName)))
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the scheduler pod runs as the created ServiceAccount")
			Eventually(func(g Gomega) {
				saName, err := podServiceAccountName(clusterNamespace, schedulerPod)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(saName).To(Equal(schedulerSAName))
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the worker pod runs as the pre-existing ServiceAccount")
			Eventually(func(g Gomega) {
				selector, err := selectorForWorkerPool(clusterNamespace, serviceAccountE2EClusterName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(selector).NotTo(BeEmpty())

				names, err := podNamesForSelector(clusterNamespace, selector)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(names).NotTo(BeEmpty())

				saName, err := podServiceAccountName(clusterNamespace, names[0])
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(saName).To(Equal(existingWorkerServiceAccountName))
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the operator left the pre-existing worker ServiceAccount unowned")
			cmd = exec.Command("kubectl", "get", "serviceaccount", existingWorkerServiceAccountName, "-n", clusterNamespace,
				"-o", "jsonpath={.metadata.ownerReferences}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(output)).To(BeEmpty())

			By("cleaning up the PolarsNanookCluster and the pre-existing worker ServiceAccount")
			cmd = exec.Command("kubectl", "delete", "polarsnanookcluster", serviceAccountE2EClusterName, "-n", clusterNamespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "delete", "serviceaccount", existingWorkerServiceAccountName, "-n", clusterNamespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("Gateway API routes", func() {
			schedulerRoute := routeE2EClusterName + "-scheduler"
			observatoryRoute := routeE2EClusterName + "-observatory"
			routes := map[string]string{"grpcroute": schedulerRoute, "httproute": observatoryRoute}

			AfterAll(func() {
				By("deleting the routed PolarsNanookCluster")
				cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", routeE2EClusterName,
					"-n", clusterNamespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)

				By("uninstalling the Gateway API CRDs")
				cmd = exec.Command("kubectl", "delete", "--ignore-not-found", "-f", gatewayAPICRDDir())
				_, _ = utils.Run(cmd)
			})

			It("should report GatewayAPIUnavailable while the Gateway API CRDs are not installed", func() {
				Expect(kubectlApply(routedPolarsNanookClusterManifest(clusterNamespace, routeE2EClusterName))).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(conditionField(clusterNamespace, routeE2EClusterName, "RoutesReady", "reason")).
						To(Equal("GatewayAPIUnavailable"))
				}).Should(Succeed())
			})

			It("should create and own the routes once the Gateway API CRDs are installed", func() {
				By("installing the standard-channel Gateway API CRDs")
				cmd := exec.Command("kubectl", "apply", "--server-side", "-f", gatewayAPICRDDir())
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				for kind, route := range routes {
					By(fmt.Sprintf("verifying the %s %s is owned and backed by its Service", kind, route))
					Eventually(func(g Gomega) {
						cmd := exec.Command("kubectl", "get", kind, route, "-n", clusterNamespace, "-o",
							"jsonpath={.metadata.ownerReferences[0].kind} {.spec.hostnames[0]} {.spec.rules[0].backendRefs[0].name}")
						output, err := utils.Run(cmd)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(output).To(Equal(fmt.Sprintf("PolarsNanookCluster %s.example.com %s", route, route)))
					}).Should(Succeed())
				}

				Eventually(func(g Gomega) {
					g.Expect(conditionField(clusterNamespace, routeE2EClusterName, "RoutesReady", "reason")).
						To(Equal("NotAccepted"))
				}).Should(Succeed())
			})

			It("should accept the checked-in Gateway API routes sample manifest", func() {
				cmd := exec.Command("kubectl", "apply", "--dry-run=server", "-n", clusterNamespace,
					"-f", "config/samples/nanook_v1_polarsnanookcluster_gateway_routes.yaml")
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(), "The checked-in Gateway API routes sample manifest should be accepted")
			})

			It("should mark the cluster Ready once its Gateway accepts both routes", func() {
				for kind, route := range routes {
					By(fmt.Sprintf("reporting the %s %s as accepted, as a Gateway controller would", kind, route))
					Expect(acceptRoute(clusterNamespace, kind, route)).To(Succeed())
				}

				Eventually(func(g Gomega) {
					g.Expect(conditionField(clusterNamespace, routeE2EClusterName, "RoutesReady", "status")).To(Equal("True"))
					g.Expect(conditionField(clusterNamespace, routeE2EClusterName, "Ready", "status")).To(Equal("True"))
				}).Should(Succeed())
			})

			It("should delete a route once it is unset, and garbage-collect the rest with the PolarsNanookCluster", func() {
				By("unsetting the scheduler's route")
				cmd := exec.Command("kubectl", "patch", "polarsnanookcluster", routeE2EClusterName, "-n", clusterNamespace,
					"--type=json", "-p", `[{"op":"remove","path":"/spec/scheduler/services/scheduler/route"}]`)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "grpcroute", schedulerRoute, "-n", clusterNamespace)
					_, err := utils.Run(cmd)
					g.Expect(err).To(HaveOccurred())
				}).Should(Succeed())

				By("deleting the PolarsNanookCluster")
				cmd = exec.Command("kubectl", "delete", "polarsnanookcluster", routeE2EClusterName, "-n", clusterNamespace)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "httproute", observatoryRoute, "-n", clusterNamespace)
					_, err := utils.Run(cmd)
					g.Expect(err).To(HaveOccurred())
				}).Should(Succeed())
			})
		})

		Context("Real polars-nanook-compute image", Label("real-image"), func() {
			BeforeAll(func() {
				By("loading the polars-nanook-compute dist image into Kind")
				err := utils.LoadImageToKindClusterWithName(realImageRepository + ":" + realImageTag)
				Expect(err).NotTo(HaveOccurred(), "Failed to load the dist image into Kind")

				By("loading the polars-nanook-compute tests image into Kind")
				err = utils.LoadImageToKindClusterWithName(realImageTestsImage)
				Expect(err).NotTo(HaveOccurred(), "Failed to load the tests image into Kind")

				By("creating a Secret from the on-prem enterprise license file")
				cmd := exec.Command("kubectl", "create", "secret", "generic", realImageLicenseSecret,
					"-n", clusterNamespace,
					fmt.Sprintf("--from-file=%s=%s", realImageLicenseSecretKey, realImageLicenseFile()))
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred(),
					"Failed to create the license Secret (override the license path with POLARS_LICENSE_FILE)")
			})

			AfterAll(func() {
				By("deleting the real-image PolarsNanookCluster")
				cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", realImageClusterName,
					"-n", clusterNamespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)

				By("deleting the license Secret")
				cmd = exec.Command("kubectl", "delete", "secret", realImageLicenseSecret,
					"-n", clusterNamespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)
			})

			itReconcilesWorkerPool(realImageSpecConfig, realImagePolarsNanookClusterManifest(clusterNamespace, realImageClusterName), 1)
			itCreatesAndReadiesSchedulerPod(realImageSpecConfig)
			itSetsOverallReadyCondition(realImageSpecConfig)
			itRecreatesDeletedScheduler(realImageSpecConfig)
			itAutoscalesForQueries(realImageSpecConfig)
		})

		// After the specs above, as it replaces the release they run against.
		Context("Upgrade from the last release", func() {
			clusters := []string{e2eUpgradeClusterName, e2eUpgradeComposedClusterName}
			podUIDs := func(g Gomega) []string {
				cmd := exec.Command("kubectl", "get", "pods", "-n", clusterNamespace,
					"-l", fmt.Sprintf("nanook.polars.io/cluster in (%s)", strings.Join(clusters, ",")),
					"--sort-by=.metadata.name", "-o", "jsonpath={range .items[*]}{.metadata.name} {.metadata.uid} {.metadata.deletionTimestamp}{\"\\n\"}{end}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				return utils.GetNonEmptyLines(output)
			}

			BeforeAll(func() {
				cmd := exec.Command("helm", "template", "polars-k8s-operator", "--devel",
					"--repo", "https://polars-inc.github.io/helm-charts", "--show-only", "templates/crds.yaml")
				output, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
				if !strings.Contains(output, "kind: PolarsNanookCluster") {
					Skip("the last release doesn't have the PolarsNanookCluster kind yet")
				}
			})

			AfterAll(func() {
				cmd := exec.Command("kubectl", append([]string{"delete", "polarsnanookcluster", "-n", clusterNamespace,
					"--ignore-not-found"}, clusters...)...)
				_, _ = utils.Run(cmd)
			})

			It("should keep the pods of its clusters running without managing them", func() {
				By("replacing the operator with the last release")
				cmd := exec.Command("make", "helm-uninstall", "HELM_NAMESPACE="+namespace)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
				cmd = exec.Command("helm", "install", "polars-k8s-operator", "polars-k8s-operator", "--devel",
					"--repo", "https://polars-inc.github.io/helm-charts", "--namespace", namespace,
					"--wait", "--timeout", "5m")
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				By("creating PolarsNanookClusters with it")
				Expect(kubectlApply(polarsNanookClusterManifest(clusterNamespace, e2eUpgradeClusterName, 2))).To(Succeed())
				Expect(kubectlApply(mustMarshalManifest(
					composedPolarsNanookCluster(clusterNamespace, e2eUpgradeComposedClusterName, false)))).To(Succeed())
				var before []string
				Eventually(func(g Gomega) {
					before = podUIDs(g)
					g.Expect(before).To(HaveLen(5))
				}).Should(Succeed())

				By("upgrading the operator")
				cmd = exec.Command("make", "helm-deploy", fmt.Sprintf("IMG=%s", managerImage), "HELM_NAMESPACE="+namespace)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Eventually(func(g Gomega) { controllerPodName = runningControllerPod(g) }).Should(Succeed())

				By("waiting for it to report that it doesn't manage the clusters")
				Eventually(func(g Gomega) {
					for _, name := range clusters {
						cmd := exec.Command("kubectl", "get", "polarsnanookcluster", name, "-n", clusterNamespace,
							"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].reason}")
						reason, err := utils.Run(cmd)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(reason).To(Equal("OperatorVersionMismatch"))
					}
				}).Should(Succeed())

				Consistently(podUIDs, 10*time.Second, time.Second).Should(Equal(before))
			})

			It("should leave nothing behind when they are deleted", func() {
				cmd := exec.Command("kubectl", append([]string{"delete", "polarsnanookcluster", "-n", clusterNamespace}, clusters...)...)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "-n", clusterNamespace, "-o", "name",
						"pods,services,serviceaccounts,roles,rolebindings,persistentvolumeclaims")
					output, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).NotTo(ContainSubstring(e2eUpgradeClusterName))
				}).Should(Succeed())
			})
		})

		// Last: it replaces the cluster-scoped release that every spec above runs against.
		Context("Namespaced RBAC", func() {
			BeforeAll(func() {
				By("uninstalling the cluster-scoped release")
				cmd := exec.Command("make", "helm-uninstall", "HELM_NAMESPACE="+namespace)
				_, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				// The manager namespace enforces the restricted Pod Security Standard, which
				// the busybox PolarsNanookClusters don't meet, so install into the clusters' namespace.
				// The first release kept the CRD, so this one leaves it alone.
				By("installing the chart with rbac.namespaced=true")
				cmd = exec.Command("make", "helm-deploy", fmt.Sprintf("IMG=%s", managerImage),
					"HELM_NAMESPACE="+clusterNamespace,
					"HELM_EXTRA_ARGS=--set rbac.namespaced=true --set crds.enabled=false")
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterAll(func() {
				By("deleting the namespaced-RBAC PolarsNanookCluster")
				cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", namespacedRBACClusterName,
					"-n", clusterNamespace, "--ignore-not-found")
				_, _ = utils.Run(cmd)

				By("uninstalling the namespaced release")
				cmd = exec.Command("make", "helm-uninstall", "HELM_NAMESPACE="+clusterNamespace)
				_, _ = utils.Run(cmd)
			})

			It("should reconcile an autoscaling PolarsNanookCluster in its own namespace with a namespaced Role", func() {
				Expect(kubectlApply(namespacedRBACPolarsNanookClusterManifest(clusterNamespace, namespacedRBACClusterName))).
					To(Succeed())

				By("creating the scheduler's scaling Role, which needs the manager to hold its rules in this namespace")
				Eventually(func(g Gomega) {
					cmd := exec.Command("kubectl", "get", "role", namespacedRBACClusterName+"-scheduler-scaling",
						"-n", clusterNamespace, "-o", "jsonpath={.metadata.ownerReferences[0].name}")
					output, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(output).To(Equal(namespacedRBACClusterName))
				}).Should(Succeed())

				By("readying the scheduler pod")
				Eventually(func(g Gomega) {
					ready, err := podJSONPath(clusterNamespace, schedulerPodNameForCluster(namespacedRBACClusterName),
						"{.status.conditions[?(@.type=='Ready')].status}")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(ready).To(Equal("True"))
				}).Should(Succeed())

				By("checking the manager hit no Forbidden errors")
				cmd := exec.Command("kubectl", "logs", "deployment/polars-k8s-operator-controller-manager",
					"-n", clusterNamespace)
				logs, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.ToLower(logs)).NotTo(ContainSubstring("forbidden"))
			})
		})
	})
})

func runningControllerPod(g Gomega) string {
	By("getting the name of the controller-manager pod")
	cmd := exec.Command("kubectl", "get",
		"pods", "-l", "control-plane=controller-manager",
		"-o", "go-template={{ range .items }}"+
			"{{ if not .metadata.deletionTimestamp }}"+
			"{{ .metadata.name }}"+
			"{{ \"\\n\" }}{{ end }}{{ end }}",
		"-n", namespace,
	)

	podOutput, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
	podNames := utils.GetNonEmptyLines(podOutput)
	g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
	podName := podNames[0]
	g.Expect(podName).To(ContainSubstring("controller-manager"))

	By("validating the pod's status")
	cmd = exec.Command("kubectl", "get",
		"pods", podName, "-o", "jsonpath={.status.phase}",
		"-n", namespace,
	)
	output, err := utils.Run(cmd)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(output).To(Equal("Running"), "Incorrect controller-manager pod status")
	return podName
}

type sharedSpecConfig struct {
	namespace     string
	clusterName   string
	expectedImage string
	readyTimeout  time.Duration
	pollInterval  time.Duration
}

var busyboxSpecConfig = sharedSpecConfig{
	namespace:     clusterNamespace,
	clusterName:   e2ePolarsNanookClusterName,
	expectedImage: "busybox:latest",
	readyTimeout:  1 * time.Minute,
	pollInterval:  time.Second,
}

var realImageSpecConfig = sharedSpecConfig{
	namespace:     clusterNamespace,
	clusterName:   realImageClusterName,
	expectedImage: realImageRuntimeImage,
	readyTimeout:  5 * time.Minute,
	pollInterval:  1 * time.Second,
}

func itReconcilesWorkerPool(cfg sharedSpecConfig, manifest string, replicas int) {
	It("should reconcile the WorkerPool to the desired replica count", func() {
		By(fmt.Sprintf("creating a PolarsNanookCluster with a worker pool of %d desired replica(s)", replicas))
		Expect(kubectlApply(manifest)).To(Succeed())

		By("waiting for PolarsNanookCluster.status.workerPool.selector to be populated")
		var selector string
		Eventually(func(g Gomega) {
			var err error
			selector, err = selectorForWorkerPool(cfg.namespace, cfg.clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(selector).NotTo(BeEmpty())
		}).Should(Succeed())

		By(fmt.Sprintf("verifying %d pod(s) named <cluster>-worker-* exist matching status.selector", replicas))
		Eventually(func(g Gomega) {
			names, err := podNamesForSelector(cfg.namespace, selector)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(names).To(HaveLen(replicas))
			g.Expect(names).To(HaveEach(HavePrefix(cfg.clusterName + "-worker-")))
		}).Should(Succeed())

		By("verifying a worker pod was built from the expected image, owned by the PolarsNanookCluster")
		cmd := exec.Command("kubectl", "get", "pods", "-n", cfg.namespace,
			"-l", selector,
			"-o", "jsonpath={.items[0].spec.containers[0].image} {.items[0].metadata.ownerReferences[0].kind} {.items[0].metadata.ownerReferences[0].name}")
		output, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(Equal(fmt.Sprintf("%s PolarsNanookCluster %s", cfg.expectedImage, cfg.clusterName)))

		By("verifying PolarsNanookCluster.status.workerPool reflects the ready replica count")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.workerPool.replicas} {.status.workerPool.readyReplicas}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal(fmt.Sprintf("%d %d", replicas, replicas)))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
	})
}

func itCreatesAndReadiesSchedulerPod(cfg sharedSpecConfig) {
	It("should create and ready the cluster's singleton scheduler pod", func() {
		schedulerPod := schedulerPodNameForCluster(cfg.clusterName)

		By("verifying the scheduler pod exists, owned by the PolarsNanookCluster")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", cfg.namespace,
				"-o", "jsonpath={.spec.containers[0].image} {.metadata.ownerReferences[0].kind} {.metadata.ownerReferences[0].name}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal(fmt.Sprintf("%s PolarsNanookCluster %s", cfg.expectedImage, cfg.clusterName)))
		}).Should(Succeed())

		By("verifying the scheduler pod becomes Ready")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", cfg.namespace,
				"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("True"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying PolarsNanookCluster.status.scheduler.ready and the SchedulerReady condition")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.scheduler.ready} {.status.conditions[?(@.type=='SchedulerReady')].status}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("true True"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
	})
}

func itSetsOverallReadyCondition(cfg sharedSpecConfig) {
	It("should set the overall Ready condition once the scheduler and worker pool are both ready", func() {
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("True"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying a Normal Reconciled event was recorded for the not-Ready to Ready transition")
		Eventually(func(g Gomega) {
			output, err := eventMessages(cfg.namespace, cfg.clusterName, "Reconciled", "Normal")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).NotTo(BeEmpty())
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
	})
}

// itRejectsInvalidPodTemplate verifies that a scheduler or worker podTemplate
// with no containers (and no runtime to fall back on) is surfaced as a
// Warning Event plus a False condition with reason InvalidPodTemplate,
// rather than the noisy default requeue-with-backoff, and that the operator
// never composes a Pod for the broken component.
func itRejectsInvalidPodTemplate(
	component, conditionType, templateField string,
	buildSpec func() nanookv1.PolarsNanookClusterSpec,
	verifyNoPod func(g Gomega, clusterName string),
) {
	title := fmt.Sprintf("should record a Warning event and leave %s not Ready when the %s podTemplate is invalid",
		conditionType, component)
	It(title, func() {
		clusterName := "e2e-cluster-invalid-" + component

		cluster := newPolarsNanookCluster(clusterNamespace, clusterName)
		cluster.Spec = buildSpec()

		By(fmt.Sprintf("creating a PolarsNanookCluster with no %s podTemplate and no runtime configured", component))
		Expect(kubectlApply(mustMarshalManifest(cluster))).To(Succeed())
		defer func() {
			cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", clusterName, "-n", clusterNamespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		}()

		By(fmt.Sprintf("verifying the %s and Ready conditions report InvalidPodTemplate", conditionType))
		jsonPath := fmt.Sprintf(
			"jsonpath={.status.conditions[?(@.type=='%s')].reason} {.status.conditions[?(@.type=='Ready')].reason}",
			conditionType)
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", clusterName, "-n", clusterNamespace, "-o", jsonPath)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("InvalidPodTemplate InvalidPodTemplate"))
		}, time.Minute, time.Second).Should(Succeed())

		By("verifying a Warning event was recorded")
		Eventually(func(g Gomega) {
			output, err := eventMessages(clusterNamespace, clusterName, "InvalidPodTemplate", "Warning")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(ContainSubstring(templateField))
		}, time.Minute, time.Second).Should(Succeed())

		By(fmt.Sprintf("verifying no %s pod was created", component))
		Consistently(func(g Gomega) {
			verifyNoPod(g, clusterName)
		}, 5*time.Second, time.Second).Should(Succeed())
	})
}

func itScalesTheWorkerPool(cfg sharedSpecConfig, direction string, to int) {
	It(fmt.Sprintf("should scale the WorkerPool %s to %d ready worker(s)", direction, to), func() {
		By(fmt.Sprintf("patching PolarsNanookCluster.spec.workerPool.replicas to %d", to))
		cmd := exec.Command("kubectl", "patch", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
			"--type=merge",
			"-p", fmt.Sprintf(`{"spec":{"workerPool":{"replicas":%d}}}`, to))
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By(fmt.Sprintf("verifying %d pods exist matching status.selector", to))
		Eventually(func(g Gomega) {
			selector, err := selectorForWorkerPool(cfg.namespace, cfg.clusterName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(selector).NotTo(BeEmpty())

			names, err := podNamesForSelector(clusterNamespace, selector)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(names).To(HaveLen(to))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying PolarsNanookCluster.status.workerPool reflects the new ready replica count")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.workerPool.replicas} {.status.workerPool.readyReplicas}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal(fmt.Sprintf("%d %d", to, to)))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying the cluster's overall Ready condition holds")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("True"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
	})
}

func itRecreatesDeletedScheduler(cfg sharedSpecConfig) {
	It("should recreate a deleted scheduler pod", func() {
		schedulerPod := schedulerPodNameForCluster(cfg.clusterName)

		By("capturing the current scheduler pod UID")
		cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", cfg.namespace,
			"-o", "jsonpath={.metadata.uid}")
		oldUID, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(oldUID).NotTo(BeEmpty())

		By("deleting the scheduler pod")
		cmd = exec.Command("kubectl", "delete", "pod", schedulerPod, "-n", cfg.namespace)
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("verifying a replacement scheduler pod comes up")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "pod", schedulerPod, "-n", cfg.namespace,
				"-o", "jsonpath={.metadata.uid}")
			newUID, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(newUID).NotTo(Equal(oldUID))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying the replacement scheduler becomes ready and the cluster returns to Ready")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", cfg.clusterName, "-n", cfg.namespace,
				"-o", "jsonpath={.status.scheduler.ready} {.status.conditions[?(@.type=='Ready')].status}")
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).To(Equal("true True"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
	})
}

func itAutoscalesForQueries(cfg sharedSpecConfig) {
	It("should autoscale the worker pool from zero for queries, and back once idle", func() {
		name := realImageAutoscalingClusterName
		schedulerPod := schedulerPodNameForCluster(name)
		clusterField := func(g Gomega, path string) string {
			cmd := exec.Command("kubectl", "get", "polarsnanookcluster", name, "-n", cfg.namespace, "-o", "jsonpath="+path)
			output, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			return output
		}
		workerPods := func(g Gomega) []string {
			selector, err := selectorForWorkerPool(cfg.namespace, name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(selector).NotTo(BeEmpty())
			names, err := podNamesForSelector(cfg.namespace, selector)
			g.Expect(err).NotTo(HaveOccurred())
			return names
		}

		By("creating an autoscaling PolarsNanookCluster between 0 and 2 workers")
		Expect(kubectlApply(realImageAutoscalingPolarsNanookClusterManifest(cfg.namespace, name))).To(Succeed())
		DeferCleanup(func() {
			cmd := exec.Command("kubectl", "delete", "polarsnanookcluster", name, "-n", cfg.namespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		By("waiting for the scheduler to become ready")
		Eventually(func(g Gomega) {
			g.Expect(clusterField(g, "{.status.scheduler.ready}")).To(Equal("true"))
		}, cfg.readyTimeout, cfg.pollInterval).Should(Succeed())
		schedulerUID, err := podJSONPath(cfg.namespace, schedulerPod, "{.metadata.uid}")
		Expect(err).NotTo(HaveOccurred())

		By("verifying the pool stays empty while no query needs workers")
		Consistently(func(g Gomega) {
			g.Expect(clusterField(g, "{.spec.workerPool.replicas}")).To(Equal("0"))
			g.Expect(workerPods(g)).To(BeEmpty())
		}, 15*time.Second, cfg.pollInterval).Should(Succeed())

		By("running the compute plane's e2e queries, the distributed one on 2 workers")
		// The pod IP serves both the scheduler and observatory ports the client dials.
		schedulerIP, err := podJSONPath(cfg.namespace, schedulerPod, "{.status.podIP}")
		Expect(err).NotTo(HaveOccurred())
		testsPod := name + "-queries"
		Expect(kubectlApply(realImageTestsPodManifest(cfg.namespace, testsPod, schedulerIP, 2))).To(Succeed())
		DeferCleanup(func() {
			cmd := exec.Command("kubectl", "delete", "pod", testsPod, "-n", cfg.namespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		By("verifying the scheduler scales the pool up to 2 ready workers")
		Eventually(func(g Gomega) {
			g.Expect(clusterField(g, "{.spec.workerPool.replicas} {.status.workerPool.readyReplicas}")).To(Equal("2 2"))
		}, 2*cfg.readyTimeout, cfg.pollInterval).Should(Succeed())

		By("verifying the queries succeed")
		Eventually(func(g Gomega) {
			phase, err := podJSONPath(cfg.namespace, testsPod, "{.status.phase}")
			g.Expect(err).NotTo(HaveOccurred())
			if phase == string(corev1.PodFailed) {
				logs, _ := utils.Run(exec.Command("kubectl", "logs", testsPod, "-n", cfg.namespace))
				StopTrying("the e2e queries failed:\n" + logs).Now()
			}
			g.Expect(phase).To(Equal(string(corev1.PodSucceeded)))
		}, 2*cfg.readyTimeout, 2*time.Second).Should(Succeed())

		By("verifying the scheduler scales the idle pool back to zero")
		Eventually(func(g Gomega) {
			g.Expect(clusterField(g, "{.spec.workerPool.replicas}")).To(Equal("0"))
			g.Expect(workerPods(g)).To(BeEmpty())
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying scaling never restarted the scheduler")
		Expect(podJSONPath(cfg.namespace, schedulerPod, "{.metadata.uid} {.status.containerStatuses[0].restartCount}")).
			To(Equal(schedulerUID + " 0"))
	})
}

const e2ePolarsNanookClusterName = "e2e-cluster"

const e2eUpgradeClusterName = "e2e-cluster-upgrade"
const e2eUpgradeComposedClusterName = "e2e-cluster-upgrade-composed"

const realImageClusterName = "e2e-real-image-cluster"
const realImageAutoscalingClusterName = "e2e-real-image-autoscaling"

// The locally built dist image keeps its "latest" tag: the manifest overrides
// dist.tag with it, leaving spec.version to the CRD default.
const realImageRepository = "polars-nanook-compute"
const realImageTag = "latest"

// realImageTestsImage is the locally built tests image paired with the dist
// image: it runs the compute plane's e2e queries.
const realImageTestsImage = "polars-nanook-compute-tests:latest"

const realImageRuntimeImage = "python:3.13.9-slim-bookworm"

const realImageLicenseSecret = "e2e-real-image-license"
const realImageLicenseSecretKey = "license.json"

const anonymousResultsS3Endpoint = "s3://polars-e2e-anonymous-results/results"
const checkpointDataS3Endpoint = "s3://polars-e2e-checkpoint-data/checkpoints"

const imageVolumeClusterName = "e2e-cluster-image-volume"
const imageCopyClusterName = "e2e-cluster-image-copy"
const composedDistRepository = "busybox"
const composedDistTag = "latest"

const serviceAccountE2EClusterName = "e2e-cluster-serviceaccount"
const routeE2EClusterName = "e2e-cluster-routes"
const existingWorkerServiceAccountName = "e2e-existing-worker-sa"
const namespacedRBACClusterName = "e2e-cluster-namespaced-rbac"

// namespacedRBACPolarsNanookClusterManifest enables autoscaling so the operator also
// creates the scheduler's ServiceAccount, Role and RoleBinding. Version
// "latest" clears the autoscaling version minimum, which the CRD's default
// version is below.
func namespacedRBACPolarsNanookClusterManifest(ns, name string) string {
	cluster := busyboxPolarsNanookCluster(ns, name, 0)
	cluster.Spec.Version = nanookv1.LatestVersion
	cluster.Spec.WorkerPool.MinReplicas = ptr.To[int32](0)
	cluster.Spec.WorkerPool.MaxReplicas = ptr.To[int32](1)
	cluster.Spec.WorkersPerQuery = &nanookv1.WorkersPerQuerySpec{Default: ptr.To[int32](1)}
	return mustMarshalManifest(cluster)
}

func composedPolarsNanookCluster(ns, name string, imageVolume bool) *nanookv1.PolarsNanookCluster {
	cluster := busyboxPolarsNanookCluster(ns, name, 1)
	cluster.Spec.Runtime = &nanookv1.RuntimeSpec{
		Composed: nanookv1.ComposedRuntimeSpec{
			Dist: &nanookv1.ImageSpec{
				Repository: composedDistRepository,
				Tag:        composedDistTag,
				PullPolicy: corev1.PullIfNotPresent,
			},
		},
	}
	if imageVolume {
		cluster.Spec.Runtime.Composed.ImageVolume = &nanookv1.ImageVolumeSpec{Enabled: true}
	}
	cluster.Spec.Scheduler.PodTemplate = &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "scheduler"}}},
	}
	cluster.Spec.WorkerPool.PodTemplate = nil
	return cluster
}

func mustMarshalManifest(cluster *nanookv1.PolarsNanookCluster) string {
	out, err := yaml.Marshal(cluster)
	if err != nil {
		panic(err)
	}
	return string(out)
}

func newPolarsNanookCluster(ns, name string) *nanookv1.PolarsNanookCluster {
	return &nanookv1.PolarsNanookCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: nanookv1.GroupVersion.String(),
			Kind:       "PolarsNanookCluster",
		},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
	}
}

func fieldRefValue(fieldPath string) nanookv1.ValueOrSource {
	return nanookv1.ValueOrSource{
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPath},
		},
	}
}

// busyboxPodTemplate is the stand-in template used for both the scheduler
// and the worker pool: busybox sleeping forever with an always-succeeding
// exec readiness probe.
func busyboxPodTemplate(containerName string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:    containerName,
				Image:   "busybox:latest",
				Command: []string{"sleep", "3600"},
				// Without a probe the operator injects the real TCP/gRPC
				// readiness probes, which busybox can never pass.
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"/bin/true"}},
					},
				},
			}},
		},
	}
}

func busyboxPolarsNanookCluster(ns, name string, replicas int32) *nanookv1.PolarsNanookCluster {
	cluster := newPolarsNanookCluster(ns, name)
	cluster.Spec = nanookv1.PolarsNanookClusterSpec{
		License: nanookv1.LicenseSpec{
			OnPrem: &nanookv1.LicenseOnPremSpec{
				ClientID:     fieldRefValue("metadata.name"),
				ClientSecret: fieldRefValue("metadata.name"),
				WorkspaceID:  fieldRefValue("metadata.name"),
			},
		},
		Scheduler: &nanookv1.SchedulerSpec{
			PodTemplate: ptr.To(busyboxPodTemplate("scheduler")),
		},
		WorkerPool: nanookv1.WorkerPoolDeclaration{
			PodTemplate: ptr.To(busyboxPodTemplate("worker")),
			Replicas:    replicas,
		},
	}
	return cluster
}

func polarsNanookClusterManifest(ns, name string, poolReplicas int) string {
	cluster := busyboxPolarsNanookCluster(ns, name, int32(poolReplicas))
	cluster.Spec.Version = "0.8.4"
	cluster.Spec.WorkerPool.MinReplicas = ptr.To[int32](0)
	cluster.Spec.WorkersPerQuery = &nanookv1.WorkersPerQuerySpec{Default: ptr.To[int32](1)}
	cluster.Spec.AnonymousResults = &nanookv1.AnonymousResultsSpec{
		S3: &nanookv1.AnonymousResultsS3Spec{Endpoint: anonymousResultsS3Endpoint},
	}
	cluster.Spec.Checkpoint = &nanookv1.CheckpointSpec{
		Data: nanookv1.CheckpointDataSpec{
			S3: &nanookv1.CheckpointS3Spec{Endpoint: checkpointDataS3Endpoint},
		},
	}
	return mustMarshalManifest(cluster)
}

func serviceAccountPolarsNanookClusterManifest(ns, name string) string {
	cluster := busyboxPolarsNanookCluster(ns, name, 1)
	cluster.Spec.Scheduler.ServiceAccount = &nanookv1.ServiceAccountSpec{Create: true}
	cluster.Spec.WorkerPool.ServiceAccount = &nanookv1.ServiceAccountSpec{Name: existingWorkerServiceAccountName}
	return mustMarshalManifest(cluster)
}

func routedPolarsNanookClusterManifest(ns, name string) string {
	cluster := busyboxPolarsNanookCluster(ns, name, 1)
	route := func(hostname string) *nanookv1.ExposedServiceConfig {
		return &nanookv1.ExposedServiceConfig{
			Route: &nanookv1.RouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{
					Name:        "compute",
					Namespace:   ptr.To(gatewayv1.Namespace("gateway-system")),
					SectionName: ptr.To(gatewayv1.SectionName("https")),
				}},
				Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(hostname)},
			},
		}
	}
	cluster.Spec.Scheduler.Services = &nanookv1.SchedulerServicesSpec{
		Scheduler:   route(name + "-scheduler.example.com"),
		Observatory: route(name + "-observatory.example.com"),
	}
	return mustMarshalManifest(cluster)
}

func realImagePolarsNanookClusterManifest(ns, name string) string {
	return mustMarshalManifest(realImagePolarsNanookCluster(ns, name))
}

// realImageAutoscalingPolarsNanookClusterManifest zeroes replicas, which drops it
// from the manifest: the scheduler owns it, and the pool starts empty. Version
// "latest" clears the autoscaling version minimum, which the CRD's default
// version is below.
func realImageAutoscalingPolarsNanookClusterManifest(ns, name string) string {
	cluster := realImagePolarsNanookCluster(ns, name)
	cluster.Spec.Version = nanookv1.LatestVersion
	cluster.Spec.WorkerPool.Replicas = 0
	cluster.Spec.WorkerPool.MinReplicas = ptr.To[int32](0)
	cluster.Spec.WorkerPool.MaxReplicas = ptr.To[int32](2)
	cluster.Spec.WorkersPerQuery = &nanookv1.WorkersPerQuerySpec{Default: ptr.To[int32](1)}
	return mustMarshalManifest(cluster)
}

func realImagePolarsNanookCluster(ns, name string) *nanookv1.PolarsNanookCluster {
	cluster := newPolarsNanookCluster(ns, name)
	cluster.Spec = nanookv1.PolarsNanookClusterSpec{
		AcceptEula: true,
		License: nanookv1.LicenseSpec{
			OnPremEnterprise: &nanookv1.LicenseOnPremEnterpriseSpec{
				SecretName:     realImageLicenseSecret,
				SecretProperty: realImageLicenseSecretKey,
			},
		},
		Runtime: &nanookv1.RuntimeSpec{
			Composed: nanookv1.ComposedRuntimeSpec{
				Dist: &nanookv1.ImageSpec{
					Repository: realImageRepository,
					Tag:        realImageTag,
					PullPolicy: corev1.PullNever,
				},
			},
		},
		WorkerPool: nanookv1.WorkerPoolDeclaration{
			Replicas: 1,
		},
	}
	return cluster
}

// realImageTestsPodManifest runs the compute plane's e2e queries against the
// scheduler, like the polars chart's helm test: a single-node query, then a
// distributed one pinned to the given number of workers.
func realImageTestsPodManifest(ns, name, schedulerAddress string, workers int) string {
	release := corev1.VolumeMount{Name: "release-data", MountPath: "/emptydir"}
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			InitContainers: []corev1.Container{{
				Name:            "release",
				Image:           realImageTestsImage,
				ImagePullPolicy: corev1.PullNever,
				Command:         []string{"/bin/cp", "-a", "/opt/.", "/emptydir"},
				VolumeMounts:    []corev1.VolumeMount{release},
			}},
			Containers: []corev1.Container{{
				Name:       "tester",
				Image:      realImageRuntimeImage,
				Command:    []string{"/emptydir/setup.sh"},
				WorkingDir: "/tmp",
				Env: []corev1.EnvVar{
					{Name: "WHL_DIR", Value: "/emptydir/whl"},
					{Name: "UV_PATH", Value: "/emptydir/bin/uv"},
					{Name: "POLARS_COMPUTE_PLANE_TESTS_DIR", Value: "/emptydir/tests"},
					{Name: "SCHEDULER_ADDRESS", Value: schedulerAddress},
					// Written on the workers, which allowLocalSinks permits by default.
					{Name: "PC_E2E_SINK", Value: "/tmp/e2e-sink"},
					{Name: "PC_E2E_WORKERS", Value: fmt.Sprint(workers)},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "tmp-data", MountPath: "/tmp"}, release},
			}},
			Volumes: []corev1.Volume{
				{Name: "tmp-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "release-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
	}
	data, err := yaml.Marshal(pod)
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

func realImageLicenseFile() string {
	if path := os.Getenv("POLARS_LICENSE_FILE"); path != "" {
		return path
	}
	home, err := os.UserHomeDir()
	Expect(err).NotTo(HaveOccurred(), "Failed to resolve the home directory for the default license path")
	return filepath.Join(home, ".cache", "polars-cloud", "license", "license.json")
}

func gatewayAPICRDDir() string {
	dir, err := utils.GatewayAPICRDDir()
	Expect(err).NotTo(HaveOccurred())
	return dir
}

func acceptRoute(ns, kind, name string) error {
	cmd := exec.Command("kubectl", "get", kind, name, "-n", ns, "-o", "jsonpath={.spec.parentRefs[0]}")
	output, err := utils.Run(cmd)
	if err != nil {
		return err
	}
	var parentRef gatewayv1.ParentReference
	if err := json.Unmarshal([]byte(output), &parentRef); err != nil {
		return err
	}

	now := metav1.Now()
	patch, err := json.Marshal(map[string]gatewayv1.RouteStatus{
		"status": {Parents: []gatewayv1.RouteParentStatus{{
			ParentRef:      parentRef,
			ControllerName: "example.com/gateway-controller",
			Conditions: []metav1.Condition{
				{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: now},
				{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, Reason: "ResolvedRefs", LastTransitionTime: now},
			},
		}}},
	})
	if err != nil {
		return err
	}

	cmd = exec.Command("kubectl", "patch", kind, name, "-n", ns,
		"--subresource=status", "--type=merge", "-p", string(patch))
	_, err = utils.Run(cmd)
	return err
}

func conditionField(ns, clusterName, condType, field string) (string, error) {
	cmd := exec.Command("kubectl", "get", "polarsnanookcluster", clusterName, "-n", ns,
		"-o", fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].%s}", condType, field))
	return utils.Run(cmd)
}

func selectorForWorkerPool(ns, clusterName string) (string, error) {
	cmd := exec.Command("kubectl", "get", "polarsnanookcluster", clusterName, "-n", ns,
		"-o", "jsonpath={.status.workerPool.selector}")
	return utils.Run(cmd)
}

func podJSONPath(ns, pod, path string) (string, error) {
	cmd := exec.Command("kubectl", "get", "pod", pod, "-n", ns, "-o", "jsonpath="+path)
	return utils.Run(cmd)
}

func schedulerPodNameForCluster(clusterName string) string {
	return clusterName + "-scheduler"
}

// eventMessages returns the space-joined messages of Events recorded against
// the named object matching reason and eventType (e.g. "Warning"/"Normal").
func eventMessages(ns, objectName, reason, eventType string) (string, error) {
	cmd := exec.Command("kubectl", "get", "events", "-n", ns,
		"--field-selector", fmt.Sprintf("involvedObject.name=%s,reason=%s,type=%s", objectName, reason, eventType),
		"-o", "jsonpath={.items[*].message}")
	return utils.Run(cmd)
}

func containerEnvValue(ns, podName, envName string) (string, error) {
	cmd := exec.Command("kubectl", "get", "pod", podName, "-n", ns,
		"-o", fmt.Sprintf("jsonpath={.spec.containers[0].env[?(@.name=='%s')].value}", envName))
	return utils.Run(cmd)
}

func podServiceAccountName(ns, podName string) (string, error) {
	cmd := exec.Command("kubectl", "get", "pod", podName, "-n", ns,
		"-o", "jsonpath={.spec.serviceAccountName}")
	return utils.Run(cmd)
}

func kubectlApply(yaml string) error {
	tmpFile, err := os.CreateTemp("", "e2e-manifest-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString(yaml); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	cmd := exec.Command("kubectl", "apply", "-f", tmpFile.Name())
	_, err = utils.Run(cmd)
	return err
}

func podNamesForSelector(ns, selector string) ([]string, error) {
	cmd := exec.Command("kubectl", "get", "pods", "-n", ns, "-l", selector,
		"-o", "jsonpath={.items[*].metadata.name}")
	output, err := utils.Run(cmd)
	if err != nil {
		return nil, err
	}
	return strings.Fields(output), nil
}

// getMetricsOutput retrieves and returns the logs from the curl pod used to access the metrics endpoint.
func getMetricsOutput() (string, error) {
	By("getting the curl-metrics logs")
	cmd := exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
	return utils.Run(cmd)
}
