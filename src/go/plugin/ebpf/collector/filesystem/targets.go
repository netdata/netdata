// SPDX-License-Identifier: GPL-3.0-or-later

package filesystem

import "slices"

type driver struct {
	name    string
	methods [4]string // read, write, open and fsync (getattr for NFS)
}

var drivers = [...]driver{
	{"ext4", [4]string{"ext4_file_read_iter", "ext4_file_write_iter", "ext4_file_open", "ext4_sync_file"}},
	{"xfs", [4]string{"xfs_file_read_iter", "xfs_file_write_iter", "xfs_file_open", "xfs_file_fsync"}},
	{"btrfs", [4]string{"btrfs_file_read_iter", "btrfs_file_write_iter", "btrfs_file_open", "btrfs_sync_file"}},
	{"nfs", [4]string{"nfs_file_read", "nfs_file_write", "nfs_file_open", "nfs_getattr"}},
	{"zfs", [4]string{"zpl_iter_read", "zpl_iter_write", "zpl_open", "zpl_fsync"}},
}

var operations = [...]string{"read", "write", "open", "sync"}

func knownFilesystem(name string) bool {
	return slices.ContainsFunc(drivers[:], func(d driver) bool { return d.name == name })
}

type target struct {
	filesystem string
	operation  string
	slot       int
	symbols    []string
}

func mountedTargets(selected []string, mounted map[string]bool) []target {
	var targets []target
	for i, d := range drivers {
		nfs4 := d.name == "nfs" && mounted["nfs4"]
		if (!mounted[d.name] && !nfs4) || !slices.Contains(selected, d.name) {
			continue
		}
		for j, symbol := range d.methods {
			op := operations[j]
			symbols := []string{symbol}
			if d.name == "nfs" && op == "sync" {
				op = "getattr"
			}
			if nfs4 && op == "open" {
				symbols = []string{"nfs4_file_open"}
				if mounted["nfs"] {
					symbols = append(symbols, symbol)
				}
			}
			targets = append(targets, target{d.name, op, i*len(d.methods) + j, symbols})
		}
	}
	return targets
}
