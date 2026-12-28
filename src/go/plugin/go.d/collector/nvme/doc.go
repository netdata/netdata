// SPDX-License-Identifier: GPL-3.0-or-later

// Package nvme monitors NVMe SSD health from the controller SMART logs that nvme-cli reads through ndsudo.
// The collector builds only on Linux and BSD; this file keeps the package importable everywhere.
package nvme
