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

package plugin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvidia/doca-platform/pkg/ovsmodel"
	"github.com/nvidia/doca-platform/pkg/ovsutils"

	current "github.com/containernetworking/cni/pkg/types/100"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/ovn-org/libovsdb/ovsdb"
	"go.uber.org/mock/gomock"
)

var showAllCollisions = flag.Bool("show-all-collisions", false, "log every hash collision, not just the total")

// ---------- hashToOFPort tests ----------

// TestHashToOFPort_RangeIsValid verifies that hashToOFPort always returns a
// port number within the controller-owned range [minOFPort, maxOFPort] for
// realistic DPU interface names and edge cases.
func TestHashToOFPort_RangeIsValid(t *testing.T) {
	names := []string{
		// Physical ports
		"p0", "p1",
		// Host PF representors
		"pf0hpf", "pf1hpf",
		// VF representors
		"pf0vf0", "pf0vf1", "pf0vf15",
		// SF representors
		"en3f0pf0sf51", "en3f0pf0sf47", "en3f0pf0sf64",
		// Patch ports
		"pen3f0pf0sf51brsfc", "pen3f0pf0sf47brhbn", "pen3f0pf0sf64brhbn",
		// Edge cases
		"", "a",
	}
	for _, name := range names {
		port := hashToOFPort(name)
		if port < minOFPort || port > maxOFPort {
			t.Errorf("hashToOFPort(%q) = %d, want in [%d, %d]", name, port, minOFPort, maxOFPort)
		}
	}
}

// TestHashToOFPort_Deterministic ensures the hash is pure: the same interface
// name always maps to the same port number across repeated calls.
func TestHashToOFPort_Deterministic(t *testing.T) {
	name := "en3f0pf0sf51"
	first := hashToOFPort(name)
	for i := 0; i < 100; i++ {
		if got := hashToOFPort(name); got != first {
			t.Fatalf("hashToOFPort(%q) returned %d on iteration %d, expected %d", name, got, i, first)
		}
	}
}

// ---------- resolveSharedSFVlan tests ----------

// TestResolveSharedSFVlan_AnyName verifies that any interface name, BF4 ones
// included, always gets the same VLAN within [minSharedSFVlan, maxSharedSFVlan].
func TestResolveSharedSFVlan_AnyName(t *testing.T) {
	for _, name := range []string{"pf0vf10_if", "pf0hpf_if", "pf0vf10h", "b21c1pf0h", "b21c1pf0vf11h", "pf0dpu1_if", ""} {
		vlan := resolveSharedSFVlan(name, nil)
		if vlan < minSharedSFVlan || vlan > maxSharedSFVlan {
			t.Errorf("resolveSharedSFVlan(%q) = %d, want in [%d, %d]", name, vlan, minSharedSFVlan, maxSharedSFVlan)
		}
		if again := resolveSharedSFVlan(name, nil); again != vlan {
			t.Errorf("resolveSharedSFVlan(%q) = %d, then %d", name, vlan, again)
		}
	}
}

// TestResolveSharedSFVlan_SkipsUsed verifies that used VLANs are skipped, wrapping
// around to minSharedSFVlan, and that 0 is returned when every VLAN is used.
func TestResolveSharedSFVlan_SkipsUsed(t *testing.T) {
	name := "b21c1pf0vf11h"
	candidate := resolveSharedSFVlan(name, nil)

	used := map[uint]bool{}
	for vlan := candidate; vlan <= maxSharedSFVlan; vlan++ {
		used[vlan] = true
	}
	if got := resolveSharedSFVlan(name, used); got != minSharedSFVlan {
		t.Errorf("resolveSharedSFVlan with VLANs %d-%d used = %d, want %d", candidate, maxSharedSFVlan, got, minSharedSFVlan)
	}

	for vlan := minSharedSFVlan; vlan < candidate; vlan++ {
		used[vlan] = true
	}
	if got := resolveSharedSFVlan(name, used); got != 0 {
		t.Errorf("resolveSharedSFVlan with every VLAN used = %d, want 0", got)
	}
}

// ---------- resolveOFPort tests ----------

// TestResolveOFPort_NoCollision verifies that when no ports are in use,
// resolveOFPort returns the hash-derived candidate directly without probing.
func TestResolveOFPort_NoCollision(t *testing.T) {
	name := "en3f0pf0sf51"
	used := map[uint]bool{}
	port := resolveOFPort(name, used)
	expected := hashToOFPort(name)
	if port != expected {
		t.Errorf("resolveOFPort with empty used map: got %d, want hash candidate %d", port, expected)
	}
	if port < minOFPort || port > maxOFPort {
		t.Errorf("resolveOFPort returned %d, want in [%d, %d]", port, minOFPort, maxOFPort)
	}
}

// TestResolveOFPort_SkipsUsedCandidate verifies that when the hash candidate is
// already taken, resolveOFPort linear-probes forward and returns a free slot.
func TestResolveOFPort_SkipsUsedCandidate(t *testing.T) {
	name := "pen3f0pf0sf47brhbn"
	candidate := hashToOFPort(name)
	used := map[uint]bool{candidate: true}

	port := resolveOFPort(name, used)
	if port == candidate {
		t.Fatalf("resolveOFPort should not return the used candidate %d", candidate)
	}
	if port < minOFPort || port > maxOFPort {
		t.Errorf("resolveOFPort returned %d, want in [%d, %d]", port, minOFPort, maxOFPort)
	}
	if used[port] {
		t.Errorf("resolveOFPort returned %d which is already in the used set", port)
	}
}

// TestResolveOFPort_SkipsMultipleUsed verifies that linear probing correctly
// walks past a contiguous run of occupied slots (candidate + 10 consecutive
// probes blocked) and returns the first free slot after the run.
func TestResolveOFPort_SkipsMultipleUsed(t *testing.T) {
	name := "pen3f0pf0sf64brsfc"
	candidate := hashToOFPort(name)

	used := make(map[uint]bool)
	for i := uint(0); i <= 10; i++ {
		p := minOFPort + (candidate-minOFPort+i)%oFPortCount
		used[p] = true
	}

	port := resolveOFPort(name, used)
	if used[port] {
		t.Fatalf("resolveOFPort returned %d which is in the used set", port)
	}
	if port < minOFPort || port > maxOFPort {
		t.Errorf("resolveOFPort returned %d, want in [%d, %d]", port, minOFPort, maxOFPort)
	}
	expected := minOFPort + (candidate-minOFPort+11)%oFPortCount
	if port != expected {
		t.Errorf("resolveOFPort = %d, want %d (first free after 11 blocked slots)", port, expected)
	}
}

// TestResolveOFPort_WrapsAround verifies that when every port from the
// candidate up to maxOFPort is occupied, the probe wraps around to minOFPort
// and returns the first free slot at the beginning of the range.
func TestResolveOFPort_WrapsAround(t *testing.T) {
	name := "en3f0pf0sf64"
	candidate := hashToOFPort(name)

	used := make(map[uint]bool)
	for p := candidate; p <= maxOFPort; p++ {
		used[p] = true
	}

	port := resolveOFPort(name, used)
	if used[port] {
		t.Fatalf("resolveOFPort returned %d which is in the used set", port)
	}
	if port < minOFPort || port > maxOFPort {
		t.Errorf("resolveOFPort returned %d, want in [%d, %d]", port, minOFPort, maxOFPort)
	}
	if port != minOFPort {
		t.Errorf("resolveOFPort = %d, want %d (first slot after wrap)", port, minOFPort)
	}
}

// TestResolveOFPort_AllSlotsExhausted verifies that when every port in
// [minOFPort, maxOFPort] is occupied, resolveOFPort returns 0 as a sentinel.
// Callers treat 0 as "omit ofport_request" and let OVS auto-assign.
func TestResolveOFPort_AllSlotsExhausted(t *testing.T) {
	used := make(map[uint]bool)
	for p := minOFPort; p <= maxOFPort; p++ {
		used[p] = true
	}

	port := resolveOFPort("en3f0pf0sf51", used)
	if port != 0 {
		t.Errorf("resolveOFPort with all slots used: got %d, want 0 (sentinel)", port)
	}
}

// TestResolveOFPort_DifferentNamesGetDifferentPorts simulates sequential port
// allocation for multiple SF and patch interfaces on the same bridge. Each
// resolved port is added to the used set before the next resolve, mirroring
// real createPort/addPatchPort behavior. Verifies no two interfaces collide.
func TestResolveOFPort_DifferentNamesGetDifferentPorts(t *testing.T) {
	used := make(map[uint]bool)
	names := []string{
		"p0", "p1",
		"pf0hpf", "pf1hpf",
		"pf0vf0", "pf0vf3",
		"en3f0pf0sf47", "en3f0pf0sf51", "en3f0pf0sf64",
		"pen3f0pf0sf47brsfc", "pen3f0pf0sf51brhbn",
	}
	ports := make([]uint, len(names))

	for i, name := range names {
		port := resolveOFPort(name, used)
		if port == 0 {
			t.Fatalf("resolveOFPort(%q) returned sentinel 0 unexpectedly", name)
		}
		for j := 0; j < i; j++ {
			if ports[j] == port {
				t.Errorf("resolveOFPort(%q) = %d collides with resolveOFPort(%q) = %d",
					name, port, names[j], ports[j])
			}
		}
		ports[i] = port
		used[port] = true
	}
}

// TestResolveOFPort_TwoCollidingNames simulates two interfaces whose names
// hash to the same candidate port. The first call gets the candidate; the
// second call (same name, candidate now marked used) must linear-probe to
// candidate+1. This is the core collision-avoidance scenario the commit fixes.
func TestResolveOFPort_TwoCollidingNames(t *testing.T) {
	name := "en3f0pf0sf51"
	candidate := hashToOFPort(name)

	used := make(map[uint]bool)
	port1 := resolveOFPort(name, used)
	if port1 != candidate {
		t.Fatalf("expected first resolve to return candidate %d, got %d", candidate, port1)
	}
	used[port1] = true

	// Call again with the same name (same hash) while candidate is taken.
	port2 := resolveOFPort(name, used)
	if port2 == port1 {
		t.Fatalf("second resolve should not return the same port %d", port1)
	}
	if port2 < minOFPort || port2 > maxOFPort {
		t.Errorf("resolveOFPort returned %d, want in [%d, %d]", port2, minOFPort, maxOFPort)
	}
	expected := minOFPort + (candidate-minOFPort+1)%oFPortCount
	if port2 != expected {
		t.Errorf("resolveOFPort = %d, want %d (next linear probe)", port2, expected)
	}
}

// TestHashToOFPort_ReportCollisions enumerates valid DPU interface names for
// several deployment profiles and reports hash collisions from hashToOFPort.
//
// Port name ranges per profile:
//   - Physical ports:     p0–p1
//   - Host PF reps:       pf{0..maxPF}hpf
//   - VF reps:            pf{0..maxPF}vf{0..maxVFIndex}
//   - SF reps:            en3f{N}pf{N}sf{0..maxSFIndex}  (f and pf indices match the ECPF/port)
//   - Patch ports (SF):   pen3f{N}pf{N}sf{0..maxSFIndex}brsfc / brhbn
//
// Profiles:
//
//	Name                 | maxPF | ECPFs with VFs/SFs | VFs/ECPF | SFs/ECPF | Total names
//	---------------------+-------+--------------------+----------+----------+------------
//	DPFFlavor            |   1   |       ECPF0        |   0–46   |   0–20   |        115
//	DPFFlavorExtended    |   1   |    ECPF0–ECPF1     |  0–125   |  0–110   |        922
//	AllPorts             |   3   |    ECPF0–ECPF3     |  0–511   |  0–1025  |     14,366
//
// Sample names generated for each port type:
//
//	Port type   | DPFFlavor                   | DPFFlavorExtended            | AllPorts
//	------------+-----------------------------+------------------------------+------------------------------------
//	Physical    | p0, p1                      | p0, p1                       | p0, p1
//	Host PF rep | pf0hpf, pf1hpf              | pf0hpf, pf1hpf               | pf0hpf … pf3hpf
//	VF rep      | pf0vf0 … pf0vf46            | pf0vf0 … pf0vf125, pf1vf0 … pf1vf125 | pf0vf0 … pf0vf511 … pf3vf0 … pf3vf511
//	SF rep      | en3f0pf0sf0 … sf20          | en3f0pf0sf0 … sf110, en3f1pf1sf0 … sf110 | en3f0pf0sf0 … sf1025 … en3f3pf3sf0 … sf1025
//	Patch brsfc | pen3f0pf0sf0brsfc … sf20    | pen3f0pf0sf0brsfc … sf110, pen3f1pf1sf0brsfc … sf110 | pen3f0pf0sf0brsfc … sf1025
//	Patch brhbn | pen3f0pf0sf0brhbn … sf20    | pen3f0pf0sf0brhbn … sf110, pen3f1pf1sf0brhbn … sf110 | pen3f0pf0sf0brhbn … sf1025
//
// Observed results (oFPortCount=32512, range 32768–65279):
//
//	Name                 | Names | Collisions | Unique ofports | Collision rate
//	---------------------+-------+------------+----------------+---------------
//	DPFFlavor            |   114 |          0 |            114 |          0.0%
//	DPFFlavorExtended    |   922 |         12 |            910 |          1.3%
//	AllPorts             |14,366 |      2,857 |         11,509 |         19.9%
//
// DPFFlavorExtended collisions (12):
//
//	Name A                    | Name B                   | ofport
//	--------------------------+--------------------------+-------
//	pf1vf50                   | pf1vf25                  | 58887
//	pf1vf51                   | pf1vf24                  | 57460
//	pf1vf52                   | pf1vf27                  | 61741
//	pf1vf53                   | pf1vf26                  | 60314
//	pf1vf88                   | pf1vf35                  | 47082
//	pf1vf89                   | pf1vf34                  | 48509
//	pen3f0pf0sf73brhbn        | pen3f0pf0sf17brsfc       | 60920
//	en3f0pf0sf88              | en3f0pf0sf13             | 52688
//	pen3f1pf1sf26brsfc        | pf0vf41                  | 51522
//	pen3f1pf1sf28brhbn        | pf0vf12                  | 32814
//	pen3f1pf1sf42brsfc        | pf0vf87                  | 54716
//	en3f1pf1sf109             | pen3f1pf1sf42brhbn       | 61110
//
// Usage:
//
//	go test -v -run TestHashToOFPort_ReportCollisions
//	go test -v -run TestHashToOFPort_ReportCollisions/DPFFlavor
//	go test -v -run TestHashToOFPort_ReportCollisions -args -show-all-collisions
func TestHashToOFPort_ReportCollisions(t *testing.T) {
	tests := []struct {
		name       string
		maxPF      int // host PF representors: pf{0..maxPF}hpf
		maxECPF    int // ECPFs that carry VFs and SFs: 0..maxECPF
		maxVFIndex int
		maxSFIndex int
	}{
		{"DPFFlavor", 1, 0, 46, 20},
		{"DPFFlavorExtended", 1, 1, 125, 110},
		{"AllPorts", 3, 3, 511, 1025},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var names []string

			// Physical ports
			for i := 0; i <= 1; i++ {
				names = append(names, fmt.Sprintf("p%d", i))
			}
			// Host PF representors
			for pf := 0; pf <= tc.maxPF; pf++ {
				names = append(names, fmt.Sprintf("pf%dhpf", pf))
			}
			// VF representors (only on ECPFs 0..maxECPF)
			for pf := 0; pf <= tc.maxECPF; pf++ {
				for vf := 0; vf <= tc.maxVFIndex; vf++ {
					names = append(names, fmt.Sprintf("pf%dvf%d", pf, vf))
				}
			}
			// SF representors + patch ports (f index matches pf index per ECPF)
			for pf := 0; pf <= tc.maxECPF; pf++ {
				for sf := 0; sf <= tc.maxSFIndex; sf++ {
					sfName := fmt.Sprintf("en3f%dpf%dsf%d", pf, pf, sf)
					names = append(names, sfName)
					names = append(names, fmt.Sprintf("p%sbrsfc", sfName))
					names = append(names, fmt.Sprintf("p%sbrhbn", sfName))
				}
			}

			t.Logf("generated %d interface names across oFPortCount=%d slots", len(names), oFPortCount)

			seen := make(map[uint]string, len(names))
			collisions := 0

			for _, name := range names {
				port := hashToOFPort(name)
				if prev, exists := seen[port]; exists {
					collisions++
					if *showAllCollisions {
						t.Logf("collision: hashToOFPort(%q) == hashToOFPort(%q) == %d", name, prev, port)
					}
				} else {
					seen[port] = name
				}
			}

			t.Logf("%d hash collisions detected out of %d names (%d unique ofports in range %d–%d)",
				collisions, len(names), len(seen), minOFPort, maxOFPort)
		})
	}
}

// TestResolveOFPort_ManySubfunctions allocates ports for a realistic bridge
// containing physical ports (p0, p1), host PF representors (pf0hpf, pf1hpf),
// VF representors (pf0vfNN), SF representors (en3f0pf0sfNN), and their
// corresponding patch ports (pen3f0pf0sfNNbrsfc, pen3f0pf0sfNNbrhbn).
// Verifies zero collisions across the full set.
func TestResolveOFPort_ManySubfunctions(t *testing.T) {
	used := make(map[uint]bool)
	allocated := make(map[string]uint)

	allocate := func(name string) {
		t.Helper()
		port := resolveOFPort(name, used)
		if port == 0 {
			t.Fatalf("resolveOFPort(%q) returned sentinel 0 with %d ports used", name, len(used))
		}
		if used[port] {
			t.Fatalf("resolveOFPort(%q) = %d collides with a previously allocated port", name, port)
		}
		used[port] = true
		allocated[name] = port
	}

	// Physical ports and host PF representors
	allocate("p0")
	allocate("p1")
	allocate("pf0hpf")
	allocate("pf1hpf")

	// VF representors
	for vf := 0; vf < 16; vf++ {
		allocate(fmt.Sprintf("pf0vf%d", vf))
	}

	// SF representors + patch ports
	for sf := 0; sf < 64; sf++ {
		allocate(fmt.Sprintf("en3f0pf0sf%d", sf))
		allocate(fmt.Sprintf("pen3f0pf0sf%dbrsfc", sf))
		allocate(fmt.Sprintf("pen3f0pf0sf%dbrhbn", sf))
	}

	expectedCount := 4 + 16 + 64*3 // p0,p1,pf0hpf,pf1hpf + 16 VFs + 64*(sf+brsfc+brhbn)
	if len(used) != expectedCount {
		t.Errorf("expected %d unique ports, got %d", expectedCount, len(used))
	}
}

// Ginkgo specs for OVS helpers that need mocked ovsutils.API behavior.
// transactExpect builds an EXPECT().Transact() with ctx + opCount gomock.Any
// matchers, sidestepping the per-arg verbosity of variadic gomock matchers.
//
// Op payloads are matched as gomock.Any. Shape assertions on what the
// production helpers send live on the api.AddPort side where they actually
// have value.
func transactExpect(mockAPI *ovsutils.MockAPI, opCount int) *gomock.Call {
	opMatchers := make([]any, opCount)
	for i := range opMatchers {
		opMatchers[i] = gomock.Any()
	}
	return mockAPI.EXPECT().Transact(gomock.Any(), opMatchers...)
}

var _ = Describe("OVS helpers", func() {
	var (
		ctx      context.Context
		mockCtrl *gomock.Controller
		mockAPI  *ovsutils.MockAPI
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockCtrl = gomock.NewController(GinkgoT())
		mockAPI = ovsutils.NewMockAPI(mockCtrl)
	})

	AfterEach(func() { mockCtrl.Finish() })

	Describe("getOvsPortForContIface", func() {
		It("returns the port name when found", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Rows: []ovsdb.Row{{"name": "p0"}}}}, nil)

			name, found, err := getOvsPortForContIface(ctx, mockAPI, "eth0", "/proc/1/ns/net")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(name).To(Equal("p0"))
		})

		It("returns (\"\", false, nil) when the port is absent", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil)

			name, found, err := getOvsPortForContIface(ctx, mockAPI, "eth0", "/proc/1/ns/net")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
			Expect(name).To(BeEmpty())
		})

		It("propagates op-level errors", func() {
			transactExpect(mockAPI, 1).
				Return([]ovsdb.OperationResult{{Error: "permission denied", Details: ""}}, nil)

			_, found, err := getOvsPortForContIface(ctx, mockAPI, "eth0", "/proc/1/ns/net")
			Expect(err).To(MatchError(ContainSubstring("permission denied")))
			Expect(found).To(BeFalse())
		})
	})

	Describe("getUsedOFPorts", func() {
		// Prefers ofport over ofport_request and ignores non-positive ofport values
		// ("interface still being configured").
		It("prefers ofport, falls back to ofport_request, and ignores zero/negative values", func() {
			rows := []ovsdb.Row{
				{"ofport": float64(40000), "ofport_request": float64(32800)}, // ofport wins
				{"ofport": float64(-1), "ofport_request": float64(32801)},    // negative ofport -> use request
				{"ofport": float64(40002)},                                   // only ofport
				{"ofport_request": float64(32803)},                           // only request
				{"ofport": float64(0), "ofport_request": float64(0)},         // both invalid, skip
			}
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Rows: rows}}, nil)

			used, err := getUsedOFPorts(ctx, mockAPI)
			Expect(err).NotTo(HaveOccurred())
			Expect(used).To(HaveKey(uint(40000)))
			Expect(used).NotTo(HaveKey(uint(32800)))
			Expect(used).To(HaveKey(uint(32801)))
			Expect(used).To(HaveKey(uint(40002)))
			Expect(used).To(HaveKey(uint(32803)))
			Expect(used).To(HaveLen(4))
		})

		It("returns an empty set when no rows are present", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil)

			used, err := getUsedOFPorts(ctx, mockAPI)
			Expect(err).NotTo(HaveOccurred())
			Expect(used).To(BeEmpty())
		})

		It("propagates op-level errors", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Error: "denied", Details: ""}}, nil)

			_, err := getUsedOFPorts(ctx, mockAPI)
			Expect(err).To(MatchError(ContainSubstring("denied")))
		})
	})

	Describe("createPort", func() {
		iface := &current.Interface{Name: "eth0", Mac: "aa:bb:cc:dd:ee:ff"}

		It("delegates to api.AddPort when ofport_request is explicit", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
					Expect(cfg.Name).To(Equal("p0"))
					Expect(cfg.BridgeName).To(Equal("br-test"))
					Expect(cfg.OFPortRequest).NotTo(BeNil())
					Expect(*cfg.OFPortRequest).To(Equal(40000))
					Expect(cfg.WaitForOFPortFree).To(BeTrue())
					Expect(cfg.MTU).NotTo(BeNil())
					Expect(*cfg.MTU).To(Equal(1500))
					Expect(cfg.Tag).NotTo(BeNil())
					Expect(*cfg.Tag).To(Equal(100))
					Expect(cfg.Trunks).To(BeNil())
					Expect(cfg.PortExternalIDs).To(HaveKeyWithValue("owner", ovsPortOwner))
					Expect(cfg.PortExternalIDs).To(HaveKeyWithValue("contIface", "eth0"))
					Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue("iface-id", "ovn-port"))
					Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue(ovsutils.DPFIDKey, "dpf-1"))
					Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue("iface-mac", iface.Mac))
					return nil
				})

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 40000, 100, nil, "access", 1500, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})

		It("resolves ofport_request via getUsedOFPorts when caller passes 0", func() {
			// Empty used-set, resolveOFPort returns the hash candidate directly,
			// pin it so the contract catches a regression in the hash mapping.
			wantOFPort := int(hashToOFPort("p0"))
			gomock.InOrder(
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
						Expect(cfg.OFPortRequest).NotTo(BeNil())
						Expect(*cfg.OFPortRequest).To(Equal(wantOFPort))
						Expect(cfg.WaitForOFPortFree).To(BeTrue())
						return nil
					}),
			)

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 0, 0, nil, "access", 1500, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})

		It("populates Trunks (not Tag) when portType is trunk", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
					Expect(cfg.Tag).To(BeNil())
					Expect(cfg.Trunks).To(Equal([]int{10, 20}))
					Expect(cfg.VLANMode).NotTo(BeNil())
					Expect(*cfg.VLANMode).To(Equal(ovsmodel.PortVLANMode("trunk")))
					return nil
				})

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 40000, 0, []uint{10, 20}, "trunk", 1500, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})

		It("propagates getUsedOFPorts errors before reaching AddPort", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Error: "denied", Details: ""}}, nil)

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 0, 0, nil, "access", 1500, "", "pod-uid")
			Expect(err).To(MatchError(ContainSubstring("query used ofports")))
		})

		It("propagates AddPort errors", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(errors.New("duplicate"))

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 40000, 0, nil, "access", 1500, "", "pod-uid")
			Expect(err).To(MatchError(ContainSubstring("duplicate")))
		})

		It("omits mtu_request when mtu is below the CRD minimum", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
					Expect(cfg.MTU).To(BeNil())
					return nil
				})

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 40000, 0, nil, "access", 1279, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})

		It("sets mtu_request when mtu is the CRD minimum", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
					Expect(cfg.MTU).NotTo(BeNil())
					Expect(*cfg.MTU).To(Equal(1280))
					return nil
				})

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "ovn-port",
				"dpf-1", iface, 40000, 0, nil, "access", 1280, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})

		It("omits iface-id/dpf-id/iface-mac when no OVN metadata is supplied", func() {
			mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
					Expect(cfg.InterfaceExternalIDs).To(BeNil())
					return nil
				})

			err := createPort(ctx, mockAPI, "br-test", "p0", "/proc/1/ns/net", "",
				"", iface, 40000, 0, nil, "access", 1500, "", "pod-uid")
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("cleanupStaleHbn", func() {
		It("returns nil when no stale HBN interfaces exist", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil)

			Expect(cleanupStaleHbn(ctx, mockAPI, "eth0")).To(Succeed())
		})

		It("deletes each stale interface from br-hbn", func() {
			rows := []ovsdb.Row{
				{"name": "pen3f0pf0sf1brhbn"},
				{"name": "pen3f0pf0sf2brhbn"},
			}
			gomock.InOrder(
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Rows: rows}}, nil),
				mockAPI.EXPECT().DelPortByName(gomock.Any(), hbnBridge, "pen3f0pf0sf1brhbn", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				mockAPI.EXPECT().DelPortByName(gomock.Any(), hbnBridge, "pen3f0pf0sf2brhbn", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
			)

			Expect(cleanupStaleHbn(ctx, mockAPI, "eth0")).To(Succeed())
		})

		It("returns error when the lookup fails", func() {
			transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Error: "read denied", Details: ""}}, nil)

			err := cleanupStaleHbn(ctx, mockAPI, "eth0")
			Expect(err).To(MatchError(ContainSubstring("read denied")))
		})

		It("propagates DelPortByName errors", func() {
			gomock.InOrder(
				transactExpect(mockAPI, 1).
					Return([]ovsdb.OperationResult{{Rows: []ovsdb.Row{{"name": "pen3f0pf0sf1brhbn"}}}}, nil),
				mockAPI.EXPECT().DelPortByName(gomock.Any(), hbnBridge, "pen3f0pf0sf1brhbn", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).
					Return(errors.New("port busy")),
			)

			err := cleanupStaleHbn(ctx, mockAPI, "eth0")
			Expect(err).To(MatchError(ContainSubstring("port busy")))
		})
	})

	Describe("cleanupStaleSfc", func() {
		// Same shape as cleanupStaleHbn, just pin the br-sfc + dpf-id wiring.
		It("deletes each stale interface from br-sfc", func() {
			gomock.InOrder(
				transactExpect(mockAPI, 1).
					Return([]ovsdb.OperationResult{{Rows: []ovsdb.Row{{"name": "p0"}}}}, nil),
				mockAPI.EXPECT().DelPortByName(gomock.Any(), sfcBridge, "p0", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
			)

			Expect(cleanupStaleSfc(ctx, mockAPI, "eth0")).To(Succeed())
		})
	})

	Describe("cleanupStaleBridgePorts", func() {
		const (
			targetBr  = "br-dhcp-r0swp0"
			uuidOne   = "1b0e0e2a-0001-4000-8000-000000000001"
			uuidTwo   = "1b0e0e2a-0002-4000-8000-000000000002"
			uuidOther = "1b0e0e2a-0003-4000-8000-000000000003"
			contIface = "net1"
			podUid    = "95b22530-a6c8-46dc-97fa-f8c5c01b4dd6"
		)

		var liveNetns, goneNetns string

		BeforeEach(func() {
			liveNetns = GinkgoT().TempDir()
			goneNetns = filepath.Join(liveNetns, "missing")
		})

		bridgeExpect := func(portUUIDs ...string) *gomock.Call {
			return mockAPI.EXPECT().GetBridgeWithName(gomock.Any(), targetBr).
				Return(&ovsmodel.Bridge{
					Name:  targetBr,
					Ports: portUUIDs,
				}, nil)
		}

		portRow := func(portUUID, name, netns string) ovsdb.Row {
			return ovsdb.Row{
				"_uuid": ovsdb.UUID{GoUUID: portUUID},
				"name":  name,
				"external_ids": mustOvsMap(map[string]string{
					"contIface":  contIface,
					"contNetns":  netns,
					"contPodUid": podUid,
					"owner":      ovsPortOwner,
				}),
			}
		}

		delExpect := func(portUUID string) *gomock.Call {
			return mockAPI.EXPECT().DelPortByUUID(gomock.Any(), targetBr, portUUID,
				&ovsutils.DelPortOpt{Owner: ovsPortOwner})
		}

		sweep := func() error {
			return cleanupStaleBridgePorts(ctx, mockAPI, targetBr)
		}

		It("returns nil when the bridge has no plugin-owned ports", func() {
			gomock.InOrder(
				bridgeExpect(),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("removes a stale port on the target bridge", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{portRow(uuidOne, "B21pf0sf10", goneNetns)}},
				}, nil),
				delExpect(uuidOne).Return(nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("removes every stale port on the bridge", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne, uuidTwo),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{
						portRow(uuidOne, "B21pf0sf2", goneNetns),
						portRow(uuidTwo, "B21pf0sf10", goneNetns),
					}},
				}, nil),
				delExpect(uuidOne).Return(nil),
				delExpect(uuidTwo).Return(nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("accepts a bare string _uuid column", func() {
			row := portRow(uuidOne, "B21pf0sf10", goneNetns)
			row["_uuid"] = uuidOne
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Rows: []ovsdb.Row{row}}}, nil),
				delExpect(uuidOne).Return(nil),
			)

			Expect(sweep()).To(Succeed())
		})

		// The keeps below rely on mockCtrl.Finish() to catch an unexpected DelPortByName.
		It("keeps a stale port that is on another bridge", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{portRow(uuidOther, "B21pf0sf10", goneNetns)}},
				}, nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("keeps a port whose netns still exists", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{portRow(uuidOne, "B21pf0sf10", liveNetns)}},
				}, nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("keeps a port with no recorded netns", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{portRow(uuidOne, "B21pf0sf10", "")}},
				}, nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("skips rows without a name", func() {
			row := portRow(uuidOne, "", goneNetns)
			delete(row, "name")
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Rows: []ovsdb.Row{row}}}, nil),
			)

			Expect(sweep()).To(Succeed())
		})

		It("returns error when the bridge lookup fails", func() {
			errNoBridge := errors.New("no bridge")
			mockAPI.EXPECT().GetBridgeWithName(gomock.Any(), targetBr).Return(nil, errNoBridge)

			Expect(sweep()).To(MatchError(errNoBridge))
		})

		It("returns error when the port lookup fails", func() {
			errReadDenied := errors.New("read denied")
			gomock.InOrder(
				bridgeExpect(uuidOne),
				transactExpect(mockAPI, 1).Return(nil, errReadDenied),
			)

			Expect(sweep()).To(MatchError(errReadDenied))
		})

		It("keeps sweeping after a DelPortByName failure", func() {
			gomock.InOrder(
				bridgeExpect(uuidOne, uuidTwo),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{
					{Rows: []ovsdb.Row{
						portRow(uuidOne, "B21pf0sf2", goneNetns),
						portRow(uuidTwo, "B21pf0sf10", goneNetns),
					}},
				}, nil),
				delExpect(uuidOne).Return(errors.New("port busy")),
				delExpect(uuidTwo).Return(nil),
			)

			Expect(sweep()).To(Succeed())
		})
	})

	Describe("addPatchPort", func() {
		// Each call: DelPortByName (refresh stale external_ids) + Transact (getUsedOFPorts) + AddPort.

		It("writes SFC-side external_ids for a non-brhbn patch port", func() {
			gomock.InOrder(
				mockAPI.EXPECT().DelPortByName(gomock.Any(), "br-sfc", "peth0brsfc", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
						Expect(cfg.Name).To(Equal("peth0brsfc"))
						Expect(cfg.BridgeName).To(Equal("br-sfc"))
						Expect(cfg.InterfaceType).To(Equal("patch"))
						Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", "peth0brhbn"))
						Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue("iface-id", "eth0"))
						Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue(ovsutils.DPFIDKey, "container-iface"))
						Expect(cfg.InterfaceExternalIDs).To(HaveKey("iface-mac"))
						Expect(cfg.PortExternalIDs).To(HaveKeyWithValue("owner", ovsPortOwner))
						return nil
					}),
			)

			err := addPatchPort(ctx, mockAPI, "br-sfc", "peth0brsfc", "peth0brhbn", "eth0", "container-iface")
			Expect(err).NotTo(HaveOccurred())
		})

		It("writes HBN-side external_ids (hbn_rep_ofport/hbn_netdev) for a *brhbn patch port", func() {
			gomock.InOrder(
				mockAPI.EXPECT().DelPortByName(gomock.Any(), "br-hbn", "peth0brhbn", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
						Expect(cfg.Name).To(Equal("peth0brhbn"))
						Expect(cfg.BridgeName).To(Equal("br-hbn"))
						Expect(cfg.InterfaceType).To(Equal("patch"))
						Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", "peth0brsfc"))
						Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue("hbn_rep_ofport", "eth0"))
						Expect(cfg.InterfaceExternalIDs).To(HaveKeyWithValue("hbn_netdev", "container-iface"))
						Expect(cfg.InterfaceExternalIDs).NotTo(HaveKey("iface-id"))
						Expect(cfg.InterfaceExternalIDs).NotTo(HaveKey("iface-mac"))
						return nil
					}),
			)

			err := addPatchPort(ctx, mockAPI, "br-hbn", "peth0brhbn", "peth0brsfc", "eth0", "container-iface")
			Expect(err).NotTo(HaveOccurred())
		})

		It("propagates DelPortByName errors before querying ofports", func() {
			mockAPI.EXPECT().DelPortByName(gomock.Any(), "br-sfc", "peth0brsfc", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).
				Return(errors.New("port busy"))

			err := addPatchPort(ctx, mockAPI, "br-sfc", "peth0brsfc", "peth0brhbn", "eth0", "container-iface")
			Expect(err).To(MatchError(ContainSubstring("delete stale patch port peth0brsfc")))
			Expect(err).To(MatchError(ContainSubstring("port busy")))
		})

		It("propagates getUsedOFPorts errors before reaching AddPort", func() {
			gomock.InOrder(
				mockAPI.EXPECT().DelPortByName(gomock.Any(), "br-sfc", "peth0brsfc", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{Error: "read denied", Details: ""}}, nil),
			)

			err := addPatchPort(ctx, mockAPI, "br-sfc", "peth0brsfc", "peth0brhbn", "eth0", "container-iface")
			Expect(err).To(MatchError(ContainSubstring("query used ofports")))
		})

		It("propagates AddPort errors", func() {
			gomock.InOrder(
				mockAPI.EXPECT().DelPortByName(gomock.Any(), "br-sfc", "peth0brsfc", &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(errors.New("duplicate")),
			)

			err := addPatchPort(ctx, mockAPI, "br-sfc", "peth0brsfc", "peth0brhbn", "eth0", "container-iface")
			Expect(err).To(MatchError(ContainSubstring("duplicate")))
		})

	})

	Describe("createPatch", func() {
		// addPatchPort is exercised in depth above. These tests just pin the
		// orchestration: peer A gets {brA, portA, peer=portB}, peer B gets
		// {brB, portB, peer=portA}, with each invocation issuing the
		// DelPortByName + Transact + AddPort triple.
		intfName, contIfaceName, brA, brB := "eth0", "container-iface", "br-sfc", "br-hbn"
		portOnBrA := patchPortName(intfName, brA)
		portOnBrB := patchPortName(intfName, brB)

		It("invokes addPatchPort once per bridge with the right peer wiring", func() {
			gomock.InOrder(
				// Peer A on brA, peer = portOnBrB.
				mockAPI.EXPECT().DelPortByName(gomock.Any(), brA, portOnBrA, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
						Expect(cfg.BridgeName).To(Equal(brA))
						Expect(cfg.Name).To(Equal(portOnBrA))
						Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", portOnBrB))
						return nil
					}),
				// Peer B on brB, peer = portOnBrA.
				mockAPI.EXPECT().DelPortByName(gomock.Any(), brB, portOnBrB, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
				transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
				mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
						Expect(cfg.BridgeName).To(Equal(brB))
						Expect(cfg.Name).To(Equal(portOnBrB))
						Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", portOnBrA))
						return nil
					}),
			)

			Expect(createPatch(ctx, mockAPI, intfName, contIfaceName, brA, brB)).To(Succeed())
		})

		It("short-circuits when the first peer fails", func() {
			mockAPI.EXPECT().DelPortByName(gomock.Any(), brA, portOnBrA, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).
				Return(errors.New("port busy"))
			// No further calls on the second peer.

			err := createPatch(ctx, mockAPI, intfName, contIfaceName, brA, brB)
			Expect(err).To(MatchError(ContainSubstring("port busy")))
		})
	})

	Describe("shared SF VLANs", func() {
		const (
			podDpfID    = "dpf-operator-system/doca-hbn-4k2xv"
			podUID      = "6f1c2c1e-0000-4000-8000-000000000001"
			contNetns   = "/var/run/netns/cni-6f1c2c1e"
			sharedSF    = "hbn_shared"
			representor = "en3f0pf0sf5"
			contIface   = "pf0vf10_if"
			hbnPortUUID = "aaaaaaaa-0000-4000-8000-000000000001"
			sfcPortUUID = "aaaaaaaa-0000-4000-8000-000000000002"
			hbnIfUUID   = "bbbbbbbb-0000-4000-8000-000000000001"
			sfcIfUUID   = "bbbbbbbb-0000-4000-8000-000000000002"
		)
		portOnHbn := patchPortName(contIface, hbnBridge)
		portOnSfc := patchPortName(contIface, sfcBridge)
		owner := map[string]string{"owner": ovsPortOwner, "contIface": contIface, "contNetns": contNetns}

		ownedPort := func(name, portUUID, ifaceUUID string) ovsdb.Row {
			return ovsdb.Row{
				"_uuid":      ovsdb.UUID{GoUUID: portUUID},
				"name":       name,
				"interfaces": ovsdb.UUID{GoUUID: ifaceUUID},
			}
		}

		expectOwnedPorts := func(rows ...ovsdb.Row) *gomock.Call {
			return mockAPI.EXPECT().Transact(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
					Expect(ops).To(HaveLen(1))
					Expect(ops[0].Op).To(Equal(ovsdb.OperationSelect))
					Expect(ops[0].Table).To(Equal("Port"))
					Expect(ops[0].Where).To(Equal([]ovsdb.Condition{
						ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(owner)),
					}))
					return []ovsdb.OperationResult{{Rows: rows}}, nil
				})
		}

		vlanPort := func(name, vlan string) ovsdb.Row {
			return ovsdb.Row{
				"name":         name,
				"external_ids": mustOvsMap(map[string]string{"hbn_rep_ofport": representor, "hbn_rep_vlan": vlan}),
			}
		}

		expectSharedSFVlans := func(rows ...ovsdb.Row) *gomock.Call {
			return mockAPI.EXPECT().Transact(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
					Expect(ops).To(HaveLen(1))
					Expect(ops[0].Op).To(Equal(ovsdb.OperationSelect))
					Expect(ops[0].Table).To(Equal("Interface"))
					Expect(ops[0].Where).To(Equal([]ovsdb.Condition{
						ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(map[string]string{"hbn_rep_ofport": representor})),
					}))
					return []ovsdb.OperationResult{{Rows: rows}}, nil
				})
		}

		expectDeleteByUUID := func(ports, ifaces []string) *gomock.Call {
			return mockAPI.EXPECT().Transact(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
					var unlinked, deletedPorts, deletedIfaces []string
					for _, op := range ops {
						switch {
						case op.Op == ovsdb.OperationMutate && op.Table == "Bridge":
							unlinked = append(unlinked, op.Mutations[0].Value.(ovsdb.OvsSet).GoSet[0].(ovsdb.UUID).GoUUID)
						case op.Op == ovsdb.OperationDelete && op.Table == "Port":
							deletedPorts = append(deletedPorts, op.Where[0].Value.(ovsdb.UUID).GoUUID)
						case op.Op == ovsdb.OperationDelete && op.Table == "Interface":
							deletedIfaces = append(deletedIfaces, op.Where[0].Value.(ovsdb.UUID).GoUUID)
						default:
							Fail("unexpected " + op.Op + " on " + op.Table)
						}
					}
					Expect(unlinked).To(ConsistOf(ports))
					Expect(deletedPorts).To(ConsistOf(ports))
					Expect(deletedIfaces).To(ConsistOf(ifaces))
					return make([]ovsdb.OperationResult, len(ops)), nil
				})
		}

		Describe("attachSharedSFVlan", func() {
			It("wires a patch pair named after the interface, owned by the attachment, on a free VLAN", func() {
				taken := resolveSharedSFVlan(contIface, nil)
				vlan := fmt.Sprint(resolveSharedSFVlan(contIface, map[uint]bool{taken: true}))
				portExtIDs := map[string]string{
					"owner":      ovsPortOwner,
					"contIface":  contIface,
					"contNetns":  contNetns,
					"contPodUid": podUID,
				}
				gomock.InOrder(
					mockAPI.EXPECT().GetIfaceWithExternalIDs(gomock.Any(),
						map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF}).
						Return(&ovsmodel.Interface{Name: representor}, nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					expectSharedSFVlans(vlanPort("ppf1vf10_ifbrhbn", fmt.Sprint(taken))),
					mockAPI.EXPECT().DelPortByName(gomock.Any(), hbnBridge, portOnHbn, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
							Expect(cfg.BridgeName).To(Equal(hbnBridge))
							Expect(cfg.Name).To(Equal("ppf0vf10_ifbrhbn"))
							Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", portOnSfc))
							Expect(cfg.InterfaceExternalIDs).To(Equal(map[string]string{
								"hbn_rep_ofport": representor, "hbn_netdev": contIface, "hbn_rep_vlan": vlan, "hbn_mtu": "1500",
							}))
							Expect(cfg.PortExternalIDs).To(Equal(portExtIDs))
							Expect(cfg.OFPortRequest).NotTo(BeNil())
							return nil
						}),
					mockAPI.EXPECT().DelPortByName(gomock.Any(), sfcBridge, portOnSfc, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, cfg ovsutils.PortConfig) error {
							Expect(cfg.BridgeName).To(Equal(sfcBridge))
							Expect(cfg.Name).To(Equal("ppf0vf10_ifbrsfc"))
							Expect(cfg.InterfaceOptions).To(HaveKeyWithValue("peer", portOnHbn))
							Expect(cfg.InterfaceExternalIDs).To(Equal(map[string]string{
								"iface-id": contIface, ovsutils.DPFIDKey: podDpfID + "/" + contIface, "iface-mac": "",
							}))
							Expect(cfg.PortExternalIDs).To(Equal(portExtIDs))
							return nil
						}),
				)

				Expect(attachSharedSFVlan(ctx, mockAPI, podDpfID, podUID, contNetns, contIface, sharedSF, 1500)).To(Succeed())
			})

			It("asks for the shared SF to be attached first when its representor is not there yet", func() {
				mockAPI.EXPECT().GetIfaceWithExternalIDs(gomock.Any(),
					map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF}).
					Return(nil, ovsutils.ErrIfaceNotFound)

				err := attachSharedSFVlan(ctx, mockAPI, podDpfID, podUID, contNetns, contIface, sharedSF, 1500)
				Expect(err).To(MatchError(ContainSubstring("shared SF hbn_shared, which must be attached before pf0vf10_if")))
			})

			It("removes the br-hbn patch by UUID when the br-sfc patch fails", func() {
				gomock.InOrder(
					mockAPI.EXPECT().GetIfaceWithExternalIDs(gomock.Any(),
						map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF}).
						Return(&ovsmodel.Interface{Name: representor}, nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					expectSharedSFVlans(),
					mockAPI.EXPECT().DelPortByName(gomock.Any(), hbnBridge, portOnHbn, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).Return(nil),
					transactExpect(mockAPI, 1).Return([]ovsdb.OperationResult{{}}, nil),
					mockAPI.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil),
					mockAPI.EXPECT().DelPortByName(gomock.Any(), sfcBridge, portOnSfc, &ovsutils.DelPortOpt{Owner: ovsPortOwner}).
						Return(errors.New("ovsdb unavailable")),
					expectOwnedPorts(ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID)),
					expectDeleteByUUID([]string{hbnPortUUID}, []string{hbnIfUUID}),
				)

				err := attachSharedSFVlan(ctx, mockAPI, podDpfID, podUID, contNetns, contIface, sharedSF, 0)
				Expect(err).To(MatchError(ContainSubstring("ovsdb unavailable")))
			})
		})

		Describe("detachSharedSFVlan", func() {
			It("deletes the ports it owns by UUID in one transaction, so ports recreated meanwhile survive", func() {
				gomock.InOrder(
					expectOwnedPorts(
						ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID),
						ownedPort(portOnSfc, sfcPortUUID, sfcIfUUID),
						ownedPort("pen3f0pf0sf5brhbn", "cccccccc-0000-4000-8000-000000000001", "dddddddd-0000-4000-8000-000000000001"),
					),
					expectDeleteByUUID([]string{hbnPortUUID, sfcPortUUID}, []string{hbnIfUUID, sfcIfUUID}),
				)

				Expect(detachSharedSFVlan(ctx, mockAPI, contIface, contNetns)).To(Succeed())
			})

			It("leaves the ports of another sandbox alone", func() {
				expectOwnedPorts()

				Expect(detachSharedSFVlan(ctx, mockAPI, contIface, contNetns)).To(Succeed())
			})

			It("does nothing without a netns, whatever CNI_ARGS holds", func() {
				Expect(detachSharedSFVlan(ctx, mockAPI, contIface, "")).To(Succeed())
			})
		})

		Describe("checkSharedSFVlan", func() {
			hbnIface := func(vlan string) *ovsmodel.Interface {
				return &ovsmodel.Interface{
					Name:        portOnHbn,
					Type:        "patch",
					Options:     map[string]string{"peer": portOnSfc},
					ExternalIDs: map[string]string{"hbn_netdev": contIface, "hbn_rep_vlan": vlan, "hbn_rep_ofport": representor},
				}
			}
			sfcIface := &ovsmodel.Interface{
				Name:        portOnSfc,
				Type:        "patch",
				Options:     map[string]string{"peer": portOnHbn},
				ExternalIDs: map[string]string{"iface-id": contIface, ovsutils.DPFIDKey: podDpfID + "/" + contIface, "iface-mac": ""},
			}
			expectRepresentor := func() *gomock.Call {
				return mockAPI.EXPECT().GetIfaceWithExternalIDs(gomock.Any(),
					map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF}).
					Return(&ovsmodel.Interface{Name: representor}, nil)
			}

			It("passes when both patch ports are as ADD left them", func() {
				gomock.InOrder(
					expectOwnedPorts(ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID), ownedPort(portOnSfc, sfcPortUUID, sfcIfUUID)),
					expectRepresentor(),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), hbnBridge, portOnHbn).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnHbn).Return(hbnIface("1011"), nil),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), sfcBridge, portOnSfc).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnSfc).Return(sfcIface, nil),
					expectSharedSFVlans(vlanPort(portOnHbn, "1011"), vlanPort("ppf1vf10_ifbrhbn", "1267")),
				)

				Expect(checkSharedSFVlan(ctx, mockAPI, podDpfID, contIface, contNetns, sharedSF)).To(Succeed())
			})

			It("fails when a patch port is missing", func() {
				gomock.InOrder(
					expectOwnedPorts(ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID)),
					expectRepresentor(),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), hbnBridge, portOnHbn).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnHbn).Return(hbnIface("1011"), nil),
				)

				err := checkSharedSFVlan(ctx, mockAPI, podDpfID, contIface, contNetns, sharedSF)
				Expect(err).To(MatchError("patch port ppf0vf10_ifbrsfc of pf0vf10_if is missing"))
			})

			It("fails when the VLAN is not a VLAN ID", func() {
				gomock.InOrder(
					expectOwnedPorts(ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID), ownedPort(portOnSfc, sfcPortUUID, sfcIfUUID)),
					expectRepresentor(),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), hbnBridge, portOnHbn).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnHbn).Return(hbnIface("4095"), nil),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), sfcBridge, portOnSfc).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnSfc).Return(sfcIface, nil),
				)

				err := checkSharedSFVlan(ctx, mockAPI, podDpfID, contIface, contNetns, sharedSF)
				Expect(err).To(MatchError(`patch port ppf0vf10_ifbrhbn of pf0vf10_if has hbn_rep_vlan="4095", expected a VLAN ID in 1-4094`))
			})

			It("fails when another interface on the shared SF has the same VLAN", func() {
				gomock.InOrder(
					expectOwnedPorts(ownedPort(portOnHbn, hbnPortUUID, hbnIfUUID), ownedPort(portOnSfc, sfcPortUUID, sfcIfUUID)),
					expectRepresentor(),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), hbnBridge, portOnHbn).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnHbn).Return(hbnIface("1011"), nil),
					mockAPI.EXPECT().IsPortInBr(gomock.Any(), sfcBridge, portOnSfc).Return(true, nil),
					mockAPI.EXPECT().GetIfaceWithName(gomock.Any(), portOnSfc).Return(sfcIface, nil),
					expectSharedSFVlans(vlanPort(portOnHbn, "1011"), vlanPort("ppf1vf10_ifbrhbn", "1011")),
				)

				err := checkSharedSFVlan(ctx, mockAPI, podDpfID, contIface, contNetns, sharedSF)
				Expect(err).To(MatchError("patch port ppf0vf10_ifbrhbn of pf0vf10_if has VLAN 1011, which ppf1vf10_ifbrhbn also uses"))
			})
		})
	})
})

var _ = Describe("netnsGone", func() {
	It("treats an empty path as present", func() {
		Expect(netnsGone("")).To(BeFalse())
	})

	It("reports false for a path that exists", func() {
		Expect(netnsGone(GinkgoT().TempDir())).To(BeFalse())
	})

	It("reports true for a path that is gone", func() {
		Expect(netnsGone(filepath.Join(GinkgoT().TempDir(), "missing"))).To(BeTrue())
	})
})

var _ = Describe("rowUUID", func() {
	It("reads the ovsdb.UUID form", func() {
		Expect(rowUUID(ovsdb.Row{"_uuid": ovsdb.UUID{GoUUID: "abc"}})).To(Equal("abc"))
	})

	It("reads the bare string form", func() {
		Expect(rowUUID(ovsdb.Row{"_uuid": "abc"})).To(Equal("abc"))
	})

	It("returns empty when the column is absent", func() {
		Expect(rowUUID(ovsdb.Row{"name": "p0"})).To(BeEmpty())
	})
})

var _ = Describe("rowExternalIDs", func() {
	It("flattens string keys and values", func() {
		row := ovsdb.Row{"external_ids": mustOvsMap(map[string]string{
			"contIface": "r0swp0",
			"owner":     ovsPortOwner,
		})}
		Expect(rowExternalIDs(row)).To(Equal(map[string]string{
			"contIface": "r0swp0",
			"owner":     ovsPortOwner,
		}))
	})

	It("returns an empty map when the column is absent", func() {
		Expect(rowExternalIDs(ovsdb.Row{"name": "p0"})).To(BeEmpty())
	})

	It("returns an empty map when the column is not an OvsMap", func() {
		Expect(rowExternalIDs(ovsdb.Row{"external_ids": "owner=" + ovsPortOwner})).To(BeEmpty())
	})

	It("drops entries whose key or value is not a string", func() {
		row := ovsdb.Row{"external_ids": ovsdb.OvsMap{GoMap: map[any]any{
			"contIface": "r0swp0",
			"mtu":       1500,
			42:          "answer",
		}}}
		Expect(rowExternalIDs(row)).To(Equal(map[string]string{"contIface": "r0swp0"}))
	})
})

var _ = Describe("patchPortName", func() {
	It("strips hyphens from the bridge name to form the patch port name", func() {
		Expect(patchPortName("en3f0pf0sf51", "br-sfc")).To(Equal("pen3f0pf0sf51brsfc"))
		Expect(patchPortName("en3f0pf0sf51", "br-hbn")).To(Equal("pen3f0pf0sf51brhbn"))
		Expect(strings.HasSuffix(patchPortName("p0", "br-hbn"), "brhbn")).To(BeTrue())
	})
})
