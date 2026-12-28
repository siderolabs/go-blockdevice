// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package block_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/siderolabs/go-blockdevice/v2/block"
)

func TestCheckAvailabilityPathValidation(t *testing.T) {
	regular := filepath.Join(t.TempDir(), "regular")
	require.NoError(t, os.WriteFile(regular, nil, 0o644))

	require.ErrorIs(t, block.CheckAvailability(regular+"-missing"), os.ErrNotExist)
	require.ErrorContains(t, block.CheckAvailability(regular), "not a block device")
}
