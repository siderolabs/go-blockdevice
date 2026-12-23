// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

type statusFixture struct {
	targets map[string][]devicemapper.Target
	flags   map[string]uint32
	errs    map[string]error
	calls   []devicemapper.DeviceID
}

func (s *statusFixture) Status(id devicemapper.DeviceID) (devicemapper.Status, error) {
	s.calls = append(s.calls, id)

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

func fixtureChecker(t *testing.T, status *statusFixture) (*block.AvailabilityChecker, string) {
	t.Helper()
	root := t.TempDir()

	return block.NewAvailabilityChecker(root, status), root
}

func TestAvailabilityDRBDAndTopology(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "drbd0", "147:0", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-abc", "dm/suspended": "0"}, "drbd0")
	fixtureNode(t, root, "md0", "9:0", map[string]string{"md/array_state": "active", "md/dev-dm-0/state": "in_sync"}, "dm-0")
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "sda/sda1", "8:1", map[string]string{"partition": "1"})

	for _, dev := range []uint64{unix.Mkdev(147, 0), unix.Mkdev(253, 0), unix.Mkdev(9, 0)} {
		if err := checker.CheckDevice(dev); !errors.Is(err, block.ErrDeviceUnavailable) {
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

func TestAvailabilitySuspendedAndMultipath(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid":  {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:32 F 1"}},
		"CRYPT-stack": {{Type: "crypt"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", map[string]string{"device/state": "running"})
	fixtureNode(t, root, "sdc", "8:32", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "sdb")
	fixtureSCSI(t, root, "sdc")
	fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb", "sdc")
	fixtureNode(t, root, "dm-2", "253:2", map[string]string{"dm/uuid": "CRYPT-stack", "dm/suspended": "0"}, "dm-1")

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); err != nil {
		t.Fatalf("one active path: %v", err)
	}

	if len(status.calls) != 2 || status.calls[0].UUID != "CRYPT-stack" || status.calls[1].UUID != "mpath-wwid" {
		t.Errorf("status queries = %+v, want nested crypt and multipath UUIDs", status.calls)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "sdb", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("all paths offline: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "dm-1", "dm", "suspended"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("suspended map: %v", err)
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
			if got := errors.Is(err, block.ErrDeviceUnavailable); got != tc.want {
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
			} else if !tc.want && !errors.Is(err, block.ErrDeviceUnavailable) {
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

func TestAvailabilityMDDegradedAndBlocked(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "sdb", "8:16", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "sdb")
	fixtureNode(t, root, "md0", "9:0", map[string]string{"md/array_state": "active", "md/dev-sda/state": "in_sync", "md/dev-sdb/state": "faulty", "md/dev-sdb/slot": "none"}, "sda", "sdb")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
		t.Errorf("degraded MD with healthy member: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-sdb", "state"), []byte("in_sync\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("active offline member: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-sdb", "state"), []byte("faulty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, "devices", "sda", "device"), 0o755); err != nil {
		t.Fatal(err)
	}

	fixtureSCSI(t, root, "sda")

	if err := os.WriteFile(filepath.Join(root, "devices", "sda", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("MD without healthy members: %v", err)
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

	if err := checker.CheckDevice(unix.Mkdev(8, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("offline SCSI path: %v", err)
	}
}

func TestAvailabilityMapsWithoutStandardUUID(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"custom-map":        {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 F 1"}},
		"linear-map":        {{Type: "linear"}},
		"CRYPT-known":       {{Type: "crypt"}},
		"LVM-known":         {{Type: "linear"}},
		"part1-CRYPT-known": {{Type: "linear"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/name": "linear-map", "dm/uuid": "", "dm/suspended": "0"}, "sdb")
	fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/name": "custom-map", "dm/uuid": "", "dm/suspended": "0"}, "sdb")
	fixtureNode(t, root, "dm-2", "253:2", map[string]string{"dm/name": "known-crypt", "dm/uuid": "CRYPT-known", "dm/suspended": "0"}, "sdb")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Errorf("UUID-less linear map: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "dm-0", "dm", "uuid"), []byte("custom-uuid\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	status.targets["custom-uuid"] = []devicemapper.Target{{Type: "linear"}}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Errorf("custom UUID linear map: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "dm-0", "dm", "uuid"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 1)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("custom pathless multipath: %v", err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); err != nil {
		t.Errorf("standard crypt map: %v", err)
	}

	fixtureNode(t, root, "dm-4", "253:4", map[string]string{"dm/name": "known-lvm", "dm/uuid": "LVM-known", "dm/suspended": "0"}, "sdb")
	fixtureNode(t, root, "dm-5", "253:5", map[string]string{"dm/name": "known-part", "dm/uuid": "part1-CRYPT-known", "dm/suspended": "0"}, "dm-2")

	for _, dev := range []uint64{unix.Mkdev(253, 4), unix.Mkdev(253, 5)} {
		if err := checker.CheckDevice(dev); err != nil {
			t.Errorf("known non-multipath %d: %v", dev, err)
		}
	}

	fixtureNode(t, root, "dm-3", "253:3", map[string]string{"dm/name": "part1-linear", "dm/uuid": "part1-devnode_253:0_custom", "dm/suspended": "0"}, "dm-0")

	status.targets["part1-devnode_253:0_custom"] = []devicemapper.Target{{Type: "linear"}}

	if err := checker.CheckDevice(unix.Mkdev(253, 3)); err != nil {
		t.Errorf("nonstandard partition map: %v", err)
	}

	if len(status.calls) != 9 {
		t.Fatalf("status queries = %+v, want nine DM queries including nested maps", status.calls)
	}

	want := []devicemapper.DeviceID{
		devicemapper.ByName("linear-map"),
		devicemapper.ByUUID("custom-uuid"),
		devicemapper.ByName("custom-map"),
		devicemapper.ByUUID("CRYPT-known"),
		devicemapper.ByUUID("LVM-known"),
		devicemapper.ByUUID("part1-CRYPT-known"),
		devicemapper.ByUUID("CRYPT-known"),
		devicemapper.ByUUID("part1-devnode_253:0_custom"),
		devicemapper.ByName("linear-map"),
	}
	for i, id := range want {
		if status.calls[i] != id {
			t.Errorf("status query %d = %+v, want %+v", i, status.calls[i], id)
		}
	}
}

func TestAvailabilityUUIDPrefixCannotBypassLiveMultipath(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"CRYPT-false-label":       {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 F 1"}},
		"LVM-false-label":         {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 F 1"}},
		"part1-CRYPT-false-label": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 F 1"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)

	for _, tc := range []struct {
		name string
		uuid string
		dev  uint64
	}{
		{"dm-0", "CRYPT-false-label", unix.Mkdev(253, 0)},
		{"dm-1", "LVM-false-label", unix.Mkdev(253, 1)},
		{"dm-2", "part1-CRYPT-false-label", unix.Mkdev(253, 2)},
	} {
		fixtureNode(t, root, tc.name, fmt.Sprintf("%d:%d", unix.Major(tc.dev), unix.Minor(tc.dev)), map[string]string{
			"dm/uuid": tc.uuid, "dm/suspended": "0",
		}, "sdb")

		if err := checker.CheckDevice(tc.dev); !errors.Is(err, block.ErrDeviceUnavailable) {
			t.Errorf("pathless map with UUID %q: %v", tc.uuid, err)
		}
	}

	if len(status.calls) != 3 {
		t.Fatalf("live status calls = %+v, want all three maps", status.calls)
	}

	for i, uuid := range []string{"CRYPT-false-label", "LVM-false-label", "part1-CRYPT-false-label"} {
		if status.calls[i].UUID != uuid {
			t.Errorf("query %d = %+v, want UUID %q", i, status.calls[i], uuid)
		}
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

func TestAvailabilityMultipathCannotRouteAroundDRBD(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 147:1 A 0"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "drbd1", "147:1", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb", "drbd1")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("multipath with DRBD dependency: %v", err)
	}

	if err := os.Remove(filepath.Join(root, "dev", "block", "147:1")); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("multipath DRBD dependency without sysfs: %v", err)
	}
}

func TestAvailabilityMultipathDeletedRoutes(t *testing.T) {
	for _, tc := range []struct {
		setup  func(*testing.T, string)
		name   string
		params string
		want   bool
	}{
		{
			name:   "failed dangling slave",
			params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:32 F 1",
			setup: func(t *testing.T, root string) {
				t.Helper()

				if err := os.RemoveAll(filepath.Join(root, "devices", "sdc")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "active path loses sysfs entry",
			params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:32 A 0",
			setup: func(t *testing.T, root string) {
				t.Helper()

				if err := os.Remove(filepath.Join(root, "dev", "block", "8:32")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "DRBD failed without sysfs entry",
			params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 147:1 F 1",
			setup: func(t *testing.T, root string) {
				t.Helper()

				if err := os.Remove(filepath.Join(root, "devices", "dm-0", "slaves", "drbd1")); err != nil {
					t.Fatal(err)
				}

				if err := os.Remove(filepath.Join(root, "dev", "block", "147:1")); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &statusFixture{targets: map[string][]devicemapper.Target{
				"mpath": {{Type: "multipath", Params: tc.params}},
			}}
			checker, root := fixtureChecker(t, status)
			fixtureNode(t, root, "sdb", "8:16", nil)

			if tc.want {
				fixtureNode(t, root, "drbd1", "147:1", nil)
			} else {
				fixtureNode(t, root, "sdc", "8:32", nil)
			}

			other := "sdc"
			if tc.want {
				other = "drbd1"
			}

			fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath", "dm/suspended": "0"}, "sdb", other)
			tc.setup(t, root)

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if tc.want && !errors.Is(err, block.ErrDeviceUnavailable) {
				t.Errorf("DRBD route = %v, want unavailable", err)
			} else if !tc.want && err != nil {
				t.Errorf("healthy route = %v, want nil", err)
			}
		})
	}
}

func TestAvailabilityDRBDBelowFailedMultipathStack(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 253:1 F 1"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "drbd1", "147:1", nil)
	fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/uuid": "CRYPT-stack", "dm/suspended": "1"}, "drbd1")
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath", "dm/suspended": "0"}, "sdb", "dm-1")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("DRBD beneath failed multipath stack = %v, want unavailable", err)
	}
}

func TestAvailabilityMultipathDeletedOnlyRouteUnavailable(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 A 0"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath", "dm/suspended": "0"}, "sdb")

	if err := os.RemoveAll(filepath.Join(root, "devices", "sdb")); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("deleted only route = %v, want unavailable", err)
	}
}

func TestAvailabilityMultipathMismatchDespiteDeletedSlave(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:48 A 0"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "sdc", "8:32", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath", "dm/suspended": "0"}, "sdb", "sdc")

	if err := os.RemoveAll(filepath.Join(root, "devices", "sdc")); err != nil {
		t.Fatal(err)
	}

	fixtureNode(t, root, "sdd", "8:48", nil)

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err == nil {
		t.Error("active path outside slave set admitted despite existing sysfs identity")
	}
}

func TestAvailabilityMultipathMissingIdentityIsNotDeleted(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:32 F 1"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "sdc", "8:32", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath", "dm/suspended": "0"}, "sdb", "sdc")

	if err := os.Remove(filepath.Join(root, "devices", "sdc", "dev")); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("linked slave without dev identity = %v, want missing identity", err)
	}
}

func TestAvailabilityEveryMultipathRegionHasRoute(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid": {
			{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 A 0", SectorStart: 0, Length: 100},
			{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:32 F 1", SectorStart: 100, Length: 100},
		},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "sdc", "8:32", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb", "sdc")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("second region pathless: %v", err)
	}

	status.targets["mpath-wwid"][1].Params = "2 0 0 0 1 1 A 0 1 0 8:32 A 0"

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Errorf("both regions routed: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(root, "devices", "sdc", "device"), 0o755); err != nil {
		t.Fatal(err)
	}

	fixtureSCSI(t, root, "sdc")

	if err := os.WriteFile(filepath.Join(root, "devices", "sdc", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("second region active but transport offline: %v", err)
	}
}

func TestAvailabilityMDActiveMemberVeto(t *testing.T) {
	for _, state := range []string{"readonly", "read-auto", "clean", "active", "active-idle"} {
		t.Run(state, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{targets: map[string][]devicemapper.Target{
				"CRYPT-map": {{Type: "crypt"}},
			}})
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-map", "dm/suspended": "1"}, "sda")
			fixtureNode(t, root, "md0", "9:0", map[string]string{
				"md/array_state": state, "md/dev-sda/state": "in_sync", "md/dev-dm-0/state": "in_sync",
			}, "sda", "dm-0")

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
				t.Errorf("active suspended member: %v", err)
			}

			if err := os.WriteFile(filepath.Join(root, "devices", "dm-0", "dm", "suspended"), []byte("0\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
				t.Errorf("serving array with healthy members: %v", err)
			}
		})
	}
}

func TestAvailabilityMDTransientStates(t *testing.T) {
	for _, tc := range []struct {
		name, state, next string
	}{
		{"write-pending", "md/array_state", "active"},
		{"blocked active member", "md/dev-sdb/state", "in_sync"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{})
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "sdb", "8:16", nil)
			fixtureNode(t, root, "md0", "9:0", map[string]string{
				"md/array_state": "active", "md/dev-sda/state": "in_sync", "md/dev-sdb/state": "in_sync",
			}, "sda", "sdb")

			state := filepath.Join(root, "devices", "md0", tc.state)
			if err := os.WriteFile(state, []byte(map[string]string{
				"write-pending": "write-pending\n", "blocked active member": "blocked,in_sync\n",
			}[tc.name]), 0o644); err != nil {
				t.Fatal(err)
			}

			// Update before the bounded re-read; the initial read still observes the veto.
			changed := make(chan error, 1)

			timer := time.AfterFunc(5*time.Millisecond, func() {
				changed <- os.WriteFile(state, []byte(tc.next+"\n"), 0o644)
			})
			defer timer.Stop()

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
				t.Errorf("transient %s: %v", tc.name, err)
			}

			if err := <-changed; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAvailabilityMDPersistentBlockedMember(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "active", "md/dev-sda/state": "blocked,in_sync",
	}, "sda")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("persistently blocked active member: %v", err)
	}
}

func TestAvailabilityMDFaultyJournalAndDanglingSlaves(t *testing.T) {
	for _, tc := range []struct {
		name, state, slot string
		wantUnavailable   bool
	}{
		{"faulty journal", "faulty,journal", "journal", false},
		{"faulty blocked journal", "faulty,journal,blocked", "journal", false},
		{"faulty assigned", "faulty", "0", true},
		{"unused spare", "blocked,spare", "none", false},
		{"active blocked", "blocked,in_sync", "0", true},
		{"active missing", "in_sync", "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{})
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "md0", "9:0", map[string]string{
				"md/array_state": "active", "md/dev-sda/state": "in_sync",
				"md/dev-gone/state": tc.state, "md/dev-gone/slot": tc.slot,
			}, "sda", "gone")

			err := checker.CheckDevice(unix.Mkdev(9, 0))
			if tc.wantUnavailable {
				if err == nil {
					t.Error("active member with dangling slave admitted")
				}
			} else if err != nil {
				t.Errorf("out-of-service dangling slave: %v", err)
			}
		})
	}
}

func TestAvailabilityMDNoServingMembers(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "active", "md/dev-gone/state": "faulty", "md/dev-gone/slot": "none",
	}, "gone")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("array with only dangling failed member: %v", err)
	}
}

func TestAvailabilityMDPathlessActiveMember(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 F 1"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb")
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "active", "md/dev-sda/state": "in_sync", "md/dev-dm-0/state": "in_sync",
	}, "sda", "dm-0")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("pathless active MD member: %v", err)
	}
}

func TestAvailabilityMDMemberStates(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-stack", "dm/suspended": "1"}, "sdb")
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "readonly", "md/dev-sda/state": "in_sync", "md/dev-dm-0/state": "spare", "md/dev-dm-0/slot": "none",
	}, "sda", "dm-0")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
		t.Errorf("inactive spare should be ignored: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-dm-0", "slot"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("assigned spare is active: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-dm-0", "slot"), []byte("none\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-dm-0", "state"), []byte("blocked,spare\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
		t.Errorf("blocked unused spare should be ignored: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "dev-dm-0", "slot"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("blocked assigned spare: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "array_state"), []byte("write-pending\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("write-pending array: %v", err)
	}
}

func TestAvailabilityDRBDBelowFailedMDMember(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	fixtureNode(t, root, "sda", "8:0", nil)
	fixtureNode(t, root, "drbd0", "147:0", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "CRYPT-stack", "dm/suspended": "1"}, "drbd0")
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "active", "md/dev-sda/state": "in_sync", "md/dev-dm-0/state": "faulty", "md/dev-dm-0/slot": "none",
	}, "sda", "dm-0")

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("DRBD beneath failed MD member: %v", err)
	}
}

func TestAvailabilityRejectsMalformedTopologyAndStatus(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 1 0 8:16 A 0"}, {Type: "linear"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "dm-1", "253:1", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb")

	if err := checker.CheckDevice(unix.Mkdev(253, 1)); err == nil {
		t.Error("malformed second target admitted")
	}

	fixtureNode(t, root, "dm-2", "253:2", map[string]string{"dm/uuid": "CRYPT-cycle", "dm/suspended": "0"}, "dm-2")

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); err == nil {
		t.Error("topology cycle admitted")
	}
}

func TestAvailabilityLargeSharedMultipathTopology(t *testing.T) {
	status := &statusFixture{targets: make(map[string][]devicemapper.Target)}
	checker, root := fixtureChecker(t, status)
	maps := make([]string, 0, 114)

	for i := 1; i <= 114; i++ {
		name := fmt.Sprintf("dm-%d", i)
		id := fmt.Sprintf("mpath-%d", i)
		params := "2 0 0 0 1 1 A 0 4 0"
		paths := make([]string, 0, 4)

		for j := range 4 {
			minor := 16 * (4*(i-1) + j + 1)
			path := fmt.Sprintf("sd-%d-%d", i, j)
			fixtureNode(t, root, path, fmt.Sprintf("8:%d", minor), nil)
			paths = append(paths, path)
			params += fmt.Sprintf(" 8:%d A 0", minor)
		}

		fixtureNode(t, root, name, fmt.Sprintf("253:%d", i), map[string]string{
			"dm/uuid": id, "dm/suspended": "0",
		}, paths...)
		status.targets[id] = []devicemapper.Target{{Type: "multipath", Params: params}}

		maps = append(maps, name)
	}

	fixtureNode(t, root, "dm-0", "253:0", map[string]string{
		"dm/uuid": "linear-root", "dm/suspended": "0",
	}, maps...)

	status.targets["linear-root"] = []devicemapper.Target{{Type: "linear"}}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Errorf("linear map over shared multipath paths: %v", err)
	}

	if got, want := len(status.calls), 115; got != want {
		t.Errorf("status queries = %d, want %d", got, want)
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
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

func TestAvailabilityDRBDOnlyDoesNotReplaceFullCheck(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 8:32 A 0"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", map[string]string{"device/state": "offline"})
	fixtureNode(t, root, "sdc", "8:32", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "sdb")
	fixtureSCSI(t, root, "sdc")
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{
		"dm/uuid": "mpath", "dm/suspended": "0",
	}, "sdb", "sdc")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("DRBD-only traversal must not mask offline active paths: %v", err)
	}
}

func TestAvailabilityMissingAndPathValidation(t *testing.T) {
	checker, root := fixtureChecker(t, &statusFixture{})
	if err := checker.CheckDevice(unix.Mkdev(8, 9)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing sysfs device: %v", err)
	}

	if err := checker.CheckDevice(unix.Mkdev(147, 9)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("DRBD without sysfs entry: %v", err)
	}

	fixtureNode(t, root, "dm-5", "253:5", map[string]string{"dm/uuid": "CRYPT-x", "dm/suspended": "0"}, "unknown")

	if err := checker.CheckDevice(unix.Mkdev(253, 5)); err == nil {
		t.Error("missing slave should not be admitted")
	}

	if err := block.CheckAvailability(filepath.Join(root, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing path: %v", err)
	}

	if err := block.CheckAvailability(filepath.Join(root, "devices", "dm-5", "dev")); err == nil {
		t.Error("regular file accepted as block device")
	}
}
