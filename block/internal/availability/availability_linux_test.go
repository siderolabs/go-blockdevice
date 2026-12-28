// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package availability_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block/internal/availability"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

type statusFixture struct {
	targets map[string][]devicemapper.Target
	flags   map[string]uint32
	errs    map[string]error
	calls   []devicemapper.DeviceID

	statusCalls []devicemapper.DeviceID
}

// TargetTypes is the first query of every map, so it is the one which is recorded in calls.
func (s *statusFixture) TargetTypes(id devicemapper.DeviceID) (devicemapper.Status, error) {
	s.calls = append(s.calls, id)

	status, err := s.status(id)
	status.Targets = slices.Clone(status.Targets)

	for i := range status.Targets {
		status.Targets[i].Params = ""
	}

	return status, err
}

func (s *statusFixture) Status(id devicemapper.DeviceID) (devicemapper.Status, error) {
	s.statusCalls = append(s.statusCalls, id)

	return s.status(id)
}

func (s *statusFixture) status(id devicemapper.DeviceID) (devicemapper.Status, error) {
	key := id.Name
	if id.UUID != "" {
		key = id.UUID
	}

	return devicemapper.Status{Targets: s.targets[key], Flags: s.flags[key]}, s.errs[key]
}

func fixtureNode(t *testing.T, root, name, dev string, attrs map[string]string, slaves ...string) {
	t.Helper()

	node := filepath.Join(root, "devices", name)
	if err := os.MkdirAll(node, 0o755); err != nil {
		t.Fatal(err)
	}

	for key, value := range attrs {
		path := filepath.Join(node, key)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(node, "dev"), []byte(dev+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(node, "slaves"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, "dev", "block"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(node, filepath.Join(root, "dev", "block", dev)); err != nil {
		t.Fatal(err)
	}

	for _, slave := range slaves {
		if err := os.Symlink(filepath.Join(root, "devices", slave), filepath.Join(node, "slaves", slave)); err != nil {
			t.Fatal(err)
		}
	}
}

func fixtureSCSI(t *testing.T, root, name string) {
	t.Helper()

	path := filepath.Join(root, "devices", name, "device", "subsystem")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(root, "bus", "scsi"), path); err != nil {
		t.Fatal(err)
	}
}

func fixtureChecker(t *testing.T, status *statusFixture) (*availability.Checker, string) {
	t.Helper()
	root := t.TempDir()

	return availability.NewChecker(root, status), root
}

func TestAvailabilityDRBDAndTopology(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "drbd0", "147:0", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-abc", "dm/suspended": "0"}, "drbd0")
	fixtureNode(t, root, "md0", "9:0", map[string]string{"md/array_state": "active", "md/dev-dm-0/state": "in_sync"}, "dm-0")
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "sda/sda1", "8:1", map[string]string{"partition": "1"})

	for _, dev := range []uint64{unix.Mkdev(147, 0), unix.Mkdev(253, 0), unix.Mkdev(9, 0)} {
		if err := checker.CheckDevice(dev); !errors.Is(err, availability.ErrDeviceUnavailable) {
			t.Errorf("CheckDevice(%d) = %v, want unavailable", dev, err)
		}
	}

	if err := checker.CheckDevice(unix.Mkdev(8, 0)); err != nil {
		t.Errorf("ordinary disk: %v", err)
	}

	if err := checker.CheckDevice(unix.Mkdev(8, 1)); err != nil {
		t.Errorf("ordinary partition: %v", err)
	}
}

func TestAvailabilityIoctlSuspensionVeto(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint32
		want  bool
	}{
		{"running", 0, false},
		{"userspace", 1 << 1, true},
		{"internal", 1 << 18, true},
		{"both", 1<<1 | 1<<18, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &statusFixture{
				targets: map[string][]devicemapper.Target{"linear-map": {{Type: "linear"}}},
				flags:   map[string]uint32{"linear-map": tc.flags},
			}
			checker, root := fixtureChecker(t, status)
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "linear-map", "dm/suspended": "0"}, "sda")

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if got := errors.Is(err, availability.ErrDeviceUnavailable); got != tc.want {
				t.Errorf("CheckDevice = %v, unavailable = %v, want %v", err, got, tc.want)
			}

			if len(status.calls) != 1 {
				t.Errorf("status calls = %v, want one", status.calls)
			}
		})
	}
}

func TestAvailabilityNoSlaveTargets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		targets []devicemapper.Target
		want    bool
	}{
		{"zero", []devicemapper.Target{{Type: "zero"}}, true},
		{"error", []devicemapper.Target{{Type: "error"}}, true},
		{"zero and error", []devicemapper.Target{{Type: "zero"}, {Type: "error"}}, true},
		{"linear", []devicemapper.Target{{Type: "linear"}}, false},
		{"mixed", []devicemapper.Target{{Type: "zero"}, {Type: "linear"}}, false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &statusFixture{targets: map[string][]devicemapper.Target{"map": tc.targets}}
			checker, root := fixtureChecker(t, status)
			fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "map", "dm/suspended": "0"})

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if tc.want && err != nil {
				t.Errorf("CheckDevice = %v, want available", err)
			} else if !tc.want && !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("CheckDevice = %v, want unavailable", err)
			}
		})
	}
}

func TestAvailabilityLinearAboveNoSlaveTargets(t *testing.T) {
	for _, typ := range []string{"zero", "error"} {
		t.Run(typ, func(t *testing.T) {
			status := &statusFixture{targets: map[string][]devicemapper.Target{
				"upper": {{Type: "linear"}},
				"lower": {{Type: typ}},
			}}
			checker, root := fixtureChecker(t, status)
			fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "lower", "dm/suspended": "0"})
			fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/uuid": "upper", "dm/suspended": "0"}, "dm-0")

			if err := checker.CheckDevice(unix.Mkdev(253, 1)); err != nil {
				t.Errorf("linear above %s: %v", typ, err)
			}
		})
	}
}

func TestAvailabilityTransportStateIsSCSIOnly(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	for _, tc := range []struct {
		name  string
		state string
		dev   uint64
	}{
		{"nvme0n1", "live", unix.Mkdev(259, 0)},
		{"vda", "offline", unix.Mkdev(252, 0)},
		{"other", "live", unix.Mkdev(10, 0)},
	} {
		fixtureNode(t, root, tc.name, fmt.Sprintf("%d:%d", unix.Major(tc.dev), unix.Minor(tc.dev)), map[string]string{"device/state": tc.state})

		if err := checker.CheckDevice(tc.dev); err != nil {
			t.Errorf("non-SCSI %s state: %v", tc.name, err)
		}
	}

	fixtureNode(t, root, "sda", "8:0", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "sda")

	if err := checker.CheckDevice(unix.Mkdev(8, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("offline SCSI path: %v", err)
	}
}

func TestAvailabilityPreviouslyExemptMapStatusError(t *testing.T) {
	queryErr := errors.New("status unavailable")
	status := &statusFixture{errs: map[string]error{"CRYPT-map": queryErr}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-map", "dm/suspended": "0"}, "sda")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, queryErr) {
		t.Errorf("status query failure = %v, want underlying error", err)
	}

	if len(status.calls) != 1 || status.calls[0].UUID != "CRYPT-map" {
		t.Errorf("status calls = %+v, want one query for CRYPT-map", status.calls)
	}
}

func TestAvailabilityDMStatusErrorPrecedesMissingSlaves(t *testing.T) {
	queryErr := errors.New("status unavailable")
	status := &statusFixture{errs: map[string]error{"CRYPT-empty": queryErr}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-empty", "dm/suspended": "0"})

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, queryErr) {
		t.Errorf("empty map status error = %v, want underlying error", err)
	}

	if len(status.calls) != 1 || status.calls[0].UUID != "CRYPT-empty" {
		t.Errorf("status calls = %+v, want CRYPT-empty query", status.calls)
	}
}

func TestAvailabilitySharedMapCheckedOncePerCall(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"root":   {{Type: "linear"}},
		"left":   {{Type: "linear"}},
		"right":  {{Type: "linear"}},
		"shared": {{Type: "linear"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "disk", "8:0", nil)
	fixtureNode(t, root, "shared", "253:3", map[string]string{"dm/uuid": "shared", "dm/suspended": "0"}, "disk")
	fixtureNode(t, root, "left", "253:1", map[string]string{"dm/uuid": "left", "dm/suspended": "0"}, "shared")
	fixtureNode(t, root, "right", "253:2", map[string]string{"dm/uuid": "right", "dm/suspended": "0"}, "shared")
	fixtureNode(t, root, "root", "253:0", map[string]string{"dm/uuid": "root", "dm/suspended": "0"}, "left", "right")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Fatal(err)
	}

	if got, want := len(status.calls), 4; got != want {
		t.Errorf("shared status queries = %d, want %d", got, want)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "shared", "dm", "suspended"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("fresh shared map suspension: %v", err)
	}
}

func TestAvailabilityTopologyDepthLimit(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "disk", "8:0", nil)

	for i := 32; i >= 0; i-- {
		child := "disk"
		if i < 32 {
			child = fmt.Sprintf("dm-%d", i+1)
		}

		fixtureNode(t, root, fmt.Sprintf("dm-%d", i), fmt.Sprintf("253:%d", i), nil, child)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err == nil {
		t.Error("topology deeper than limit admitted")
	}
}

func TestAvailabilityDistinctNodeLimit(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{targets: map[string][]devicemapper.Target{
		"root": {{Type: "linear"}},
	}})
	paths := make([]string, 0, 1024)

	for i := range 1024 {
		name := fmt.Sprintf("disk-%d", i)
		fixtureNode(t, root, name, fmt.Sprintf("8:%d", i), nil)
		paths = append(paths, name)
	}

	fixtureNode(t, root, "root", "253:0", map[string]string{
		"dm/uuid": "root", "dm/suspended": "0",
	}, paths...)

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err == nil {
		t.Error("1025 distinct devices admitted")
	}
}

func TestAvailabilityMissingAndPathValidation(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	if err := checker.CheckDevice(unix.Mkdev(8, 9)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing sysfs device: %v", err)
	}

	if err := checker.CheckDevice(unix.Mkdev(147, 9)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("DRBD without sysfs entry: %v", err)
	}

	fixtureNode(t, root, "dm-5", "253:5", map[string]string{"dm/uuid": "CRYPT-x", "dm/suspended": "0"}, "unknown")

	if err := checker.CheckDevice(unix.Mkdev(253, 5)); err == nil {
		t.Error("missing slave should not be admitted")
	}
}

func raidFixture(t *testing.T, status interface {
	TargetTypes(devicemapper.DeviceID) (devicemapper.Status, error)
	Status(devicemapper.DeviceID) (devicemapper.Status, error)
}, slaves ...string,
) (*availability.Checker, string) {
	t.Helper()
	root := t.TempDir()
	fixtureNode(t, root, "live", "8:16", map[string]string{"device/state": "running"})
	fixtureNode(t, root, "dead", "8:32", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "live")
	fixtureSCSI(t, root, "dead")
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "raid-fixture", "dm/suspended": "0"}, slaves...)

	return availability.NewChecker(root, status), root
}

func fixtureRemove(t *testing.T, root, name, dev string) {
	t.Helper()

	if err := os.RemoveAll(filepath.Join(root, "devices", name)); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(root, "dev", "block", dev)); err != nil {
		t.Fatal(err)
	}
}

type depsFixture struct {
	*statusFixture
	deps []uint64
}

func (s *depsFixture) Dependencies(devicemapper.DeviceID) ([]uint64, error) {
	return s.deps, nil
}

func TestAvailabilityInactiveTableSlaves(t *testing.T) {
	const inactiveTable = 1 << 6

	live, dead := unix.Mkdev(8, 16), unix.Mkdev(8, 32)

	for _, tc := range []struct {
		name   string
		remove string
		deps   []uint64
		flags  uint32
		ok     bool
	}{
		{"offline inactive slave", "", []uint64{live}, inactiveTable, true},
		{"removed inactive slave", "dead", []uint64{live}, inactiveTable, true},
		{"offline live slave", "", []uint64{live, dead}, inactiveTable, false},
		{"removed live slave", "dead", []uint64{live, dead}, inactiveTable, false},
		{"unlinked live dependency", "", []uint64{live, unix.Mkdev(8, 48)}, inactiveTable, false},
		{"no inactive table", "", []uint64{live}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &depsFixture{statusFixture: &statusFixture{
				targets: map[string][]devicemapper.Target{"raid-fixture": {{Type: "linear"}}},
				flags:   map[string]uint32{"raid-fixture": tc.flags},
			}, deps: tc.deps}

			checker, root := raidFixture(t, status, "live", "dead")
			if tc.remove != "" {
				fixtureRemove(t, root, tc.remove, "8:32")
			}

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if tc.ok && err != nil || !tc.ok && err == nil {
				t.Errorf("CheckDevice = %v, want success %t", err, tc.ok)
			}
		})
	}
}

// The status of a thin volume reads pool metadata, so it can hang if the pool is stuck.
func TestAvailabilityThinStatusIsNotQueried(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"thin": {{Type: "thin"}}, "pool": {{Type: "thin-pool"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/uuid": "pool", "dm/suspended": "1"}, "sda")
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "thin", "dm/suspended": "0"}, "dm-1")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("thin volume on a suspended pool: %v", err)
	}

	if len(status.statusCalls) != 0 {
		t.Errorf("status queries = %v, want none", status.statusCalls)
	}
}
