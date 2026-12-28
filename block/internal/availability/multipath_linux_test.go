// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package availability_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block/internal/availability"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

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

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("all paths offline: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "dm-1", "dm", "suspended"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("suspended map: %v", err)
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

	if err := checker.CheckDevice(unix.Mkdev(253, 1)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

		if err := checker.CheckDevice(tc.dev); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

func TestAvailabilityMultipathCannotRouteAroundDRBD(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"mpath-wwid": {{Type: "multipath", Params: "2 0 0 0 1 1 A 0 2 0 8:16 A 0 147:1 A 0"}},
	}}
	checker, root := fixtureChecker(t, status)
	fixtureNode(t, root, "sdb", "8:16", nil)
	fixtureNode(t, root, "drbd1", "147:1", nil)
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "mpath-wwid", "dm/suspended": "0"}, "sdb", "drbd1")

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("multipath with DRBD dependency: %v", err)
	}

	if err := os.Remove(filepath.Join(root, "dev", "block", "147:1")); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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
			if tc.want && !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("second region active but transport offline: %v", err)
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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("DRBD-only traversal must not mask offline active paths: %v", err)
	}
}
