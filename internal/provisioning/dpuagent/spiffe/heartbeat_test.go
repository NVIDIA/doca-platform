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

package spiffe

import (
	"context"
	"errors"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/dpuheartbeat"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Heartbeat", func() {
	const (
		dpuName      = "test-dpu"
		dpuNamespace = "test-ns"
		dpuUID       = "uid-123"
	)

	var (
		ctx    context.Context
		scheme *runtime.Scheme
		dpu    *provisioningv1.DPU
		lease  *coordinationv1.Lease
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		utilruntime.Must(clientgoscheme.AddToScheme(scheme))
		utilruntime.Must(provisioningv1.AddToScheme(scheme))
		dpu = &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: dpuName, Namespace: dpuNamespace, UID: dpuUID},
			Status: provisioningv1.DPUStatus{
				AgentStatus: &provisioningv1.AgentStatus{Conditions: []metav1.Condition{}},
			},
		}
		lease = &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: dpuheartbeat.LeaseName(dpuName), Namespace: dpuNamespace},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(dpuUID)},
		}
	})

	cfgWithClient := func(c client.Client) Config {
		return Config{Client: c, DPUName: dpuName, DPUNamespace: dpuNamespace, DPUUID: dpuUID}
	}
	getDPU := func(c client.Client) *provisioningv1.DPU {
		latest := &provisioningv1.DPU{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(dpu), latest)).To(Succeed())
		return latest
	}
	getLease := func(c client.Client) *coordinationv1.Lease {
		latest := &coordinationv1.Lease{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(lease), latest)).To(Succeed())
		return latest
	}
	countStatusPatches := func(n *int) interceptor.Funcs {
		return interceptor.Funcs{
			SubResourcePatch: func(pctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				*n++
				return c.SubResource(sub).Patch(pctx, obj, patch, opts...)
			},
		}
	}

	It("renews the lease without writing the DPU", func() {
		var patches int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, lease).WithStatusSubresource(dpu).
			WithInterceptorFuncs(countStatusPatches(&patches)).Build()
		cfg := cfgWithClient(c)

		reported := cfg.probeOnce(ctx, nil)
		first := getLease(c).Spec.RenewTime
		Expect(first).NotTo(BeNil())
		Expect(dpuheartbeat.Freshness(getLease(c), time.Now(), time.Minute)).To(Equal(dpuheartbeat.Fresh))
		Expect(reported).To(HaveValue(BeEmpty()))

		time.Sleep(time.Millisecond)
		cfg.probeOnce(ctx, reported)
		Expect(getLease(c).Spec.RenewTime.After(first.Time)).To(BeTrue())
		Expect(patches).To(BeZero(), "a DPU with no spiffe status needs no write")
	})

	It("clears the lastProbeTime an older agent left on the DPU, once", func() {
		dpu.Status.AgentStatus.Spiffe = &provisioningv1.SpiffeStatus{
			LastProbeTime: ptr.To(metav1.Now()), LastProbeMessage: ptr.To(""),
		}
		dpu.Status.AgentStatus.KubeletVersion = ptr.To("v1.32.0")
		var patches int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, lease).WithStatusSubresource(dpu).
			WithInterceptorFuncs(countStatusPatches(&patches)).Build()
		cfg := cfgWithClient(c)

		reported := cfg.probeOnce(ctx, nil)
		reported = cfg.probeOnce(ctx, reported)
		cfg.probeOnce(ctx, reported)

		latest := getDPU(c)
		Expect(latest.Status.AgentStatus.Spiffe).To(BeNil())
		Expect(latest.Status.AgentStatus.KubeletVersion).To(HaveValue(Equal("v1.32.0")))
		Expect(patches).To(Equal(1))
	})

	It("leaves a lease held by another DPU alone", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, lease).WithStatusSubresource(dpu).Build()
		cfg := cfgWithClient(c)
		cfg.DPUUID = "other-uid"

		Expect(cfg.probeOnce(ctx, nil)).To(BeNil())

		Expect(getLease(c).Spec.RenewTime).To(BeNil())
		Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil())
	})

	It("reports a failure on the DPU once, and clears it after the next renewal", func() {
		dpu.Status.AgentStatus.Spiffe = &provisioningv1.SpiffeStatus{LastProbeTime: ptr.To(metav1.Now())}
		var patches int
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).
			WithInterceptorFuncs(countStatusPatches(&patches)).Build()
		cfg := cfgWithClient(c)

		reported := cfg.probeOnce(ctx, nil)
		reported = cfg.probeOnce(ctx, reported)
		spiffe := getDPU(c).Status.AgentStatus.Spiffe
		Expect(spiffe.LastProbeMessage).To(HaveValue(ContainSubstring("get lease")))
		Expect(spiffe.LastProbeTime).To(BeNil())
		Expect(patches).To(Equal(1), "an unchanged failure is not written again")

		Expect(c.Create(ctx, lease)).To(Succeed())
		cfg.probeOnce(ctx, reported)
		Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil())
		Expect(getLease(c).Spec.RenewTime).NotTo(BeNil())
	})

	It("does not report its failure on a DPU recreated with the same name", func() {
		dpu.UID = "recreated-uid"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).Build()
		cfg := cfgWithClient(c)

		cfg.probeOnce(ctx, nil)

		Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil())
	})

	It("truncates long probe messages to 256 chars", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(gctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*coordinationv1.Lease); ok {
						return apierrors.NewServiceUnavailable(strings.Repeat("x", 300))
					}
					return cl.Get(gctx, key, obj, opts...)
				},
			}).Build()

		cfgWithClient(c).probeOnce(ctx, nil)

		Expect(getDPU(c).Status.AgentStatus.Spiffe.LastProbeMessage).To(HaveValue(HaveLen(256)))
	})

	It("retries the renewal after a transient authorization failure", func() {
		deny := true
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, lease).WithStatusSubresource(dpu).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(uctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if deny {
						return apierrors.NewForbidden(schema.GroupResource{Group: coordinationv1.GroupName, Resource: "leases"},
							lease.Name, errors.New("token authorization has not propagated"))
					}
					return cl.Update(uctx, obj, opts...)
				},
			}).Build()
		cfg := cfgWithClient(c)

		reported := cfg.probeOnce(ctx, nil)
		Expect(getLease(c).Spec.RenewTime).To(BeNil())
		Expect(reported).To(HaveValue(ContainSubstring("renew lease")))

		deny = false
		cfg.probeOnce(ctx, reported)
		Expect(getLease(c).Spec.RenewTime).NotTo(BeNil())
		Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil())
	})

	DescribeTable("retries a denied status patch on the next probe",
		func(patchErr error) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
						return patchErr
					},
				}).Build()

			Expect(cfgWithClient(c).probeOnce(ctx, nil)).To(BeNil())
			Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil())
		},
		Entry("Forbidden", apierrors.NewForbidden(
			schema.GroupResource{Group: "provisioning.dpu.nvidia.com", Resource: "dpus"}, dpuName, errors.New("denied"))),
		Entry("Unauthorized", apierrors.NewUnauthorized("no token")),
	)

	It("writes nothing when the context is already canceled (shutdown)", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).Build()
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		Expect(cfgWithClient(c).probeOnce(canceledCtx, nil)).To(BeNil())

		Expect(getDPU(c).Status.AgentStatus.Spiffe).To(BeNil(), "a canceled probe must not stamp a failure status")
	})

	It("returns when the context is canceled", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, lease).WithStatusSubresource(dpu).Build()
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			Run(canceledCtx, cfgWithClient(c))
		}()

		Eventually(done, time.Second).Should(BeClosed())
	})

	It("returns short probe messages unchanged and trims surrounding space", func() {
		Expect(truncateProbeMessage("short")).To(Equal("short"))
		Expect(truncateProbeMessage("  x  ")).To(Equal("x"))
	})
})
