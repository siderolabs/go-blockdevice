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

	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("active offline leg = %v", err)
	}
}

func TestAvailabilityMirrorFailedLegByInfoIdentity(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "mirror", Params: "2 8:16 8:32 1/2 1 AD 1 core"}},
	}}

	checker, root := raidFixture(t, status, "live", "dead")
	if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("writes can reach the dead mirror leg: %v", err)
	}

	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); err != nil {
		t.Fatalf("read via the healthy mirror leg: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "live", "device", "state"), []byte("offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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
		if err := checker.CheckDevice(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

func TestAvailabilityRaidDegradedLayouts(t *testing.T) {
	const (
		raid10Table = "raid10_near 3 128 raid10_copies 2 2 8:16 8:16 8:32 8:32"
		raid5Table  = "raid5_ls 3 128 journal_dev 8:48 2 8:16 8:16 8:32 8:32"
		reshape     = "raid5_ls 1 128 2 8:16 8:16 8:32 8:32"
	)

	for _, tc := range []struct {
		name, typ, info, table string
		live, dead, log        string // SCSI states; no log slave if empty
		ok                     bool
	}{
		{"mirror flush error", "mirror", "2 8:16 8:32 1/1 1 AF 1 core", "", "running", "offline", "", true},
		{"mirror sync error", "mirror", "2 8:16 8:32 1/1 1 AS 1 core", "", "running", "offline", "", true},
		{"mirror read error", "mirror", "2 8:16 8:32 1/1 1 AR 1 core", "", "running", "offline", "", true},
		{"mirror unknown error", "mirror", "2 8:16 8:32 1/1 1 AU 1 core", "", "running", "offline", "", true},
		{"mirror without readable legs", "mirror", "2 8:16 8:32 1/1 1 RF 1 core", "", "running", "running", "", false},
		{"mirror disk log", "mirror", "2 8:16 8:32 1/1 1 AD 3 disk 8:48 A", "", "running", "offline", "running", true},
		{"mirror offline log", "mirror", "2 8:16 8:32 1/1 1 AD 3 disk 8:48 A", "", "running", "offline", "offline", false},
		{"mirror failed log", "mirror", "2 8:16 8:32 1/1 1 AA 3 disk 8:48 D", "", "running", "running", "offline", true},
		{"mirror log flush error", "mirror", "2 8:16 8:32 1/1 1 AA 3 disk 8:48 F", "", "running", "running", "offline", true},
		{"mirror only log usable", "mirror", "2 8:16 8:32 1/1 1 DD 3 disk 8:48 A", "", "offline", "offline", "running", false},
		{"raid journal", "raid", "raid5_ls 2 AD 1/1 idle 0 0 A", raid5Table, "running", "offline", "running", true},
		{"raid offline journal", "raid", "raid5_ls 2 AD 1/1 idle 0 0 a", raid5Table, "running", "offline", "offline", false},
		{"raid failed journal", "raid", "raid5_ls 2 AA 1/1 idle 0 0 D", raid5Table, "running", "running", "offline", true},
		{"raid only journal usable", "raid", "raid5_ls 2 DD 1/1 idle 0 0 A", raid5Table, "offline", "offline", "running", false},
		{"healthy shrinking raid", "raid", "raid5_ls 1 AA 1/2 reshape 0 0 -", reshape, "running", "running", "", true},
		{"degraded shrinking raid", "raid", "raid5_ls 1 AD 1/2 reshape 0 0 -", reshape, "running", "offline", "", true},
		{"raid type alias", "raid", "raid10 2 AD 1/1 idle 0 0 -", raid10Table, "running", "offline", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: tc.typ, Params: tc.info}},
			}}, tables: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: tc.typ, Params: tc.table}},
			}}

			slaves := []string{"live", "dead"}
			if tc.log != "" {
				slaves = append(slaves, "log")
			}

			checker, root := raidFixture(t, status, slaves...)
			fixtureNode(t, root, "log", "8:48", map[string]string{"device/state": tc.log})
			fixtureSCSI(t, root, "log")

			for name, state := range map[string]string{"live": tc.live, "dead": tc.dead} {
				if err := os.WriteFile(filepath.Join(root, "devices", name, "device", "state"), []byte(state+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := checker.CheckDeviceForRead(unix.Mkdev(253, 0))
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("CheckDeviceForRead = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestAvailabilityRaidRemovedLeg(t *testing.T) {
	for _, tc := range []struct {
		name, typ, info, table string
		remove, dev            string
		ok                     bool
	}{
		{"failed raid leg", "raid", "raid1 2 AD 1/1 idle 0 0 -", "raid1 1 128 2 8:16 8:16 8:32 8:32", "dead", "8:32", true},
		{"active raid leg", "raid", "raid1 2 AD 1/1 idle 0 0 -", "raid1 1 128 2 8:16 8:16 8:32 8:32", "live", "8:16", false},
		{"failed mirror leg", "mirror", "2 8:16 8:32 1/1 1 AD 1 core", "", "dead", "8:32", true},
		{"active mirror leg", "mirror", "2 8:16 8:32 1/1 1 AD 1 core", "", "live", "8:16", false},
		{"failed DRBD leg", "mirror", "2 8:16 147:0 1/1 1 AD 1 core", "", "dead", "8:32", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: tc.typ, Params: tc.info}},
			}}, tables: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: tc.typ, Params: tc.table}},
			}}

			checker, root := raidFixture(t, status, "live", "dead")
			fixtureRemove(t, root, tc.remove, tc.dev)

			err := checker.CheckDeviceForRead(unix.Mkdev(253, 0))
			if tc.ok && err != nil || !tc.ok && err == nil {
				t.Errorf("CheckDeviceForRead = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestAvailabilityRaidRedundancy(t *testing.T) {
	for _, tc := range []struct {
		name, states, table string
		ok                  bool
	}{
		{"raid5 one lost", "DAAA", "raid5_ls 1 128", true},
		{"raid5 two lost", "DDAA", "raid5_ls 1 128", false},
		{"raid5 failed and empty", "D-AA", "raid5_ls 1 128", false},
		{"raid4 two lost", "DDAA", "raid4 1 128", false},
		{"raid6 two lost", "DDAA", "raid6_zr 1 128", true},
		{"raid6 three lost", "DDDA", "raid6_zr 1 128", false},
		{"raid1 three lost", "DDDA", "raid1 1 128", true},
		{"raid0 one lost", "DAAA", "raid0 1 128", false},
		{"raid10 across groups", "DADA", "raid10 1 128", true},
		{"raid10 same group", "AADD", "raid10 1 128", false},
		{"raid10 neighbors in different groups", "ADDA", "raid10 1 128", true},
		{"raid10 far neighbors", "ADDA", "raid10 5 128 raid10_copies 2 raid10_format far", false},
		{"raid10 four copies", "DDDA", "raid10 3 128 raid10_copies 4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := tc.table + " 4"
			slaves := make([]string, 0, len(tc.states))

			for i, state := range tc.states {
				if state == '-' {
					table += " - -"

					continue
				}

				slaves = append(slaves, fmt.Sprintf("leg%d", i))
				table += fmt.Sprintf(" - 65:%d", i)
			}

			status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: "raid 4 " + tc.states + " 1/1 idle 0 0 -"}},
			}}, tables: map[string][]devicemapper.Target{
				"raid-fixture": {{Type: "raid", Params: table}},
			}}

			checker, root := raidFixture(t, status, slaves...)
			for i := range tc.states {
				fixtureNode(t, root, fmt.Sprintf("leg%d", i), fmt.Sprintf("65:%d", i), nil)
			}

			err := checker.CheckDevice(unix.Mkdev(253, 0))
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("CheckDevice = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestAvailabilityMirrorLegFailedInOneTarget(t *testing.T) {
	status := &statusFixture{targets: map[string][]devicemapper.Target{
		"raid-fixture": {
			{Type: "mirror", Params: "2 8:16 8:32 1/1 1 AF 1 core", Length: 8},
			{Type: "mirror", Params: "2 8:16 8:32 1/1 1 AA 1 core", SectorStart: 8, Length: 8},
		},
	}}

	checker, root := raidFixture(t, status, "live", "dead")

	// The leg is still read by the second target.
	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("offline leg active in one target: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "dead", "device", "state"), []byte("running\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDeviceForRead(unix.Mkdev(253, 0)); err != nil {
		t.Errorf("leg failed in one target only: %v", err)
	}
}

func TestAvailabilityRemovedDependencyIsUnavailable(t *testing.T) {
	for _, params := range []string{"", "2 8:16 8:32 1/1 1 DA 1 core"} {
		status := &statusFixture{targets: map[string][]devicemapper.Target{"raid-fixture": {{Type: "linear"}}}}
		if params != "" {
			status.targets["raid-fixture"][0] = devicemapper.Target{Type: "mirror", Params: params}
		}

		checker, root := raidFixture(t, status, "live", "dead")
		fixtureRemove(t, root, "dead", "8:32")

		err := checker.CheckDeviceForRead(unix.Mkdev(253, 0))
		if !errors.Is(err, availability.ErrDeviceUnavailable) || errors.Is(err, os.ErrNotExist) {
			t.Errorf("map %q on a removed disk = %v, want only ErrDeviceUnavailable", params, err)
		}
	}
}
