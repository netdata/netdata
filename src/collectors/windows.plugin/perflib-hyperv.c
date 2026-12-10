// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"
#include "perflib-rrd.h"

#define HYPERV "hyperv"
#define HYPERV_MODULE "PerflibHyperV"

// An instance is removed (its charts obsoleted) after this many consecutive collections without it.
#define HYPERV_MISSING_CYCLES 12

// Per-instance state; the first member of every Hyper-V dictionary value.
struct hyperv_instance {
    uint32_t last_seen;
    uint8_t missing_cycles;
    struct perflib_instance_charts charts;
};

// Storage latency: average timer counters, published in microseconds (0 when the two samples cannot form an
// interval).
static bool hyperv_storage_latency_values(
    const struct perflib_chart *chart,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    for (size_t d = 0; d < chart->dim_count; d++) {
        double ms;
        perflib_average_timer_ms(&counters[d], &ms);
        values[d] = (collected_number)(ms * USEC_PER_MS);
    }
    return true;
}

static const struct perflib_chart hyperv_memory_charts[] = {
    {.type = "vm_memory_physical",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_physical",
     .title = "VM assigned memory",
     .units = "bytes",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_PHYSICAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Physical Memory", "assigned", 1024 * 1024, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_memory_physical_guest_visible",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_physical_guest_visible",
     .title = "VM guest visible memory",
     .units = "bytes",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_PHYSICAL_GUEST_VISIBLE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Guest Visible Physical Memory", "visible", 1024 * 1024, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Guest Available Memory", "available", 1024 * 1024, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_memory_pressure_current",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_pressure_current",
     .title = "VM Memory Pressure",
     .units = "percentage",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_PRESSURE_CURRENT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current Pressure", "pressure", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_memory_pressure_limits",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_pressure_limits",
     .title = "VM memory pressure limits",
     .units = "percentage",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_PRESSURE_LIMITS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Maximum Pressure", "max", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Minimum Pressure", "min", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_memory_operations",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_operations",
     .title = "VM dynamic memory operations",
     .units = "operations/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_OPERATIONS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Memory Add Operations", "add", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Memory Remove Operations", "remove", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_memory_added_removed",
     .family = HYPERV,
     .context = HYPERV ".vm_memory_added_removed",
     .title = "VM dynamic memory adjustments",
     .units = "bytes/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_MEMORY_ADDED_REMOVED,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Added Memory", "added", 1024 * 1024, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Removed Memory", "removed", -(1024 * 1024), 1, RRD_ALGORITHM_INCREMENTAL))},
};

static const struct perflib_chart hyperv_vid_partition_charts[] = {
    {.type = "vm_vid_physical_pages_allocated",
     .family = HYPERV,
     .context = HYPERV ".vm_vid_physical_pages_allocated",
     .title = "VM physical pages allocated",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_VID_PHYSICAL_PAGES_ALLOCATED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Physical Pages Allocated", "allocated", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_vid_remote_physical_pages",
     .family = HYPERV,
     .context = HYPERV ".vm_vid_remote_physical_pages",
     .title = "VM physical pages not allocated from the preferred NUMA node",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_VID_REMOTE_PHYSICAL_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Remote Physical Pages", "remote_physical", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_vid_preferred_numa_node",
     .family = HYPERV,
     .context = HYPERV ".vm_vid_preferred_numa_node",
     .title = "VM preferred NUMA node index",
     .units = "node",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_VID_PREFERRED_NUMA_NODE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Preferred NUMA Node Index", "index", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
};

static struct perflib_chart hyperv_health_charts[] = {
    {.id = "hyperv_health_status",
     .family = HYPERV,
     .context = HYPERV ".vms_health",
     .title = "Virtual machines health status",
     .units = "vms",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VMS_HEALTH,
     .chart_type = RRDSET_TYPE_STACKED,
     PERFLIB_DIMS(
         PERFLIB_DIM("Health Ok", "ok", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Health Critical", "critical", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
};

static const struct perflib_chart hyperv_root_partition_charts[] = {
    {.type = "root_partition_device_space_pages",
     .family = HYPERV,
     .context = HYPERV ".root_partition_device_space_pages",
     .title = "Root partition device space pages",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEVICE_SPACE_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("4K device pages", "4K", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("2M device pages", "2M", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("1G device pages", "1G", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_gpa_space_pages",
     .family = HYPERV,
     .context = HYPERV ".root_partition_gpa_space_pages",
     .title = "Root partition GPA space pages",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_GPA_SPACE_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("4K GPA pages", "4K", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("2M GPA pages", "2M", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("1G GPA pages", "1G", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_gpa_space_modifications",
     .family = HYPERV,
     .context = HYPERV ".root_partition_gpa_space_modifications",
     .title = "Root partition GPA space modifications",
     .units = "modifications/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_GPA_SPACE_MODIFICATIONS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("GPA Space Modifications/sec", "gpa", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "root_partition_attached_devices",
     .family = HYPERV,
     .context = HYPERV ".root_partition_attached_devices",
     .title = "Root partition attached devices",
     .units = "devices",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_ATTACHED_DEVICES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Attached Devices", "attached", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_deposited_pages",
     .family = HYPERV,
     .context = HYPERV ".root_partition_deposited_pages",
     .title = "Root partition deposited pages",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEPOSITED_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Deposited Pages", "gpa", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_device_dma_errors",
     .family = HYPERV,
     .context = HYPERV ".root_partition_device_dma_errors",
     .title = "Root partition illegal DMA requests",
     .units = "requests",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEVICE_DMA_ERRORS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Device DMA Errors", "illegal_dma", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_device_interrupt_errors",
     .family = HYPERV,
     .context = HYPERV ".root_partition_device_interrupt_errors",
     .title = "Root partition illegal interrupt requests",
     .units = "requests",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEVICE_INTERRUPT_ERRORS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Device Interrupt Errors", "illegal_interrupt", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_device_interrupt_mappings",
     .family = HYPERV,
     .context = HYPERV ".root_partition_device_interrupt_mappings",
     .title = "Root partition device interrupt mappings",
     .units = "mappings",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEVICE_INTERRUPT_MAPPINGS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Device Interrupt Mappings", "mappings", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_device_interrupt_throttle_events",
     .family = HYPERV,
     .context = HYPERV ".root_partition_device_interrupt_throttle_events",
     .title = "Root partition throttled interrupts",
     .units = "events",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_DEVICE_INTERRUPT_THROTTLE_EVENTS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Device Interrupt Throttle Events", "throttling", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_gpa_pages",
     .family = HYPERV,
     .context = HYPERV ".root_partition_gpa_pages",
     .title = "Root partition GPA pages",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_GPA_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("GPA Pages", "gpa", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_io_tlb_flush_cost",
     .family = HYPERV,
     .context = HYPERV ".root_partition_io_tlb_flush_cost",
     .title = "Root partition I/O TLB flush cost",
     .units = "ns",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_IO_TLB_FLUSH_COST,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("I/O TLB Flush Cost", "cost", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_io_tlb_flush",
     .family = HYPERV,
     .context = HYPERV ".root_partition_io_tlb_flush",
     .title = "Root partition flushes of I/O TLBs",
     .units = "flushes/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_IO_TLB_FLUSH,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("I/O TLB Flushes/sec", "gpa", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "root_partition_address_space",
     .family = HYPERV,
     .context = HYPERV ".root_partition_address_space",
     .title = "Root partition address spaces in the virtual TLB",
     .units = "address spaces",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_ADDRESS_SPACE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Address Spaces", "address_spaces", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_recommended_virtual_tlb_size",
     .family = HYPERV,
     .context = HYPERV ".root_partition_recommended_virtual_tlb_size",
     .title = "Root partition recommended virtual TLB size",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_RECOMMENDED_VIRTUAL_TLB_SIZE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Recommended Virtual TLB Size", "recommended", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_skipped_timer_ticks",
     .family = HYPERV,
     .context = HYPERV ".root_partition_skipped_timer_ticks",
     .title = "Root partition skipped timer ticks",
     .units = "ticks",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_SKIPPED_TIMER_TICKS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Skipped Timer Ticks", "skipped", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_virtual_tlb_pages",
     .family = HYPERV,
     .context = HYPERV ".root_partition_virtual_tlb_pages",
     .title = "Root partition pages used by the virtual TLB",
     .units = "pages",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_VIRTUAL_TLB_PAGES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Virtual TLB Pages", "used", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "root_partition_virtual_tlb_flush_entries",
     .family = HYPERV,
     .context = HYPERV ".root_partition_virtual_tlb_flush_entries",
     .title = "Root partition flushes of entire virtual TLB",
     .units = "flushes/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_ROOT_PARTITION_VIRTUAL_TLB_FLUSH_ENTRIES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Virtual TLB Flush Entires/sec", "flushes", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
};

static const struct perflib_chart hyperv_storage_device_charts[] = {
    {.type = "vm_storage_device_operations",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_operations",
     .title = "VM storage device IOPS",
     .units = "operations/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_OPERATIONS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Read Count", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Write Count", "write", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_storage_device_bytes",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_bytes",
     .title = "VM storage device IO",
     .units = "bytes/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_BYTES,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Read Bytes/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Write Bytes/sec", "write", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_storage_device_errors",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_errors",
     .title = "VM storage device errors",
     .units = "errors/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_ERRORS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Error Count", "errors", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_storage_device_queue_length",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_queue_length",
     .title = "VM storage device queue length",
     .units = "requests",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_QUEUE_LENGTH,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Queue Length", "device", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Lower Queue Length", "lower", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_storage_device_latency",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_latency",
     .title = "VM storage device latency",
     .units = "seconds",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_LATENCY,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = hyperv_storage_latency_values,
     PERFLIB_DIMS(
         PERFLIB_DIM("Latency", "device", 1, 1000000, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Lower Latency", "lower", 1, 1000000, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_storage_device_throughput",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_throughput",
     .title = "VM storage device throughput",
     .units = "transfers/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_THROUGHPUT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Throughput", "throughput", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_storage_device_normalized_throughput",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_normalized_throughput",
     .title = "VM storage device normalized throughput",
     .units = "transfers",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_NORMALIZED_THROUGHPUT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Normalized Throughput", "normalized", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.type = "vm_storage_device_io_quota_replenishment_rate",
     .family = HYPERV,
     .context = HYPERV ".vm_storage_device_io_quota_replenishment_rate",
     .title = "VM storage device IO quota replenishment rate",
     .units = "quota",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_STORAGE_DEVICE_IO_QUOTA_REPLENISHMENT_RATE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("IO Quota Replenishment Rate", "replenishment", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
};

static const struct perflib_chart hyperv_switch_charts[] = {
    {.type = "vswitch_total_traffic",
     .family = HYPERV,
     .context = HYPERV ".vswitch_total_traffic",
     .title = "Virtual switch total traffic",
     .units = "kilobits/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_TOTAL_TRAFFIC,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Bytes/sec", "total", 8, 1000, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_traffic",
     .family = HYPERV,
     .context = HYPERV ".vswitch_traffic",
     .title = "Virtual switch traffic",
     .units = "kilobits/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_TRAFFIC,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Bytes Received/sec", "received", 8, 1000, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Bytes Sent/sec", "sent", -8, 1000, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_total_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_total_packets",
     .title = "Virtual switch total packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_TOTAL_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Packets/sec", "total", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_packets",
     .title = "Virtual switch packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_directed_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_directed_packets",
     .title = "Virtual switch directed packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_DIRECTED_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Directed Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Directed Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_broadcast_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_broadcast_packets",
     .title = "Virtual switch broadcast packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_BROADCAST_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Broadcast Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Broadcast Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_multicast_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_multicast_packets",
     .title = "Virtual switch multicast packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_MULTICAST_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Multicast Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Multicast Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_dropped_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_dropped_packets",
     .title = "Virtual switch dropped packets",
     .units = "drops/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_DROPPED_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Dropped Packets Incoming/sec", "incoming", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Dropped Packets Outgoing/sec", "outgoing", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_extensions_dropped_packets",
     .family = HYPERV,
     .context = HYPERV ".vswitch_extensions_dropped_packets",
     .title = "Virtual switch extensions dropped packets",
     .units = "drops/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_EXTENSIONS_DROPPED_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Extensions Dropped Packets Incoming/sec", "incoming", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Extensions Dropped Packets Outgoing/sec", "outgoing", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_packets_flooded",
     .family = HYPERV,
     .context = HYPERV ".vswitch_packets_flooded",
     .title = "Virtual switch flooded packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_PACKETS_FLOODED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Packets Flooded", "flooded", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_learned_mac_addresses",
     .family = HYPERV,
     .context = HYPERV ".vswitch_learned_mac_addresses",
     .title = "Virtual switch learned MAC addresses",
     .units = "mac addresses/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_LEARNED_MAC_ADDRESSES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Learned Mac Addresses", "learned", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_purged_mac_addresses",
     .family = HYPERV,
     .context = HYPERV ".vswitch_purged_mac_addresses",
     .title = "Virtual switch purged MAC addresses",
     .units = "mac addresses/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_PURGED_MAC_ADDRESSES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Purged Mac Addresses", "purged", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_send_channel_moves",
     .family = HYPERV,
     .context = HYPERV ".vswitch_send_channel_moves",
     .title = "Virtual switch send channel moves",
     .units = "moves/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_SEND_CHANNEL_MOVES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Number of Send Channel Moves/sec", "moves", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vswitch_vmq_moves",
     .family = HYPERV,
     .context = HYPERV ".vswitch_vmq_moves",
     .title = "Virtual switch VMQ moves",
     .units = "moves/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VSWITCH_VMQ_MOVES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Number of VMQ Moves/sec", "moves", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
};

static const struct perflib_chart hyperv_network_adapter_charts[] = {
    {.type = "vm_net_interface_packets_dropped",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_packets_dropped",
     .title = "VM interface packets dropped",
     .units = "drops/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_PACKETS_DROPPED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Dropped Packets Incoming/sec", "incoming", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Dropped Packets Outgoing/sec", "outgoing", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_packets",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_packets",
     .title = "VM interface packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_traffic",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_traffic",
     .title = "VM interface traffic",
     .units = "kilobits/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_TRAFFIC,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Bytes Received/sec", "received", 8, 1000, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Bytes Sent/sec", "sent", -8, 1000, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_ipsec_traffic",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_ipsec_traffic",
     .title = "VM interface IPSec traffic",
     .units = "kilobits/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_IPSEC_TRAFFIC,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("IPsec offload Bytes Receive/sec", "received", 8, 1000, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("IPsec offload Bytes Sent/sec", "sent", -8, 1000, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_directed_packets",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_directed_packets",
     .title = "VM interface directed packets",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_DIRECTED_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Directed Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Directed Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_broadcast_packets",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_broadcast_packets",
     .title = "VM interface broadcast",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_BROADCAST_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Broadcast Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Broadcast Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_net_interface_multicast_packets",
     .family = HYPERV,
     .context = HYPERV ".vm_net_interface_multicast_packets",
     .title = "VM interface multicast",
     .units = "packets/s",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_NET_INTERFACE_MULTICAST_PACKETS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Multicast Packets Received/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Multicast Packets Sent/sec", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
};

// Virtual Processor counters, summed per VM (see hyperv_collect_processors()).
#define HYPERV_VP_TOTAL_RUN_TIME "% Total Run Time"
#define HYPERV_VP_GUEST_RUN_TIME "% Guest Run Time"
#define HYPERV_VP_HYPERVISOR_RUN_TIME "% Hypervisor Run Time"
#define HYPERV_VP_REMOTE_RUN_TIME "% Remote Run Time"

static const struct perflib_chart hyperv_processor_charts[] = {
    {.type = "vm_cpu_usage",
     .family = HYPERV,
     .context = HYPERV ".vm_cpu_usage",
     .title = "VM CPU usage",
     .units = "percentage",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_CPU_USAGE,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM(HYPERV_VP_TOTAL_RUN_TIME, "usage", 1, 100000, RRD_ALGORITHM_INCREMENTAL))},
    {.type = "vm_cpu_usage_by_run_context",
     .family = HYPERV,
     .context = HYPERV ".vm_cpu_usage_by_run_context",
     .title = "VM CPU usage by run context",
     .units = "percentage",
     .priority = NETDATA_CHART_PRIO_WINDOWS_HYPERV_VM_CPU_USAGE_BY_RUN_CONTEXT,
     .chart_type = RRDSET_TYPE_STACKED,
     PERFLIB_DIMS(
         PERFLIB_DIM(HYPERV_VP_GUEST_RUN_TIME, "guest", 1, 100000, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM(HYPERV_VP_HYPERVISOR_RUN_TIME, "hypervisor", 1, 100000, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM(HYPERV_VP_REMOTE_RUN_TIME, "remote", 1, 100000, RRD_ALGORITHM_INCREMENTAL))},
};

static const struct perflib_instance_chart_set hyperv_memory_set =
    PERFLIB_INSTANCE_CHART_SET(hyperv_memory_charts, .module = HYPERV_MODULE, .label_key = "vm_name");
static const struct perflib_instance_chart_set hyperv_vid_partition_set =
    PERFLIB_INSTANCE_CHART_SET(hyperv_vid_partition_charts, .module = HYPERV_MODULE, .label_key = "vm_name");
static const struct perflib_instance_chart_set hyperv_root_partition_set =
    PERFLIB_INSTANCE_CHART_SET(hyperv_root_partition_charts, .module = HYPERV_MODULE);
static const struct perflib_instance_chart_set hyperv_storage_device_set = PERFLIB_INSTANCE_CHART_SET(
    hyperv_storage_device_charts, .module = HYPERV_MODULE, .label_key = "vm_storage_device");
static const struct perflib_instance_chart_set hyperv_switch_set =
    PERFLIB_INSTANCE_CHART_SET(hyperv_switch_charts, .module = HYPERV_MODULE, .label_key = "vswitch");
static const struct perflib_instance_chart_set hyperv_network_adapter_set = PERFLIB_INSTANCE_CHART_SET(
    hyperv_network_adapter_charts, .module = HYPERV_MODULE, .label_key = "vm_net_interface");

// Virtual Processor instances are "<vm>:Hv VP <n>": the counters of all of a VM's virtual processors are summed
// into one VM instance.
#define HYPERV_PROCESSOR_COUNTERS 4

struct hyperv_vm_processor {
    struct hyperv_instance base;
    COUNTER_DATA read[HYPERV_PROCESSOR_COUNTERS]; // one virtual processor's sample
    collected_number sum[HYPERV_PROCESSOR_COUNTERS];
    bool missed[HYPERV_PROCESSOR_COUNTERS];       // a virtual processor of the VM failed this read this collection
};

static const char *hyperv_processor_keys[HYPERV_PROCESSOR_COUNTERS] = {
    HYPERV_VP_TOTAL_RUN_TIME,
    HYPERV_VP_GUEST_RUN_TIME,
    HYPERV_VP_HYPERVISOR_RUN_TIME,
    HYPERV_VP_REMOTE_RUN_TIME,
};

// Serves a VM's summed counter to the chart helper; false when any of its virtual processors missed it.
static bool hyperv_processor_read(const struct perflib_instance *inst, COUNTER_DATA *cd)
{
    struct hyperv_vm_processor *vm = inst->data;
    for (size_t i = 0; i < HYPERV_PROCESSOR_COUNTERS; i++) {
        if (strcmp(cd->key, hyperv_processor_keys[i]) != 0)
            continue;

        cd->current.Data = (ULONGLONG)vm->sum[i];
        cd->updated = !vm->missed[i];
        return cd->updated;
    }
    cd->updated = false;
    return false;
}

static const struct perflib_instance_chart_set hyperv_processor_set = PERFLIB_INSTANCE_CHART_SET(
    hyperv_processor_charts, .module = HYPERV_MODULE, .label_key = "vm_name", .read = hyperv_processor_read);

typedef struct hyperv_perf_item hyperv_perf_item;
typedef void (*hyperv_collect_fn)(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, int update_every, hyperv_perf_item *item);

struct hyperv_perf_item {
    const char *registry_name;
    hyperv_collect_fn collect;
    const struct perflib_instance_chart_set *set; // per-instance objects
    bool skip_total;
    size_t dict_size;
    DICTIONARY *instance;
    uint32_t generation;
};

static void hyperv_instance_id(const char *name, char *id, size_t size)
{
    snprintfz(id, size - 1, "%s", name);
    netdata_fix_chart_name(id);
}

static void *hyperv_instance_get(hyperv_perf_item *item, const char *name)
{
    struct hyperv_instance *v = dictionary_set(item->instance, name, NULL, item->dict_size);
    v->last_seen = item->generation;
    v->missing_cycles = 0;
    return v;
}

static void hyperv_collect_instances(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    int update_every,
    hyperv_perf_item *item)
{
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        if (item->skip_total && strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        struct hyperv_instance *v = hyperv_instance_get(item, windows_shared_buffer);

        char id[RRD_ID_LENGTH_MAX + 1];
        hyperv_instance_id(windows_shared_buffer, id, sizeof(id));

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi};
        perflib_instance_charts_collect(item->set, &v->charts, id, windows_shared_buffer, &inst, update_every);
    }
}

static void hyperv_collect_processors(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    int update_every,
    hyperv_perf_item *item)
{
    // A walk that ends early may have missed virtual processors: no VM sum is complete then.
    bool walked_all = true;
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            walked_all = false;
            break;
        }

        // An unnamed virtual processor cannot be attributed to its VM: no VM sum is complete then.
        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);
            walked_all = false;
        }

        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        char *vp = strchr(windows_shared_buffer, ':');
        if (vp)
            *vp = '\0';

        struct hyperv_vm_processor *vm = hyperv_instance_get(item, windows_shared_buffer);
        for (size_t c = 0; c < HYPERV_PROCESSOR_COUNTERS; c++) {
            if (unlikely(!vm->read[c].key))
                vm->read[c].key = hyperv_processor_keys[c];

            if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &vm->read[c]))
                vm->sum[c] += (collected_number)vm->read[c].current.Data;
            else
                vm->missed[c] = true;
        }
    }

    struct hyperv_vm_processor *vm;
    dfe_start_read(item->instance, vm)
    {
        if (vm->base.last_seen != item->generation)
            continue;

        if (walked_all) {
            char id[RRD_ID_LENGTH_MAX + 1];
            hyperv_instance_id(vm_dfe.name, id, sizeof(id));

            struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .data = vm};
            perflib_instance_charts_collect(item->set, &vm->base.charts, id, vm_dfe.name, &inst, update_every);
        }

        for (size_t c = 0; c < HYPERV_PROCESSOR_COUNTERS; c++) {
            vm->sum[c] = 0;
            vm->missed[c] = false;
        }
    }
    dfe_done(vm);
}

static void hyperv_collect_health(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    int update_every,
    hyperv_perf_item *item __maybe_unused)
{
    perflib_charts_collect(
        hyperv_health_charts,
        _countof(hyperv_health_charts),
        "vms_health",
        HYPERV_MODULE,
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);
}

static void hyperv_instance_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct hyperv_instance *v = value;
    perflib_instance_charts_release(&v->charts);
}

static void hyperv_reconcile_instances(hyperv_perf_item *item)
{
    if (!item->instance)
        return;

    struct hyperv_instance *v;
    dfe_start_write(item->instance, v)
    {
        if (v->last_seen != item->generation && ++v->missing_cycles >= HYPERV_MISSING_CYCLES)
            dictionary_del(item->instance, v_dfe.name);
    }
    dfe_done(v);
    dictionary_garbage_collect(item->instance);
}

static hyperv_perf_item hyperv_perf_list[] = {
    {.registry_name = "Hyper-V Dynamic Memory VM",
     .collect = hyperv_collect_instances,
     .set = &hyperv_memory_set,
     .skip_total = false, // as before the table conversion; the other objects skip "_Total"
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V VM Vid Partition",
     .collect = hyperv_collect_instances,
     .set = &hyperv_vid_partition_set,
     .skip_total = true,
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V Virtual Machine Health Summary", .collect = hyperv_collect_health},
    {.registry_name = "Hyper-V Hypervisor Root Partition",
     .collect = hyperv_collect_instances,
     .set = &hyperv_root_partition_set,
     .skip_total = true,
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V Virtual Storage Device",
     .collect = hyperv_collect_instances,
     .set = &hyperv_storage_device_set,
     .skip_total = true,
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V Virtual Switch",
     .collect = hyperv_collect_instances,
     .set = &hyperv_switch_set,
     .skip_total = true,
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V Virtual Network Adapter",
     .collect = hyperv_collect_instances,
     .set = &hyperv_network_adapter_set,
     .skip_total = true,
     .dict_size = sizeof(struct hyperv_instance)},
    {.registry_name = "Hyper-V Hypervisor Virtual Processor",
     .collect = hyperv_collect_processors,
     .set = &hyperv_processor_set,
     .dict_size = sizeof(struct hyperv_vm_processor)},
};

int do_PerflibHyperV(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;
    static uint32_t generation = 0;

    generation++;

    if (unlikely(!initialized)) {
        for (size_t i = 0; i < _countof(hyperv_perf_list); i++) {
            hyperv_perf_item *item = &hyperv_perf_list[i];
            if (item->dict_size) {
                item->instance = dictionary_create_advanced(
                    DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, item->dict_size);
                dictionary_register_delete_callback(item->instance, hyperv_instance_delete_cb, NULL);
            }
        }
        initialized = true;
    }

    for (size_t i = 0; i < _countof(hyperv_perf_list); i++) {
        hyperv_perf_item *item = &hyperv_perf_list[i];
        item->generation = generation;

        DWORD id = RegistryFindIDByName(item->registry_name);
        PERF_DATA_BLOCK *pDataBlock = id == PERFLIB_REGISTRY_NAME_NOT_FOUND ? NULL : perflibGetPerformanceData(id);
        PERF_OBJECT_TYPE *pObjectType =
            pDataBlock ? perflibFindObjectTypeByName(pDataBlock, item->registry_name) : NULL;
        if (pObjectType)
            item->collect(pDataBlock, pObjectType, update_every, item);

        hyperv_reconcile_instances(item);
    }
    return 0;
}
