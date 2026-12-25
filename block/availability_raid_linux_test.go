// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

type raidTableFixture struct {
	*statusFixture
	tables map[string][]devicemapper.Target
	err    error
	calls  int
}

func (s *raidTableFixture) Table(id devicemapper.DeviceID) ([]devicemapper.Target, error) {
	s.calls++
	if id.UUID != "" {
		return s.tables[id.UUID], s.err
	}

	return s.tables[id.Name], s.err
}

func raidFixture(t *testing.T, status interface {
	Status(devicemapper.DeviceID) (devicemapper.Status, error)
}, slaves ...string,
) (*block.AvailabilityChecker, string) {
	t.Helper()
	root := t.TempDir()
	fixtureNode(t, root, "live", "8:16", map[string]string{"device/state": "running"})
	fixtureNode(t, root, "dead", "8:32", map[string]string{"device/state": "offline"})
	fixtureSCSI(t, root, "live")
	fixtureSCSI(t, root, "dead")
	fixtureNode(t, root, "dm-0", "253:0", map[string]string{"dm/uuid": "raid-fixture", "dm/suspended": "0"}, slaves...)

	return block.NewAvailabilityChecker(root, status), root
}

func TestAvailabilityRaidFailedLegByTableIdentity(t *testing.T) {
	status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "raid", Params: "raid1 2 AD 1/2 idle 0 0 -"}},
	}}, tables: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "raid", Params: "raid1 1 128 2 8:16 8:16 8:32 8:32"}},
	}}

	checker, root := raidFixture(t, status, "live", "dead") // sysfs lexical order reverses table slots
	if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil {
		t.Fatalf("failed second slot must not hide live first slot: %v", err)
	}

	if status.calls != 1 {
		t.Fatalf("table calls = %d, want one", status.calls)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "live", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("active offline leg = %v", err)
	}
}

func TestAvailabilityMirrorFailedLegByInfoIdentity(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "mirror", Params: "2 8:16 8:32 1/2 1 AD 1 core"}},
	}}

	checker, root := raidFixture(t, status, "live", "dead")
	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("writes can reach the dead mirror leg: %v", err)
	}

	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); err != nil {
		t.Fatalf("read via the healthy mirror leg: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "live", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
		t.Errorf("mirror live offline leg = %v", err)
	}
}

func TestAvailabilityRaidConservativeFallbackAndIdentityConflicts(t *testing.T) {
	base := func() *raidTableFixture {
		return &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
			"raid-fixture": {{Type: "raid", Params: "raid1 2 DA 1/2 idle 0 0 -"}},
		}}, tables: map[string][]devicemapper.Target{
			"raid-fixture": {{Type: "raid", Params: "raid1 1 128 2 8:32 8:32 8:16 8:16"}},
		}}
	}

	for _, tc := range []struct {
		mutate func(*raidTableFixture)
		name   string
	}{
		{func(s *raidTableFixture) { s.tables["raid-fixture"][0].Params = "raid1 1 128 2 8:32 8:32 8:16 8:32" }, "active reuse"},
		{func(s *raidTableFixture) { s.tables["raid-fixture"][0].Params = "raid1 1 128 3 8:32 8:32 8:16 8:16" }, "malformed count"},
		{func(s *raidTableFixture) { s.tables["raid-fixture"][0].Params = "raid1 1 128 2 invalid 8:32 8:16 8:16" }, "bad devno"},
		{func(s *raidTableFixture) { s.targets["raid-fixture"][0].Params = "raid1 2 DX 1/2 idle 0 0 -" }, "bad status"},
		{func(s *raidTableFixture) { s.targets["raid-fixture"][0].Params = "raid1 2 DD 1/2 idle 0 0 -" }, "no active"},
		{func(s *raidTableFixture) { s.tables["raid-fixture"][0].SectorStart = 12 }, "region mismatch"},
		{func(s *raidTableFixture) { s.err = errors.New("table unavailable") }, "table error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := base()
			tc.mutate(status)

			checker, _ := raidFixture(t, status, "live", "dead")
			if err := checker.CheckDevice(unix.Mkdev(253, 0)); err == nil {
				t.Fatal("unsafe raid identity admitted")
			}
		})
	}

	t.Run("without table", func(t *testing.T) {
		status := base()

		checker, _ := raidFixture(t, status.statusFixture, "live", "dead")
		if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, block.ErrDeviceUnavailable) {
			t.Errorf("no table must check failed offline leg: %v", err)
		}
	})
	t.Run("healthy without table", func(t *testing.T) {
		status := base()
		status.targets["raid-fixture"][0].Params = "raid1 2 AA 2/2 idle 0 0 -"

		checker, root := raidFixture(t, status, "live", "dead")
		if err := os.WriteFile(filepath.Join(root, "devices", "dead", "device", "state"), []byte("running\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := checker.CheckDevice(unix.Mkdev(253, 0)); err != nil || status.calls != 0 {
			t.Errorf("healthy raid = %v, table calls = %d", err, status.calls)
		}
	})
}

func TestAvailabilityRaidUnclassifiedAndDRBD(t *testing.T) {
	for _, tc := range []struct {
		name  string
		child string
		dev   string
	}{
		{"unclassified", "extra", "8:48"},
		{"failed drbd", "drbd0", "147:0"},
		{"failed drbd mirror", "drbd0", "147:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: "raid1 2 DA 1/2 idle 0 0 -"}},
			}}, tables: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: "raid1 1 128 2 " + tc.dev + " " + tc.dev + " 8:16 8:16"}},
			}}
			checker, root := raidFixture(t, status, "live", tc.child)
			fixtureNode(t, root, tc.child, tc.dev, nil)

			if tc.name == "unclassified" {
				status.tables["raid-fixture"][0].Params = "raid1 1 128 2 8:32 8:32 8:16 8:16"
			}

			if tc.name == "failed drbd mirror" {
				status.targets["raid-fixture"][0] = devicemapper.Target{Type: "mirror", Params: "2 147:0 8:16 1/2 1 DA 1 core"}
			}

			if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); err == nil {
				t.Fatal("unsafe dependency admitted")
			}
		})
	}
}

func TestAvailabilityRaidFailedMetadataAndMissingSlaves(t *testing.T) {
	for _, tc := range []struct {
		name   string
		table  string
		slaves []string
		ok     bool
	}{
		{"optional metadata", "raid1 1 128 2 - 8:32 - 8:16", []string{"live", "dead"}, true},
		{"failed metadata offline", "raid1 1 128 2 8:48 8:32 - 8:16", []string{"live", "dead", "meta"}, true},
		{"missing failed data", "raid1 1 128 2 8:32 8:32 - 8:16", []string{"live"}, false},
		{"missing active data", "raid1 1 128 2 8:32 8:32 - 8:16", []string{"dead"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: "raid1 2 DA 1/2 idle 0 0 -"}},
			}}, tables: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: tc.table}},
			}}

			checker, root := raidFixture(t, status, tc.slaves...)
			if tc.name == "failed metadata offline" {
				fixtureNode(t, root, "meta", "8:48", map[string]string{"device/state": "offline"})
				fixtureSCSI(t, root, "meta")
			}

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if tc.ok && err != nil || !tc.ok && err == nil {
				t.Errorf("CheckDevice = %v, want success %t", err, tc.ok)
			}
		})
	}
}
