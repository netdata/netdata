// SPDX-License-Identifier: GPL-3.0-or-later

package irq

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const interruptCPUHeader = "           CPU0       CPU2\n"

func TestDeviceInventoryHandlerMetadata(t *testing.T) {
	inventory := deviceInventory{
		path:      filepath.Join(t.TempDir(), "interrupts"),
		sysfsPath: t.TempDir(),
	}
	const interrupts = interruptCPUHeader +
		// Debian 6.12 KVM guest with two virtio-block functions using INTx.
		" 21:          6          0   IO-APIC  21-fasteoi   virtio0, virtio1\n" +
		" 27:          9         10   GICv3     27 Level    arch_timer\n" +
		" 40:          0          0   None\n" +
		"240:          1          2   PCI-MSI 1572864-edge mlx5_comp40@pci:0000:86:00.0\n" +
		"250:1234567890          4   PCI-MSI 5242880-edge   nvme 0 io5\n" +
		"70000:        3          2   PCI-MSI 1572864-edge virtio0-req.0\n" +
		"LOC:          1          2   Local timer interrupts\n" +
		"IPI1:1282597797 1221739692   Function call interrupts\n" +
		"ERR:          0\n"
	require.NoError(t, os.WriteFile(inventory.path, []byte(interrupts), 0600))
	writeIRQActions(t, inventory.sysfsPath, 21, "virtio0,virtio1\n")
	writeIRQActions(t, inventory.sysfsPath, 27, "arch_timer\n")
	writeIRQActions(t, inventory.sysfsPath, 40, "")
	writeIRQActions(t, inventory.sysfsPath, 240, "mlx5_comp40@pci:0000:86:00.0\n")
	writeIRQActions(t, inventory.sysfsPath, 250, "nvme 0 io5\n")
	writeIRQActions(t, inventory.sysfsPath, 70000, "virtio0-req.0\n")

	raw := map[uint32]uint64{21: 8, 27: 31, 40: 0, 240: 76, 250: 78, 70000: 99, 404: 7}
	devices, stale, err := inventory.sample(raw)
	require.NoError(t, err)
	assert.ElementsMatch(t, []deviceTime{
		{number: 21, handlers: "virtio0,virtio1"},
		{number: 27, handlers: "arch_timer"},
		{number: 40},
		{number: 240, handlers: "mlx5_comp40@pci:0000:86:00.0"},
		{number: 250, handlers: "nvme 0 io5"},
		{number: 70000, handlers: "virtio0-req.0"},
	}, devices)
	assert.Equal(t, []uint32{404}, stale)
}

func TestDeviceInventorySharedActionChange(t *testing.T) {
	inventory := deviceInventory{
		path:      filepath.Join(t.TempDir(), "interrupts"),
		sysfsPath: t.TempDir(),
	}
	const prefix = interruptCPUHeader + " 28:   1          2   IO-APIC  28-fasteoi   "
	const original = prefix + "net  irq:1, virtio1\n"
	const reused = prefix + "net irq:1, virtio1\n"
	require.NoError(t, os.WriteFile(inventory.path, []byte(original), 0600))
	writeIRQActions(t, inventory.sysfsPath, 28, "net  irq:1,virtio1\n")
	devices, _, err := inventory.sample(map[uint32]uint64{28: 100})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 28, handlers: "net  irq:1,virtio1"}}, devices)

	devices, _, err = inventory.sample(map[uint32]uint64{28: 200})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 28, handlers: "net  irq:1,virtio1", nanoseconds: 100}}, devices)

	require.NoError(t, os.WriteFile(inventory.path, []byte(reused), 0600))
	writeIRQActions(t, inventory.sysfsPath, 28, "net irq:1,virtio1\n")
	devices, stale, err := inventory.sample(map[uint32]uint64{28: 300})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 28, handlers: "net irq:1,virtio1"}}, devices)
	assert.Empty(t, stale)
}

func TestDeviceInventoryRetriesUnavailableActions(t *testing.T) {
	inventory := deviceInventory{
		path:      filepath.Join(t.TempDir(), "interrupts"),
		sysfsPath: t.TempDir(),
	}
	const interrupts = interruptCPUHeader + " 9:        1          2   IO-APIC   9-fasteoi   acpi, eth0\n"
	require.NoError(t, os.WriteFile(inventory.path, []byte(interrupts), 0600))
	devices, _, err := inventory.sample(map[uint32]uint64{9: 100})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9}}, devices)

	writeIRQActions(t, inventory.sysfsPath, 9, "acpi,et")
	devices, _, err = inventory.sample(map[uint32]uint64{9: 200})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9, nanoseconds: 100}}, devices)

	writeIRQActions(t, inventory.sysfsPath, 9, "")
	devices, _, err = inventory.sample(map[uint32]uint64{9: 220})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9, nanoseconds: 120}}, devices)

	writeIRQActions(t, inventory.sysfsPath, 9, "acpi,eth0\n")
	devices, _, err = inventory.sample(map[uint32]uint64{9: 300})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9, handlers: "acpi,eth0", nanoseconds: 200}}, devices)

	const replacement = interruptCPUHeader + " 9:        2          2   IO-APIC   9-fasteoi   acpi, eth1\n"
	require.NoError(t, os.WriteFile(inventory.path, []byte(replacement), 0600))
	actions := filepath.Join(inventory.sysfsPath, "9", "actions")
	require.NoError(t, os.Rename(actions, actions+".unavailable"))
	devices, stale, err := inventory.sample(map[uint32]uint64{9: 400})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9}}, devices)
	assert.Empty(t, stale)
}

func writeIRQActions(t *testing.T, root string, number uint32, actions string) {
	t.Helper()
	path := filepath.Join(root, strconv.FormatUint(uint64(number), 10))
	require.NoError(t, os.MkdirAll(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "actions"), []byte(actions), 0600))
}

func TestDeviceInventoryContinuity(t *testing.T) {
	inventory := deviceInventory{
		path:      filepath.Join(t.TempDir(), "interrupts"),
		sysfsPath: t.TempDir(),
	}
	for _, step := range []struct {
		name        string
		row         string
		raw         map[uint32]uint64
		nanoseconds uint64
		stale       bool
	}{
		{
			name: "first observation",
			row:  "  9:          1          2   IO-APIC   9-fasteoi   acpi, eth0\n",
			raw:  map[uint32]uint64{9: 31000},
		},
		{
			name:        "same actions with new counts and padding",
			row:         "  9:       1001          2   IO-APIC      9-fasteoi   acpi, eth0\n",
			raw:         map[uint32]uint64{9: 32500},
			nanoseconds: 1500,
		},
		{
			name: "first shared action changed",
			row:  "  9:       1001         16   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:  map[uint32]uint64{9: 40000},
		},
		{
			name:        "new identity accumulates independently",
			row:         "  9:       1002         16   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:         map[uint32]uint64{9: 44000},
			nanoseconds: 4000,
		},
		{
			name: "raw total dropped but exceeds the previous origin",
			row:  "  9:       1002         17   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:  map[uint32]uint64{9: 41000},
		},
		{
			name:        "grows from the new raw origin",
			row:         "  9:       1003         17   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:         map[uint32]uint64{9: 42000},
			nanoseconds: 1000,
		},
		{
			name:  "confirmed removal",
			raw:   map[uint32]uint64{9: 42000},
			stale: true,
		},
		{
			name: "same descriptor reappears",
			row:  "  9:          0          1   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:  map[uint32]uint64{9: 45000},
		},
		{
			name: "no kernel entry this cycle",
			row:  "  9:          0          1   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
		},
		{
			name: "kernel entry reappears",
			row:  "  9:          0          2   IO-APIC   9-fasteoi   i801_smbus, eth0\n",
			raw:  map[uint32]uint64{9: 47000},
		},
	} {
		t.Run(step.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(inventory.path, []byte(interruptCPUHeader+step.row), 0600))
			sysfsIRQ := filepath.Join(inventory.sysfsPath, "9")
			if step.stale {
				require.NoError(t, os.Rename(sysfsIRQ, sysfsIRQ+".retired"))
			} else if step.row != "" {
				require.NoError(t, os.MkdirAll(sysfsIRQ, 0700))
			}
			devices, stale, err := inventory.sample(step.raw)
			require.NoError(t, err)
			switch {
			case step.stale:
				assert.Empty(t, devices)
				assert.Equal(t, []uint32{9}, stale)
			case len(step.raw) == 0:
				assert.Empty(t, devices)
				assert.Empty(t, stale)
			default:
				assert.Equal(t, []deviceTime{{number: 9, nanoseconds: step.nanoseconds}}, devices)
				assert.Empty(t, stale)
			}
		})
	}
}

func TestDeviceInventoryChecksSysfsBeforePruning(t *testing.T) {
	tests := map[string]struct {
		setup func(t *testing.T, path string)
		stale []uint32
	}{
		"hidden and retired descriptors": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.MkdirAll(filepath.Join(path, "4"), 0700))
			},
			stale: []uint32{51},
		},
		"missing directory": {},
		"parent is a regular file": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.WriteFile(path, nil, 0600))
			},
		},
		"unreadable directory": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.Mkdir(path, 0000))
				t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0700)) })
				dir, err := os.Open(path)
				if err == nil {
					require.NoError(t, dir.Close())
					t.Skip("test process can read directories without permission bits")
				}
				require.ErrorIs(t, err, os.ErrPermission)
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			inventory := deviceInventory{
				path:      filepath.Join(dir, "interrupts"),
				sysfsPath: filepath.Join(dir, "irq"),
			}
			if tc.setup != nil {
				tc.setup(t, inventory.sysfsPath)
			}
			const interrupts = interruptCPUHeader +
				" 27:        9         10   GICv3     27 Level   arch_timer\n" +
				"IPI0:       5          6   Rescheduling interrupts\n" +
				"Err:          0\n"
			require.NoError(t, os.WriteFile(inventory.path, []byte(interrupts), 0600))
			_, _, err := inventory.sample(map[uint32]uint64{27: 100})
			require.NoError(t, err)

			devices, stale, err := inventory.sample(map[uint32]uint64{4: 456, 27: 300, 51: 123})
			require.NoError(t, err)
			assert.Equal(t, []deviceTime{{number: 27, nanoseconds: 200}}, devices)
			assert.ElementsMatch(t, tc.stale, stale)
		})
	}
}

func TestDeviceInventoryRejectsIncompleteSnapshots(t *testing.T) {
	const goodRow = " 9:        1          2   IO-APIC   9-fasteoi   acpi\n"
	for name, broken := range map[string]string{
		"empty":                  "",
		"missing CPU header":     goodRow,
		"duplicate CPUs":         " CPU0 CPU0\n" + goodRow,
		"unterminated final row": interruptCPUHeader + goodRow + "10: 1 11 IO-APIC",
		"truncated counters":     interruptCPUHeader + "10: 1 IO-APIC 10-fasteoi uhci_hcd\n",
		"missing descriptor":     interruptCPUHeader + "10: 1 11\n",
		"duplicate device rows":  interruptCPUHeader + goodRow + goodRow,
		"invalid device number":  interruptCPUHeader + "4294967296: 1 2 IO-APIC 9-fasteoi acpi\n",
		"mixed device label":     interruptCPUHeader + "9Err: 1 2 IO-APIC 9-fasteoi acpi\n",
		"malformed vector":       interruptCPUHeader + "IPI1:garbage 11 12 Function call interrupts\n",
		"malformed ARM errors":   interruptCPUHeader + "Err:          garbage\n",
		"colonless row":          interruptCPUHeader + "10 1 11 IO-APIC 10-fasteoi uhci_hcd\n",
	} {
		t.Run(name, func(t *testing.T) {
			inventory := deviceInventory{
				path:      filepath.Join(t.TempDir(), "interrupts"),
				sysfsPath: t.TempDir(),
			}
			require.NoError(t, os.WriteFile(inventory.path, []byte(interruptCPUHeader+goodRow), 0600))
			_, _, err := inventory.sample(map[uint32]uint64{9: 100})
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(inventory.path, []byte(broken), 0600))
			devices, stale, err := inventory.sample(map[uint32]uint64{9: 200})
			require.Error(t, err)
			assert.Empty(t, devices)
			assert.Empty(t, stale)

			require.NoError(t, os.WriteFile(inventory.path, []byte(interruptCPUHeader+goodRow), 0600))
			devices, stale, err = inventory.sample(map[uint32]uint64{9: 300})
			require.NoError(t, err)
			assert.Equal(t, []deviceTime{{number: 9}}, devices)
			assert.Empty(t, stale)
		})
	}
}

func TestDeviceInventoryUnavailable(t *testing.T) {
	inventory := deviceInventory{
		path:      filepath.Join(t.TempDir(), "interrupts"),
		sysfsPath: t.TempDir(),
	}
	const interrupts = interruptCPUHeader + " 9:        1          2   IO-APIC   9-fasteoi   acpi\n"
	require.NoError(t, os.WriteFile(inventory.path, []byte(interrupts), 0600))
	_, _, err := inventory.sample(map[uint32]uint64{9: 100})
	require.NoError(t, err)

	path := inventory.path
	inventory.path = filepath.Join(filepath.Dir(path), "missing")
	devices, stale, err := inventory.sample(map[uint32]uint64{9: 200})
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, devices)
	assert.Empty(t, stale)

	inventory.path = path
	devices, stale, err = inventory.sample(map[uint32]uint64{9: 300})
	require.NoError(t, err)
	assert.Equal(t, []deviceTime{{number: 9}}, devices)
	assert.Empty(t, stale)
}
