// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package devicemapper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/go-blockdevice/v2/devicemapper"
)

func TestMultipathStatusPathsIncludeFailed(t *testing.T) {
	got, err := devicemapper.MultipathStatusPaths("2 0 0 0 2 1 E 0 2 0 8:16 A 0 147:1 F 2 D 0 1 0 8:32 A 0")
	require.NoError(t, err)
	assert.Equal(t, []devicemapper.MultipathPath{
		{Device: "8:16", Active: true},
		{Device: "147:1"},
		{Device: "8:32", Active: true},
	}, got)
}

func TestMultipathActivePaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		params string
		want   []string
	}{
		{
			name:   "empty map",
			params: "2 0 0 0 0 0",
		},
		{
			name:   "failed path in active group",
			params: "2 0 0 0 1 1 A 0 2 0 8:16 F 4 8:17 A 0",
			want:   []string{"8:17"},
		},
		{
			name:   "active path in enabled and disabled groups",
			params: "2 0 0 0 2 1 E 0 1 0 8:1 A 0 D 0 1 0 8:2 A 0",
			want:   []string{"8:1", "8:2"},
		},
		{
			name:   "counted selector status arguments",
			params: "2 1 9 0 1 1 E 0 2 2 8:1 A 0 -12 100 8:2 F 13 0 100",
			want:   []string{"8:1"},
		},
		{
			name:   "multiple priority group initializations",
			params: "2 0 4294967295 0 1 1 E 0 1 0 8:1 A 0",
			want:   []string{"8:1"},
		},
		{
			name:   "all paths failed",
			params: "2 0 0 0 1 1 A 0 1 0 8:1 F 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := devicemapper.MultipathActivePaths(tc.params)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMultipathActivePathsTruncated(t *testing.T) {
	t.Parallel()

	fields := strings.Fields("2 1 4 0 2 1 E 0 1 0 8:16 A 0 D 0 1 0 8:17 F 2")

	for end := range fields {
		got, err := devicemapper.MultipathActivePaths(strings.Join(fields[:end], " "))
		require.Error(t, err, "prefix of %d fields", end)
		assert.Empty(t, got, "prefix of %d fields", end)
	}
}

func TestMultipathActivePathsMalformed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		params string
	}{
		{"empty", ""},
		{"feature count", "3 0 0 0 0"},
		{"handler count", "2 0 0 1 0"},
		{"handler count is INFO-only", "2 0 0 1 handler 1 1 E 0 1 0 8:1 A 0"},
		{"group count", "2 0 0 0 2 1 E 0 1 0 8:1 A 0"},
		{"table params are not INFO", "0 0 1 1 round-robin 0 1 1 8:1 1000"},
		{"initial group", "2 0 0 0 1 2 E 0 1 0 8:1 A 0"},
		{"missing group", "2 0 0 0 1 1"},
		{"invalid group state", "2 0 0 0 1 1 F 0 1 0 8:1 A 0"},
		{"missing selector arguments", "2 0 0 0 1 1 E 2 arg 1 0 8:1 A 0"},
		{"missing path", "2 0 0 0 1 1 E 0 1 0"},
		{"missing path argument", "2 0 0 0 1 1 E 0 1 1 8:1 A 0"},
		{"partial active result then truncated group", "2 0 0 0 2 1 E 0 1 0 8:1 A 0 D"},
		{"invalid path state", "2 0 0 0 1 1 E 0 1 0 8:1 D 0"},
		{"invalid device", "2 0 0 0 1 1 E 0 1 0 /dev/sda A 0"},
		{"invalid device numbers", "2 0 0 0 1 1 E 0 1 0 8:bad A 0"},
		{"signed device number", "2 0 0 0 1 1 E 0 1 0 +8:1 A 0"},
		{"overflowing device number", "2 0 0 0 1 1 E 0 1 0 4294967296:1 A 0"},
		{"invalid fail count", "2 0 0 0 1 1 E 0 1 0 8:1 A bad"},
		{"signed fail count", "2 0 0 0 1 1 E 0 1 0 8:1 A +1"},
		{"invalid queue state", "2 2 0 0 0 0"},
		{"negative queue state", "2 -1 0 0 0 0"},
		{"non-numeric init count", "2 0 bad 0 0 0"},
		{"negative count", "-1 0 0 0 0"},
		{"signed count", "+2 0 0 0 0 0"},
		{"too many groups", "2 0 0 0 1025 1"},
		{"zero paths in group", "2 0 0 0 1 1 E 0 0 0"},
		{"huge count", "999999999999999999999999999 0 0 0 0"},
		{"trailing token", "2 0 0 0 0 garbage"},
		{"oversized input", strings.Repeat("x", 4*1024*1024+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := devicemapper.MultipathActivePaths(tc.params)
			require.Error(t, err)
			assert.Empty(t, got)
		})
	}
}
