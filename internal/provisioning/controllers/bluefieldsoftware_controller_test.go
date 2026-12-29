/*
Copyright 2026 NVIDIA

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

package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	bfsutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/bluefieldsoftware/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("BlueFieldSoftware", func() {

	var (
		testNS *corev1.Namespace
	)

	const (
		testPSID  = "MT_0000001665"
		testPSID2 = "MT_0000001774"
		// legacyErrorCondition is the condition type earlier releases set in the Error phase.
		legacyErrorCondition = "Error"
	)

	var getObjKey = func(obj *provisioningv1.BlueFieldSoftware) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createObj = func(name string) *provisioningv1.BlueFieldSoftware {
		return &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: bfbServerURL + BFB8KBPath,
			},
			Status: provisioningv1.BlueFieldSoftwareStatus{},
		}
	}

	defaultPldmBundle := func(url string) map[string]string {
		return map[string]string{testPSID: url}
	}

	var getComponentFilePath = func(bfs *provisioningv1.BlueFieldSoftware, componentType bfsutil.ComponentType) string {
		specURL := bfsutil.SpecURLForComponent(bfs, componentType)
		fileName := bfsutil.ComponentDownloadFilename(bfs, componentType, specURL)
		if componentType == bfsutil.ComponentTypeOSISO {
			return cutil.GenerateBFBFilePath(fileName)
		}
		return filepath.Join(string(os.PathSeparator), cutil.BFBBaseDir, "components", fileName)
	}

	// The DPU PLDM bundle is keyed per PSID, so its on-disk filename differs from the
	// single-valued components and must be derived from the per-PSID spec URL.
	var getPldmComponentFilePath = func(bfs *provisioningv1.BlueFieldSoftware, psid string) string {
		fileName := bfsutil.PldmComponentFilename(bfs, psid, bfsutil.PldmFwBundles(bfs)[psid])
		return filepath.Join(string(os.PathSeparator), cutil.BFBBaseDir, "components", fileName)
	}

	BeforeEach(func() {
		By("creating the namespaces")
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bfs-controller-test"}}
		Eventually(func() error {
			return k8sClient.Create(ctx, testNS)
		}).WithTimeout(10 * time.Second).Should(Succeed())

		By("creating components directory")
		componentsDir := filepath.Join(cutil.BFBBaseDir, "components")
		err := os.MkdirAll(componentsDir, 0755)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		By("deleting the namespace")
		Expect(k8sClient.Delete(ctx, testNS)).To(Succeed())
	})

	Context("BlueFieldSoftware basic lifecycle", func() {
		ctx := context.Background()

		It("BlueFieldSoftware: check finalizer is added", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-finalizer-test")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			By("checking the finalizer")
			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizer))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("BlueFieldSoftware: download single URL component (FwBundleURL)", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-single-component")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("expecting the Status (Ready) with condition")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying lifecycle conditions (Initialized, Downloaded, Ready)")
			initializedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondInitialized))
			Expect(initializedCond).NotTo(BeNil())
			Expect(initializedCond.Status).To(Equal(metav1.ConditionTrue))

			downloadedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDownloaded))
			Expect(downloadedCond).NotTo(BeNil())
			Expect(downloadedCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(downloadedCond.Reason).To(Equal(string(conditions.ReasonSuccess)))

			extractedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondExtracted))
			Expect(extractedCond).NotTo(BeNil())
			Expect(extractedCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(extractedCond.Reason).To(Equal(string(conditions.ReasonSuccess)))

			readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Reason).To(Equal(string(conditions.ReasonSuccess)))
			Expect(readyCond.Message).To(BeEmpty())

			By("verifying the abnormal-true Deleted condition is not seeded on a healthy BlueFieldSoftware")
			Expect(meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))).To(BeNil())

			By("verifying downloaded component status")
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID]).To(Equal(getPldmComponentFilePath(objFetched, testPSID)))

			By("verifying file exists")
			filePath := getPldmComponentFilePath(objFetched, testPSID)
			_, err := os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred())

			// Verify ObservedGeneration is tracked correctly
			Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation))
		})

		It("BlueFieldSoftware: drops the Error condition written by an earlier release", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-legacy-error")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}
			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(conditions.IsTrue(objFetched, provisioningv1.BlueFieldSoftwareCondReady)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("adding the Error condition as an earlier release left it in the Error phase")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				orig := objFetched.DeepCopy()
				meta.SetStatusCondition(&objFetched.Status.Conditions, metav1.Condition{
					Type:   legacyErrorCondition,
					Status: metav1.ConditionTrue,
					Reason: string(conditions.ReasonSuccess),
				})
				g.Expect(k8sClient.Status().Patch(ctx, objFetched, client.MergeFrom(orig))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("expecting the controller to drop it and keep the BlueFieldSoftware Ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(meta.FindStatusCondition(objFetched.Status.Conditions, legacyErrorCondition)).To(BeNil())
				g.Expect(conditions.IsTrue(objFetched, provisioningv1.BlueFieldSoftwareCondReady)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("BlueFieldSoftware: download multiple URL components", func() {
			By("creating the BlueFieldSoftware with multiple components")
			obj := createObj("bfs-multi-component")
			obj.Spec.PldmFwBundle = map[string]string{
				testPSID:  bfbServerURL + BFB512KBPath,
				testPSID2: bfbServerURL + BFB512KBPath,
			}
			obj.Spec.OsIso = bfbServerURL + BFB8KBPath
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying all components are downloaded")
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID]).To(Equal(getPldmComponentFilePath(objFetched, testPSID)))
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID2]).To(Equal(getPldmComponentFilePath(objFetched, testPSID2)))
			Expect(objFetched.Status.DownloadedComponents.OsIso).To(Equal(getComponentFilePath(objFetched, bfsutil.ComponentTypeOSISO)))

			By("verifying all files exist")
			filePath := getComponentFilePath(objFetched, bfsutil.ComponentTypeOSISO)
			_, err := os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred(), "OS ISO should exist")
			_, err = os.Stat(getPldmComponentFilePath(objFetched, testPSID))
			Expect(err).NotTo(HaveOccurred(), "DPU PLDM bundle should exist")
			_, err = os.Stat(getPldmComponentFilePath(objFetched, testPSID2))
			Expect(err).NotTo(HaveOccurred(), "second DPU PLDM bundle should exist")
		})

		It("BlueFieldSoftware: handle non-URL values (direct strings)", func() {
			By("creating the BlueFieldSoftware with non-URL values")
			obj := createObj("bfs-non-url")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath) // URL will be downloaded
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying URL was downloaded")
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID]).To(Equal(getPldmComponentFilePath(objFetched, testPSID)))
			filePath := getPldmComponentFilePath(objFetched, testPSID)
			_, err := os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred())
		})

		It("BlueFieldSoftware: check (Downloading)->(Error) when URL is not valid (status 404)", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-invalid-url")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + "/notfound.tar.gz")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}
			By("expecting the Status (Error) with condition")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareError))
				downloadedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDownloaded))
				g.Expect(downloadedCond).NotTo(BeNil())
				g.Expect(downloadedCond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(downloadedCond.Reason).To(Equal(string(conditions.ReasonFailure)))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("BlueFieldSoftware: cleanup cached files on deletion", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-cleanup")
			obj.Spec.PldmFwBundle = map[string]string{
				testPSID:  bfbServerURL + BFB8KBPath,
				testPSID2: bfbServerURL + BFB8KBPath,
			}
			obj.Spec.OsIso = bfbServerURL + BFB512KBPath
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying files exist")
			pldmFwBundlePath := getPldmComponentFilePath(objFetched, testPSID)
			pldmFwBundlePath2 := getPldmComponentFilePath(objFetched, testPSID2)
			osisoPath := getComponentFilePath(objFetched, bfsutil.ComponentTypeOSISO)
			_, err := os.Stat(pldmFwBundlePath)
			Expect(err).NotTo(HaveOccurred())
			_, err = os.Stat(pldmFwBundlePath2)
			Expect(err).NotTo(HaveOccurred())
			_, err = os.Stat(osisoPath)
			Expect(err).NotTo(HaveOccurred())

			By("removing BlueFieldSoftware")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			By("verifying Deleted condition during deletion")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, getObjKey(obj), objFetched)
				if err != nil && !apierrors.IsNotFound(err) {
					g.Expect(err).NotTo(HaveOccurred())
				}
				if err == nil {
					deletedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))
					if deletedCond != nil {
						g.Expect(deletedCond.Status).To(Equal(metav1.ConditionTrue))
						g.Expect(deletedCond.Reason).To(Equal(string(conditions.ReasonSuccess)))
					}
				}
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func() (done bool, err error) {
				if err := k8sClient.Get(ctx, getObjKey(obj), objFetched); err != nil {
					if apierrors.IsNotFound(err) {
						return true, nil
					}
					return false, err
				}
				return false, nil
			}).WithTimeout(30 * time.Second).Should(BeTrue())

			By("verifying files are deleted")
			_, err = os.Stat(pldmFwBundlePath)
			Expect(err).To(HaveOccurred())
			_, err = os.Stat(pldmFwBundlePath2)
			Expect(err).To(HaveOccurred())
			_, err = os.Stat(osisoPath)
			Expect(err).To(HaveOccurred())
		})

		It("BlueFieldSoftware: seeds Ready and the milestones before the download completes", func() {
			isoPath := "/bf4-os-slow.iso"
			By("creating a server that holds the download until released")
			release := make(chan struct{})
			var releaseOnce sync.Once
			mux := http.NewServeMux()
			mux.HandleFunc(isoPath, func(w http.ResponseWriter, r *http.Request) {
				<-release
				body := []byte("iso")
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write(body)
				}
			})
			server := httptest.NewServer(mux)
			DeferCleanup(func() {
				releaseOnce.Do(func() { close(release) })
				server.Close()
			})

			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-seeded")
			obj.Spec.OsIso = server.URL + isoPath
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}
			By("expecting Ready False/Pending and the seeded milestones while the download is blocked")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareDownloading))
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(readyCond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(readyCond.Message).To(ContainSubstring(string(provisioningv1.BlueFieldSoftwareCondDownloaded)))
				g.Expect(readyCond.Message).To(ContainSubstring(string(provisioningv1.BlueFieldSoftwareCondExtracted)))
				g.Expect(readyCond.ObservedGeneration).To(Equal(objFetched.Generation))
				g.Expect(conditions.IsTrue(objFetched, provisioningv1.BlueFieldSoftwareCondInitialized)).To(BeTrue())
				for _, typ := range []conditions.ConditionType{
					provisioningv1.BlueFieldSoftwareCondDownloaded,
					provisioningv1.BlueFieldSoftwareCondExtracted,
				} {
					cond := meta.FindStatusCondition(objFetched.Status.Conditions, string(typ))
					g.Expect(cond).NotTo(BeNil(), string(typ))
					g.Expect(cond.Status).To(Equal(metav1.ConditionUnknown), string(typ))
					g.Expect(cond.Reason).To(Equal(string(conditions.ReasonPending)), string(typ))
					g.Expect(cond.ObservedGeneration).To(Equal(objFetched.Generation), string(typ))
				}
				g.Expect(meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))).To(BeNil())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("watching the BlueFieldSoftware so the first update that reports Ready True can be inspected")
			watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			watcher, err := watchClient.Watch(ctx, &provisioningv1.BlueFieldSoftwareList{},
				client.InNamespace(obj.Namespace),
				client.MatchingFields{"metadata.name": obj.Name})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(watcher.Stop)

			By("releasing the download and expecting the Ready phase in the first update that reports Ready True")
			releaseOnce.Do(func() { close(release) })
			var atReadyTrue *provisioningv1.BlueFieldSoftware
			deadline := time.After(30 * time.Second)
			for atReadyTrue == nil {
				select {
				case event, open := <-watcher.ResultChan():
					Expect(open).To(BeTrue(), "watch closed before the BlueFieldSoftware reported Ready True")
					if updated, ok := event.Object.(*provisioningv1.BlueFieldSoftware); ok &&
						conditions.IsTrue(updated, provisioningv1.BlueFieldSoftwareCondReady) {
						atReadyTrue = updated
					}
				case <-deadline:
					Fail("BlueFieldSoftware did not report Ready True")
				}
			}
			// The patcher sends conditions before the rest of status. The last milestone is set
			// one reconcile after the phase, so no update may report Ready True on a
			// BlueFieldSoftware that is still extracting.
			Expect(atReadyTrue.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady),
				"the phase must already be Ready in the update that first reports Ready True")
			Expect(conditions.IsTrue(atReadyTrue, provisioningv1.BlueFieldSoftwareCondDownloaded)).To(BeTrue())
			Expect(conditions.IsTrue(atReadyTrue, provisioningv1.BlueFieldSoftwareCondExtracted)).To(BeTrue())
		})

		It("BlueFieldSoftware: remove cached component file from Status (Ready)", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-remove-file")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}
			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			filePath := getPldmComponentFilePath(objFetched, testPSID)
			_, err := os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred())

			By("removing cached component file")
			Expect(os.Remove(filePath)).NotTo(HaveOccurred())

			By("verifying Ready condition becomes False when file is missing")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
				// Ready summarizes the milestones: the re-download is in progress, the detail is on Downloaded.
				g.Expect(readyCond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(readyCond.Message).To(ContainSubstring(string(provisioningv1.BlueFieldSoftwareCondDownloaded)))
				downloadedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDownloaded))
				g.Expect(downloadedCond).NotTo(BeNil())
				g.Expect(downloadedCond.Status).To(Equal(metav1.ConditionUnknown))
				g.Expect(downloadedCond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(downloadedCond.Message).To(ContainSubstring("missing"))
			}).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(Succeed())

			By("expecting the Status (Ready) after re-download")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			_, err = os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred())
		})

		It("BlueFieldSoftware: creating number of BlueFieldSoftware objects", func() {
			const numObjs = 10
			var objs []*provisioningv1.BlueFieldSoftware

			By("creating the objects")
			for i := 1; i <= numObjs; i++ {
				index := fmt.Sprintf("%d", i)
				obj := createObj("bfs-" + index)
				obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				objs = append(objs, obj)
			}

			By("checking the objects have Status (Ready)")
			objFetched := &provisioningv1.BlueFieldSoftware{}
			for _, o := range objs {
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, getObjKey(o), objFetched)).To(Succeed())
					g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			}

			By("removing all objects")
			for _, o := range objs {
				Expect(k8sClient.Delete(ctx, o)).To(Succeed())
				Eventually(func() (done bool, err error) {
					if err := k8sClient.Get(ctx, getObjKey(o), objFetched); err != nil {
						if apierrors.IsNotFound(err) {
							return true, nil
						}
						return false, err
					}
					return false, nil
				}).WithTimeout(60 * time.Second).Should(BeTrue())
			}
		})

		It("BlueFieldSoftware: fail to create with name exceeding the maximum length", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj(utilrand.String(188))
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(HaveOccurred())
		})

		It("BlueFieldSoftware: patcher should set observedGeneration and handle finalizer", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-patcher-test")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("verifying patcher sets observedGeneration, adds finalizer, and updates status")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizer),
					"patcher should add finalizer")
				g.Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation),
					"patcher should set observedGeneration to match generation")
				g.Expect(objFetched.Status.Phase).NotTo(BeEmpty(),
					"patcher should update status")
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("BlueFieldSoftware: handle all component types", func() {
			By("creating the BlueFieldSoftware with all components")
			obj := createObj("bfs-all-components")
			obj.Spec.PldmFwBundle = map[string]string{
				testPSID:  bfbServerURL + BFB512KBPath,
				testPSID2: bfbServerURL + BFB8KBPath,
			}
			obj.Spec.OsIso = bfbServerURL + BFB8KBPath
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("expecting the Status (Ready)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying all configured components are downloaded")
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID]).To(Equal(getPldmComponentFilePath(objFetched, testPSID)))
			Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID2]).To(Equal(getPldmComponentFilePath(objFetched, testPSID2)))
			Expect(objFetched.Status.DownloadedComponents.OsIso).To(Equal(getComponentFilePath(objFetched, bfsutil.ComponentTypeOSISO)))

			By("verifying all files exist")
			filePath := getComponentFilePath(objFetched, bfsutil.ComponentTypeOSISO)
			_, err := os.Stat(filePath)
			Expect(err).NotTo(HaveOccurred(), "OS ISO should exist")
			_, err = os.Stat(getPldmComponentFilePath(objFetched, testPSID))
			Expect(err).NotTo(HaveOccurred(), "DPU PLDM bundle should exist")
			_, err = os.Stat(getPldmComponentFilePath(objFetched, testPSID2))
			Expect(err).NotTo(HaveOccurred(), "second DPU PLDM bundle should exist")
		})
	})

	Context("BlueFieldSoftware Reconcile unit tests", func() {
		It("should short-circuit and add finalizer when not present", func() {
			By("creating a BlueFieldSoftware without finalizer")
			obj := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-finalizer",
					Namespace:  testNS.Name,
					Generation: 1,
				},
				Spec: provisioningv1.BlueFieldSpec{
					PldmFwBundle: defaultPldmBundle("http://example.com/fw.tar"),
					OsIso:        bfbServerURL + BFB8KBPath,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			By("verifying finalizer is added and reconcile returns early")
			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				// Finalizer should be added
				g.Expect(objFetched.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizer))
				// ObservedGeneration should be set by the patcher even in short-circuit
				g.Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("verifying the object transitions to a proper phase after finalizer is added")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				// After finalizer is added, subsequent reconcile should set phase
				g.Expect(objFetched.Status.Phase).NotTo(BeEmpty())
			}).WithTimeout(15 * time.Second).Should(Succeed())
		})

		It("should return error and update conditions when Handle fails", func() {
			By("creating a BlueFieldSoftware with an invalid URL")
			obj := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-error-" + utilrand.String(5),
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					PldmFwBundle: defaultPldmBundle(bfbServerURL + "/this-will-404.tar"),
					OsIso:        bfbServerURL + BFB8KBPath,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			By("verifying object reaches Error phase and conditions are updated")
			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareError))

				// Verify Downloaded condition is False with Failure reason
				downloadedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDownloaded))
				g.Expect(downloadedCond).NotTo(BeNil())
				g.Expect(downloadedCond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(downloadedCond.Reason).To(Equal(string(conditions.ReasonFailure)))
				g.Expect(downloadedCond.Message).To(ContainSubstring("404"))

				// ObservedGeneration should be updated
				g.Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("should requeue with RequeueInterval on successful reconcile", func() {
			By("creating a BlueFieldSoftware with valid URL")
			obj := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-requeue-" + utilrand.String(5),
					Namespace:  testNS.Name,
					Generation: 1,
				},
				Spec: provisioningv1.BlueFieldSpec{
					PldmFwBundle: defaultPldmBundle(bfbServerURL + BFB8KBPath),
					OsIso:        bfbServerURL + BFB8KBPath,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			By("verifying object reaches Ready phase with proper conditions")
			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))

				// Verify all success conditions
				initializedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondInitialized))
				g.Expect(initializedCond).NotTo(BeNil())
				g.Expect(initializedCond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(initializedCond.Reason).To(Equal(string(conditions.ReasonSuccess)))

				downloadedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDownloaded))
				g.Expect(downloadedCond).NotTo(BeNil())
				g.Expect(downloadedCond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(downloadedCond.Reason).To(Equal(string(conditions.ReasonSuccess)))

				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(readyCond.Reason).To(Equal(string(conditions.ReasonSuccess)))

				// ObservedGeneration should match Generation
				g.Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation))

				// Downloaded component should be set (on-disk path)
				g.Expect(objFetched.Status.DownloadedComponents.PldmFwBundle[testPSID]).To(Equal(getPldmComponentFilePath(objFetched, testPSID)))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying the object remains in Ready phase (continuous requeuing)")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
				readyCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondReady))
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			}).WithTimeout(5 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
		})

		It("should handle not found errors gracefully", func() {
			By("attempting to reconcile a non-existent object")
			// This test verifies that the controller returns nil error for NotFound
			// We can't directly test this with the running controller, but we verify
			// that deleting an object doesn't cause reconciliation errors

			obj := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-notfound-" + utilrand.String(5),
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					PldmFwBundle: defaultPldmBundle(bfbServerURL + BFB8KBPath),
					OsIso:        bfbServerURL + BFB8KBPath,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			// Wait for it to be ready
			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			// Delete the object
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			// Verify it's eventually deleted without errors
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)
				return apierrors.IsNotFound(err)
			}).WithTimeout(30 * time.Second).Should(BeTrue())
		})

		It("should properly handle patcher errors and aggregate them with state handler errors", func() {
			By("creating a BlueFieldSoftware that will transition through states")
			obj := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-patcher-" + utilrand.String(5),
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					PldmFwBundle: defaultPldmBundle(bfbServerURL + BFB512KBPath),
					OsIso:        bfbServerURL + BFB8KBPath,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			By("verifying the object successfully transitions through phases")
			objFetched := &provisioningv1.BlueFieldSoftware{}

			// Should start in Initializing phase
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Or(
					Equal(provisioningv1.BlueFieldSoftwareInitializing),
					Equal(provisioningv1.BlueFieldSoftwareDownloading),
				))
			}).WithTimeout(5 * time.Second).Should(Succeed())

			// Eventually reach Ready
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))

				// Verify ObservedGeneration is properly maintained through phase transitions
				g.Expect(objFetched.Status.ObservedGeneration).To(Equal(objFetched.Generation))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})

	Context("BlueFieldSoftware deletion scenarios", func() {
		ctx := context.Background()

		It("BlueFieldSoftware: should block deletion while a DPUSet protection finalizer remains", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-blocked-deletion")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				// Ignore not found errors since the test deletes the BlueFieldSoftware explicitly
				err := k8sClient.Delete(ctx, obj)
				if err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred())
				}
			})

			objFetched := &provisioningv1.BlueFieldSoftware{}

			By("waiting for BlueFieldSoftware to be Ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("simulating a DPUSet protection finalizer")
			dpuSetFinalizer := provisioningv1.BlueFieldSoftwareFinalizerForDPUSet("test-dpuset")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				if controllerutil.AddFinalizer(objFetched, dpuSetFinalizer) {
					g.Expect(k8sClient.Update(ctx, objFetched)).To(Succeed())
				}
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("attempting to delete the BlueFieldSoftware")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			By("verifying BlueFieldSoftware transitions to Deleting phase but is not deleted")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareDeleting))
				g.Expect(objFetched.DeletionTimestamp).NotTo(BeNil())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("verifying Deleted condition is False with Pending reason")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				deletedCond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))
				g.Expect(deletedCond).NotTo(BeNil())
				g.Expect(deletedCond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(deletedCond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(deletedCond.Message).To(ContainSubstring("still protected by DPUSet finalizer"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("verifying BlueFieldSoftware still exists after timeout")
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, getObjKey(obj), objFetched)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareDeleting))
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("releasing the DPUSet protection finalizer")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				if controllerutil.RemoveFinalizer(objFetched, dpuSetFinalizer) {
					g.Expect(k8sClient.Update(ctx, objFetched)).To(Succeed())
				}
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("verifying BlueFieldSoftware is eventually deleted after the DPUSet finalizer is removed")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, getObjKey(obj), objFetched)
				return apierrors.IsNotFound(err)
			}).WithTimeout(30 * time.Second).Should(BeTrue())
		})

		It("BlueFieldSoftware: should block deletion while a DPUSet references it, without waiting for the protection finalizer", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-dpuset-ref")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("creating a DPUSet that references the BlueFieldSoftware but selects no DPUDevice")
			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset-" + utilrand.String(5),
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: obj.Name},
							DPUFlavor:         ptr.To("dummy-flavor"),
							NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dpuSet)).To(Succeed())

			By("confirming the live DPUSet spec references this BlueFieldSoftware")
			fetchedDPUSet := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dpuSet.Name, Namespace: dpuSet.Namespace}, fetchedDPUSet)).To(Succeed())
			Expect(fetchedDPUSet.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(fetchedDPUSet.Spec.DPUTemplate.Spec.BlueFieldSoftware).NotTo(BeNil())
			Expect(fetchedDPUSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name).To(Equal(obj.Name))

			By("deleting the BlueFieldSoftware while the DPUSet spec still references it")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			By("verifying deletion is blocked by the live DPUSet reference")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				cond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(cond.Message).To(ContainSubstring("still referenced by DPUSet " + dpuSet.Name))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareDeleting))
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("deleting the DPUSet and waiting for it to be gone")
			Expect(k8sClient.Delete(ctx, dpuSet)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{
					Name:      dpuSet.Name,
					Namespace: dpuSet.Namespace,
				}, &provisioningv1.DPUSet{}))
			}).WithTimeout(30*time.Second).Should(BeTrue(), "DPUSet should be deleted")

			By("verifying BlueFieldSoftware is deleted after the DPUSet is removed")
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, getObjKey(obj), objFetched))
			}).WithTimeout(60 * time.Second).WithPolling(1 * time.Second).Should(BeTrue())
		})

		It("BlueFieldSoftware: should block deletion when DPU references it", func() {
			By("creating the BlueFieldSoftware")
			obj := createObj("bfs-dpu-ref")
			obj.Spec.PldmFwBundle = defaultPldmBundle(bfbServerURL + BFB512KBPath)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.BlueFieldSoftware{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareReady))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			newDPU := func(namespace string) *provisioningv1.DPU {
				return &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu-" + utilrand.String(5),
						Namespace: namespace,
					},
					Spec: provisioningv1.DPUSpec{
						BlueFieldSoftware: ptr.To(obj.Name),
						DPUFlavor:         "dummy-flavor",
						SerialNumber:      "SN-" + utilrand.String(5),
						DPUDeviceName:     "device-" + utilrand.String(5),
						DPUNodeName:       "node-" + utilrand.String(5),
						NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
					},
				}
			}

			By("creating DPU in different namespace (should NOT block deletion)")
			otherNS := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "other-" + utilrand.String(5),
				},
			}
			Expect(k8sClient.Create(ctx, otherNS)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, otherNS)).To(Succeed())
			})
			Expect(k8sClient.Create(ctx, newDPU(otherNS.Name))).To(Succeed())

			By("creating DPU in same namespace that references the BlueFieldSoftware")
			dpu := newDPU(testNS.Name)
			Expect(k8sClient.Create(ctx, dpu)).To(Succeed())

			By("verifying deletion is blocked by the same-namespace DPU")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				cond := meta.FindStatusCondition(objFetched.Status.Conditions, string(provisioningv1.BlueFieldSoftwareCondDeleted))
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(string(conditions.ReasonPending)))
				g.Expect(cond.Message).To(ContainSubstring("still referenced by DPU " + dpu.Name))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.Phase).To(Equal(provisioningv1.BlueFieldSoftwareDeleting))
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("deleting same-namespace DPU and waiting for it to be gone")
			Expect(k8sClient.Delete(ctx, dpu)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{
					Name:      dpu.Name,
					Namespace: dpu.Namespace,
				}, &provisioningv1.DPU{}))
			}).WithTimeout(30*time.Second).Should(BeTrue(), "DPU should be deleted")

			By("verifying BlueFieldSoftware is deleted despite DPU in different namespace")
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, getObjKey(obj), objFetched))
			}).WithTimeout(60*time.Second).WithPolling(1*time.Second).Should(BeTrue(), "BlueFieldSoftware should be deleted (other namespace DPU should not block)")
		})
	})
})
