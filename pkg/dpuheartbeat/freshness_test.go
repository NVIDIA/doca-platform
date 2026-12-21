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

package dpuheartbeat

import (
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func leaseRenewedAt(t *metav1.MicroTime) *coordinationv1.Lease {
	return &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{RenewTime: t}}
}

func TestLeaseName(t *testing.T) {
	if got := LeaseName("dpu-1"); got != "dpu-agent-dpu-1" {
		t.Fatalf("LeaseName() = %q", got)
	}
}

func TestFreshness(t *testing.T) {
	now := time.Now()
	ttl := 90 * time.Second

	withinTTL := &metav1.MicroTime{Time: now.Add(-30 * time.Second)}
	atTTL := &metav1.MicroTime{Time: now.Add(-ttl)}
	overTTL := &metav1.MicroTime{Time: now.Add(-120 * time.Second)}
	futureWithinGuard := &metav1.MicroTime{Time: now.Add(skewGuard - time.Second)}
	futureBeyondGuard := &metav1.MicroTime{Time: now.Add(skewGuard + time.Second)}

	tests := []struct {
		name  string
		lease *coordinationv1.Lease
		ttl   time.Duration
		want  FreshnessState
	}{
		{name: "nil lease", lease: nil, ttl: ttl, want: NeverAttested},
		{name: "nil renewTime", lease: leaseRenewedAt(nil), ttl: ttl, want: NeverAttested},
		{name: "zero renewTime", lease: leaseRenewedAt(&metav1.MicroTime{}), ttl: ttl, want: NeverAttested},
		{name: "within ttl is Fresh", lease: leaseRenewedAt(withinTTL), ttl: ttl, want: Fresh},
		{name: "exact ttl boundary is Fresh (inclusive)", lease: leaseRenewedAt(atTTL), ttl: ttl, want: Fresh},
		{name: "older than ttl is Stale", lease: leaseRenewedAt(overTTL), ttl: ttl, want: Stale},
		{name: "future within skewGuard is Fresh", lease: leaseRenewedAt(futureWithinGuard), ttl: ttl, want: Fresh},
		{name: "future beyond skewGuard is Stale", lease: leaseRenewedAt(futureBeyondGuard), ttl: ttl, want: Stale},
		{name: "ttl == 0 with present timestamp is Stale", lease: leaseRenewedAt(withinTTL), ttl: 0, want: Stale},
		{name: "negative ttl with present timestamp is Stale", lease: leaseRenewedAt(withinTTL), ttl: -1 * time.Second, want: Stale},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Freshness(tt.lease, now, tt.ttl)
			if got != tt.want {
				t.Fatalf("Freshness() = %q, want %q", got, tt.want)
			}
		})
	}
}
