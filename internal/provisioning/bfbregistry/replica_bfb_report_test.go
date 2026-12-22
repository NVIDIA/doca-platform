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

package bfbregistry

import (
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

const testUID = types.UID("0b4f8f8e-7c1e-4f55-9a43-6b1b5b1d2c3a")

func readyAnnotation(fileName, bsp string) *BFBAnnotation {
	return &BFBAnnotation{
		Namespace: "dpf-operator-system",
		Name:      "bf-bundle",
		FileName:  fileName,
		Size:      1234567890,
		State:     FileStateReady,
		Versions:  &provisioningv1.BFBVersions{BSP: bsp, DOCA: "3.0.0", UEFI: "4.10", ATF: "4.10"},
	}
}

func podWithAnnotations(name string, annotations map[string]string) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
}

func encoded(a *BFBAnnotation) string {
	value, err := a.Encode()
	Expect(err).NotTo(HaveOccurred())
	return value
}

var _ = Describe("BFB annotation", func() {
	It("uses a valid annotation key for a UID", func() {
		key := AnnotationKey(testUID)
		Expect(key).To(Equal("bfb.provisioning.dpu.nvidia.com/" + string(testUID)))
		Expect(validation.IsQualifiedName(key)).To(BeEmpty())
	})

	It("round-trips through Encode and DecodeBFBAnnotation", func() {
		a := readyAnnotation("bf-bundle.bfb", "4.10.0")
		value := encoded(a)
		Expect(value).To(ContainSubstring(`"fileName":"bf-bundle.bfb"`))
		Expect(value).To(ContainSubstring(`"state":"ready"`))
		Expect(value).To(ContainSubstring(`"versions":{"bsp":"4.10.0"`))

		decoded, err := DecodeBFBAnnotation(value)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(a))
	})

	It("decodes the example of the design", func() {
		decoded, err := DecodeBFBAnnotation(`{"namespace":"dpf-operator-system","name":"bf-bundle-3.0",
			"fileName":"bf-bundle-3.0.bfb","size":1234567890,
			"state":"ready","versions":{"bsp":"a","doca":"b","uefi":"c","atf":"d"}}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Size).To(Equal(int64(1234567890)))
		Expect(*decoded.Versions).To(Equal(provisioningv1.BFBVersions{BSP: "a", DOCA: "b", UEFI: "c", ATF: "d"}))
	})

	It("omits the size and the versions of a failed download", func() {
		value := encoded(&BFBAnnotation{Namespace: "ns", Name: "n", FileName: "f.bfb", State: FileStateFailed})
		Expect(value).To(Equal(`{"namespace":"ns","name":"n","fileName":"f.bfb","state":"failed"}`))
	})

	It("reports the classification and message of a failed download", func() {
		value := encoded(&BFBAnnotation{
			Namespace: "ns", Name: "n", FileName: "f.bfb", State: FileStateFailed,
			Recoverable: true, Message: "connection refused",
		})
		Expect(value).To(Equal(`{"namespace":"ns","name":"n","fileName":"f.bfb","state":"failed","recoverable":true,"message":"connection refused"}`))
	})

	It("round-trips a releasing annotation without advertising the file as ready", func() {
		annotation := &BFBAnnotation{
			Namespace: "ns", Name: "n", FileName: "f.bfb", State: FileStateReleasing,
		}
		value := encoded(annotation)
		decoded, err := DecodeBFBAnnotation(value)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.State).To(Equal(FileStateReleasing))
		pod := podWithAnnotations("p", map[string]string{AnnotationKey(testUID): value})
		Expect(PodHasBFB(&pod, testUID, "f.bfb")).To(BeFalse())
	})

	DescribeTable("rejects an invalid annotation",
		func(value string) {
			_, err := DecodeBFBAnnotation(value)
			Expect(err).To(HaveOccurred())
		},
		Entry("not JSON", `ready`),
		Entry("an unknown state", `{"namespace":"ns","name":"n","fileName":"f.bfb","state":"downloading"}`),
		Entry("no state", `{"namespace":"ns","name":"n","fileName":"f.bfb"}`),
		Entry("no file name", `{"namespace":"ns","name":"n","state":"ready"}`),
		Entry("no name", `{"namespace":"ns","fileName":"f.bfb","state":"ready"}`),
	)

	It("does not encode an invalid annotation", func() {
		_, err := (&BFBAnnotation{Namespace: "ns", Name: "n", FileName: "f.bfb"}).Encode()
		Expect(err).To(HaveOccurred())
	})

	It("lists the annotated UIDs of a Pod", func() {
		uids := AnnotatedUIDs(map[string]string{
			AnnotationKey("uid-b"):        "{}",
			AnnotationKey("uid-a"):        "{}",
			AnnotationPrefix:              "{}",
			"kubectl.kubernetes.io/other": "x",
		})
		Expect(uids).To(Equal([]types.UID{"uid-a", "uid-b"}))
		Expect(AnnotatedUIDs(nil)).To(BeEmpty())
	})

	It("gets the UID from an annotation key", func() {
		uid, ok := UIDFromAnnotationKey(AnnotationKey(testUID))
		Expect(ok).To(BeTrue())
		Expect(uid).To(Equal(testUID))

		_, ok = UIDFromAnnotationKey(AnnotationPrefix)
		Expect(ok).To(BeFalse())
		_, ok = UIDFromAnnotationKey("example.com/other")
		Expect(ok).To(BeFalse())
	})

	Context("the state of a BFB on a Pod", func() {
		It("is ready when the annotation is ready and names the file", func() {
			pod := podWithAnnotations("p", map[string]string{AnnotationKey(testUID): encoded(readyAnnotation("a.bfb", "1"))})
			Expect(BFBFileState(&pod, testUID, "a.bfb")).To(Equal(FileStateReady))
			Expect(PodHasBFB(&pod, testUID, "a.bfb")).To(BeTrue())
		})

		It("is failed when the annotation reports a failure", func() {
			failed := &BFBAnnotation{Namespace: "ns", Name: "n", FileName: "a.bfb", State: FileStateFailed}
			pod := podWithAnnotations("p", map[string]string{AnnotationKey(testUID): encoded(failed)})
			Expect(BFBFileState(&pod, testUID, "a.bfb")).To(Equal(FileStateFailed))
			Expect(PodHasBFB(&pod, testUID, "a.bfb")).To(BeFalse())
		})

		DescribeTable("is unknown",
			func(annotations map[string]string) {
				pod := podWithAnnotations("p", annotations)
				Expect(BFBFileState(&pod, testUID, "a.bfb")).To(BeEmpty())
				Expect(PodHasBFB(&pod, testUID, "a.bfb")).To(BeFalse())
			},
			Entry("without annotations", nil),
			Entry("with the annotation of another BFB", map[string]string{AnnotationKey("other"): `{"namespace":"ns","name":"n","fileName":"a.bfb","state":"ready"}`}),
			Entry("with another file name", map[string]string{AnnotationKey(testUID): `{"namespace":"ns","name":"n","fileName":"old.bfb","state":"ready"}`}),
			Entry("with an annotation that cannot be parsed", map[string]string{AnnotationKey(testUID): `{`}),
		)
	})

	Context("LowestNamedBFBAnnotation", func() {
		It("takes the annotation of the Pod with the lowest name that holds the file", func() {
			pods := []corev1.Pod{
				podWithAnnotations("bfb-registry-c", map[string]string{AnnotationKey(testUID): encoded(readyAnnotation("a.bfb", "c"))}),
				podWithAnnotations("bfb-registry-a", map[string]string{AnnotationKey(testUID): encoded(&BFBAnnotation{Namespace: "ns", Name: "n", FileName: "a.bfb", State: FileStateFailed})}),
				podWithAnnotations("bfb-registry-b", map[string]string{AnnotationKey(testUID): encoded(readyAnnotation("a.bfb", "b"))}),
				podWithAnnotations("bfb-registry-0", nil),
			}
			a := LowestNamedBFBAnnotation(pods, testUID, "a.bfb")
			Expect(a).NotTo(BeNil())
			Expect(a.Versions.BSP).To(Equal("b"))
		})

		It("returns nil when no Pod holds the file", func() {
			pods := []corev1.Pod{
				podWithAnnotations("bfb-registry-a", map[string]string{AnnotationKey(testUID): encoded(readyAnnotation("old.bfb", "a"))}),
			}
			Expect(LowestNamedBFBAnnotation(pods, testUID, "a.bfb")).To(BeNil())
			Expect(LowestNamedBFBAnnotation(nil, testUID, "a.bfb")).To(BeNil())
		})
	})

	It("keeps an annotation small", func() {
		a := readyAnnotation(strings.Repeat("f", 253)+".bfb", strings.Repeat("v", 64))
		a.Namespace = strings.Repeat("n", 63)
		a.Name = strings.Repeat("m", 253)
		Expect(len(encoded(a))).To(BeNumerically("<", 1024))
	})
})
