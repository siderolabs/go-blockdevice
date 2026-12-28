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
	"time"

	"golang.org/x/sys/unix"

	"github.com/siderolabs/go-blockdevice/v2/block/internal/availability"
	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

func TestAvailabilityMDFaultyBlockedMemberIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name, state, file, next string
	}{
		{"acknowledged bad blocks", "faulty,in_sync,blocked", "state", "in_sync"},
		{"evicted", "faulty,blocked", "slot", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{})
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "sdb", "8:16", nil)
			fixtureNode(t, root, "md0", "9:0", map[string]string{
				"md/array_state": "active", "md/dev-sda/state": "in_sync",
				"md/dev-sdb/state": tc.state, "md/dev-sdb/slot": "1",
			}, "sda", "sdb")

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("persistently blocked member: %v", err)
			}

			// Replace the file atomically, so that the checker never reads it truncated.
			target := filepath.Join(root, "devices", "md0", "md", "dev-sdb", tc.file)
			if err := os.WriteFile(target+".next", []byte(tc.next+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			changed := make(chan error, 1)

			timer := time.AfterFunc(5*time.Millisecond, func() { changed <- os.Rename(target+".next", target) })
			defer timer.Stop()

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); err != nil {
				t.Errorf("transiently blocked member: %v", err)
			}

			if err := <-changed; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAvailabilityMDPendingWritesForReads(t *testing.T) {
	for _, tc := range []struct {
		name, level, array, member string
		readable                   bool
	}{
		{"raid1 write-pending", "raid1", "write-pending", "in_sync", true},
		{"raid10 write-pending", "raid10", "write-pending", "in_sync", true},
		{"raid4 write-pending", "raid4", "write-pending", "in_sync", false},
		{"raid5 write-pending", "raid5", "write-pending", "in_sync", false},
		{"raid6 write-pending", "raid6", "write-pending", "in_sync", false},
		{"raid1 blocked member", "raid1", "active", "in_sync,blocked", true},
		{"raid5 blocked member", "raid5", "active", "in_sync,blocked", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{})
			fixtureNode(t, root, "sda", "8:0", nil)
			fixtureNode(t, root, "md0", "9:0", map[string]string{
				"md/array_state": tc.array, "md/dev-sda/state": tc.member, "md/dev-sda/slot": "0",
				"md/level": tc.level, "md/degraded": "1", "md/raid_disks": "2", "md/layout": "258",
			}, "sda")

			err := checker.CheckDeviceForRead(unix.Mkdev(9, 0))
			if tc.readable && err != nil || !tc.readable && !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("read: %v", err)
			}

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("write: %v", err)
			}
		})
	}
}

func TestAvailabilityMDRedundancy(t *testing.T) {
	for _, tc := range []struct {
		name, level, degraded, layout, disks string
		members                              []string // state of the member in each slot; "" if evicted
		ok                                   bool
	}{
		{"raid5 degraded", "raid5", "1", "2", "3", []string{"in_sync", "in_sync", ""}, true},
		{"raid5 failed", "raid5", "2", "2", "3", []string{"in_sync", "", ""}, false},
		{"raid4 failed", "raid4", "2", "0", "3", []string{"in_sync", "", ""}, false},
		{"raid6 degraded", "raid6", "2", "2", "4", []string{"in_sync", "in_sync", "", ""}, true},
		{"raid6 failed", "raid6", "3", "2", "4", []string{"in_sync", "", "", ""}, false},
		{"raid1 degraded", "raid1", "2", "0", "3", []string{"in_sync", "", ""}, true},
		{"raid10 near degraded", "raid10", "2", "258", "4", []string{"in_sync", "", "", "in_sync"}, true},
		{"raid10 near failed", "raid10", "2", "258", "4", []string{"in_sync", "in_sync", "", ""}, false},
		{"raid10 rebuilding member", "raid10", "2", "258", "4", []string{"in_sync", "in_sync", "spare", ""}, false},
		{"raid10 far failed", "raid10", "2", "513", "4", []string{"in_sync", "", "", "in_sync"}, false},
		{"raid10 reshape", "raid10", "2", "258", "4 (2)", []string{"in_sync", "in_sync", "", ""}, true},
		{"only the journal left", "raid5", "3", "2", "3", []string{"", "", "", "journal"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker, root := fixtureChecker(t, &statusFixture{})
			attrs := map[string]string{
				"md/array_state": "active", "md/level": tc.level, "md/degraded": tc.degraded,
				"md/layout": tc.layout, "md/raid_disks": tc.disks,
			}

			slaves := make([]string, 0, len(tc.members))

			for i, state := range tc.members {
				name, slot := fmt.Sprintf("sd%d", i), fmt.Sprint(i)

				switch state {
				case "":
					state, slot = "faulty", "none"
				case "journal":
					slot = "journal"
				}

				fixtureNode(t, root, name, fmt.Sprintf("8:%d", i), nil)
				attrs["md/dev-"+name+"/state"] = state
				attrs["md/dev-"+name+"/slot"] = slot
				slaves = append(slaves, name)
			}

			fixtureNode(t, root, "md0", "9:0", attrs, slaves...)

			err := checker.CheckDevice(unix.Mkdev(9, 0))
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, availability.ErrDeviceUnavailable) {
				t.Errorf("CheckDevice = %v, want success %t", err, tc.ok)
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("MD without healthy members: %v", err)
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

			if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("blocked assigned spare: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "devices", "md0", "md", "array_state"), []byte("write-pending\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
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

	if err := checker.CheckDevice(unix.Mkdev(9, 0)); !errors.Is(err, availability.ErrDeviceUnavailable) {
		t.Errorf("DRBD beneath failed MD member: %v", err)
	}
}

func TestAvailabilityRemovedDiskBelowFailedMember(t *testing.T) {
	status := &raidTableFixture{statusFixture: &statusFixture{targets: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "raid", Params: "raid1 2 AD 1/1 idle 0 0 -"}},
		"rimage":       {{Type: "linear"}},
	}}, tables: map[string][]devicemapper.Target{
		"raid-fixture": {{Type: "raid", Params: "raid1 1 128 2 - 8:16 - 253:2"}},
	}}

	checker, root := raidFixture(t, status, "live", "dm-2")
	fixtureNode(t, root, "dm-2", "253:2", map[string]string{"dm/uuid": "rimage", "dm/suspended": "0"}, "dead")
	fixtureNode(t, root, "md0", "9:0", map[string]string{
		"md/array_state": "active", "md/dev-live/state": "in_sync", "md/dev-dm-2/state": "faulty", "md/dev-dm-2/slot": "none",
	}, "live", "dm-2")
	fixtureRemove(t, root, "dead", "8:32")

	for name, dev := range map[string]uint64{"raid": unix.Mkdev(253, 0), "md": unix.Mkdev(9, 0)} {
		if err := checker.CheckDevice(dev); err != nil {
			t.Errorf("%s with a removed disk below the failed member: %v", name, err)
		}
	}

	if err := checker.CheckDevice(unix.Mkdev(253, 2)); err == nil {
		t.Error("map on a removed disk admitted")
	}
}
