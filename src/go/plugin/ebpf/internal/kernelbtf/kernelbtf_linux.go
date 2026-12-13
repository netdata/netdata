// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

package kernelbtf

/*
#include "../bpf_object.h"
*/
import "C"

import (
	"fmt"
	"os"
)

// Require checks the running kernel's BTF before resolving targets or probing BPF capabilities.
// Libbpf parses the same file when applying CO-RE relocations.
func Require() error {
	file, err := os.Open(C.ND_KERNEL_BTF_PATH)
	if err != nil {
		return fmt.Errorf("running-kernel BTF is required: %w", err)
	}
	return file.Close()
}
