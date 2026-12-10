// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

enum netdata_netframework_metrics {
    NETDATA_NETFRAMEWORK_EXCEPTIONS,
    NETDATA_NETFRAMEWORK_INTEROP,
    NETDATA_NETFRAMEWORK_JIT,
    NETDATA_NETFRAMEWORK_LOADING,
    NETDATA_NETFRAMEWORK_MEMORY,
    NETDATA_NETFRAMEWORK_REMOTING,
    NETDATA_NETFRAMEWORK_SECURITY,
    NETDATA_NETFRAMEWORK_LOCKS_THREADS,

    NETDATA_NETFRAMEWORK_END
};

#define NETFRAMEWORK_MEMORY_CHARTS 12

struct net_framework_instances {
    ULONGLONG last_process_id;
    bool process_id_label_initialized;
    bool process_id_set_initialized;
    bool process_id_set_complete_this_cycle;
    bool process_id_set_seen_this_cycle;
    bool has_process_id;
    uint32_t process_id_set_count;
    uint32_t process_id_set_count_this_cycle;
    uint64_t process_id_set_hash;
    uint64_t process_id_set_hash_this_cycle;
    uint32_t objects_seen;
    uint32_t objects_seen_this_cycle;
    uint32_t instances_seen_this_cycle[NETDATA_NETFRAMEWORK_END];
    uint32_t instances_seen_previous_cycle[NETDATA_NETFRAMEWORK_END];
    // Per CLR object, one bit per chart: the group's membership changed since the chart's last update.
    uint32_t baseline_reset_pending[NETDATA_NETFRAMEWORK_END];
    unsigned current_object;
    DICTIONARY *counter_histories;
    uint64_t counter_history_generation[NETDATA_NETFRAMEWORK_END];

    // Per CLR object: the charts, and the counters of their rows (table order) holding the aggregate of the
    // process's same-name instances.
    struct perflib_instance_charts charts[NETDATA_NETFRAMEWORK_END];
    COUNTER_DATA *counters[NETDATA_NETFRAMEWORK_END];
    RRDSET *memory_charts[NETFRAMEWORK_MEMORY_CHARTS];
    COUNTER_DATA NETFrameworkCLRMemoryProcessId;
};

static DICTIONARY *processes = NULL;
static DICTIONARY *netframework_instance_groups = NULL;
static bool netframework_chart_commit_allowed = true;
static bool netframework_current_name_unique = true;
static struct net_framework_instances *netframework_current_process = NULL;
static unsigned netframework_current_object = 0;
static uint64_t netframework_collection_cycle = 0;

struct netframework_instance_group {
    unsigned count;
    PERF_INSTANCE_DEFINITION *last;
};

struct netframework_counter_history {
    uint32_t previous_value;
    uint32_t current_value;
    uint32_t previous_counter_type;
    uint64_t cycle;
    uint64_t previous_cycle;
    uint64_t previous_generation;
    bool valid;
};

static const struct perflib_chart netframework_exceptions_charts[] = {
    {
        .id = "clrexception_thrown",
        .family = "exceptions",
        .context = "netframework.clrexception_thrown",
        .title = "Thrown exceptions",
        .units = "exceptions/s",
        .priority = PRIO_NETFRAMEWORK_CLR_EXCEPTION_THROWN,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Exceps Thrown / sec", "exceptions", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrexception_filters",
        .family = "exceptions",
        .context = "netframework.clrexception_filters",
        .title = "Thrown exceptions filters",
        .units = "filters/s",
        .priority = PRIO_NETFRAMEWORK_CLR_EXCEPTION_FILTERS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Filters / sec", "filters", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrexception_finallys",
        .family = "exceptions",
        .context = "netframework.clrexception_finallys",
        .title = "Executed finally blocks",
        .units = "finallys/s",
        .priority = PRIO_NETFRAMEWORK_CLR_EXCEPTION_FINALLYS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Finallys / sec", "finallys", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrexception_throw_to_catch_depth",
        .family = "exceptions",
        .context = "netframework.clrexception_throw_to_catch_depth",
        .title = "Traversed stack frames",
        .units = "stack_frames/s",
        .priority = PRIO_NETFRAMEWORK_CLR_EXCEPTION_THROW_TO_CATCH_DEPTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Throw To Catch Depth / sec", "traversed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart netframework_interop_charts[] = {
    {
        .id = "clrinterop_com_callable_wrappers",
        .family = "interop",
        .context = "netframework.clrinterop_com_callable_wrappers",
        .title = "COM callable wrappers (CCW)",
        .units = "ccw",
        .priority = PRIO_NETFRAMEWORK_CLR_INTEROP_CCW,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of CCWs", "com_callable_wrappers", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrinterop_interop_marshalling",
        .family = "interop",
        .context = "netframework.clrinterop_interop_marshallings",
        .title = "Arguments and return values marshallings",
        .units = "marshallings/s",
        .priority = PRIO_NETFRAMEWORK_CLR_INTEROP_MARSHALLING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of marshalling", "marshallings", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrinterop_interop_stubs_created",
        .family = "interop",
        .context = "netframework.clrinterop_interop_stubs_created",
        .title = "Created stubs",
        .units = "stubs",
        .priority = PRIO_NETFRAMEWORK_CLR_INTEROP_STUBS_CREATED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Stubs", "created", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_chart netframework_jit_charts[] = {
    {
        .id = "clrjit_methods",
        .family = "jit",
        .context = "netframework.clrjit_methods",
        .title = "JIT-compiled methods",
        .units = "methods/s",
        .priority = PRIO_NETFRAMEWORK_CLR_JIT_METHODS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Methods Jitted", "jit-compiled", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrjit_time",
        .family = "jit",
        .context = "netframework.clrjit_time",
        .title = "Time spent in JIT compilation",
        .units = "percentage",
        .priority = PRIO_NETFRAMEWORK_CLR_JIT_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_TYPED("% Time in Jit", "time", NULL, 1, 1)),
    },
    {
        .id = "clrjit_standard_failures",
        .family = "jit",
        .context = "netframework.clrjit_standard_failures",
        .title = "JIT compiler failures",
        .units = "failures",
        .priority = PRIO_NETFRAMEWORK_CLR_JIT_STANDARD_FAILURES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Standard Jit Failures", "failures", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrjit_il_bytes",
        .family = "jit",
        .context = "netframework.clrjit_il_bytes",
        .title = "Compiled Microsoft intermediate language (MSIL) bytes",
        .units = "bytes/s",
        .priority = PRIO_NETFRAMEWORK_CLR_JIT_IL_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of IL Bytes Jitted", "compiled_msil", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart netframework_loading_charts[] = {
    {
        .id = "clrloading_loader_heap_size",
        .family = "loading",
        .context = "netframework.clrloading_loader_heap_size",
        .title = "Memory committed by class loader",
        .units = "bytes",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_HEAP_SIZE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Bytes in Loader Heap", "committed", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrloading_current_appdomains",
        .family = "loading",
        .context = "netframework.clrloading_current_appdomains",
        .title = "Current application domains",
        .units = "domains",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_CURRENT_APP_DOMAINS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Current appdomains", "current", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrloading_current_assemblies",
        .family = "loading",
        .context = "netframework.clrloading_current_assemblies",
        .title = "Current loaded assemblies",
        .units = "assemblies",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_CURRENT_ASSEMBLIES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Current Assemblies", "current", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrloading_current_classes_loaded",
        .family = "loading",
        .context = "netframework.clrloading_current_classes_loaded",
        .title = "Current loaded classes",
        .units = "classes",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_CURRENT_CLASSES_LOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Current Classes Loaded", "current", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrloading_appdomains_loaded",
        .family = "loading",
        .context = "netframework.clrloading_appdomains_loaded",
        .title = "Loaded application domains",
        .units = "domain/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_APP_DOMAINS_LOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Rate of appdomains", "loaded", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrloading_appdomains_unloaded",
        .family = "loading",
        .context = "netframework.clrloading_appdomains_unloaded",
        .title = "Unloaded application domains",
        .units = "domain/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_APP_DOMAINS_UNLOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Total appdomains unloaded", "unloaded", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrloading_assemblies_loaded",
        .family = "loading",
        .context = "netframework.clrloading_assemblies_loaded",
        .title = "Loaded assemblies",
        .units = "assemblies/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_ASSEMBLIES_LOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Total Assemblies", "loaded", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrloading_classes_loaded",
        .family = "loading",
        .context = "netframework.clrloading_classes_loaded",
        .title = "Loaded classes in all assemblies",
        .units = "classes/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_CLASSES_LOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Total Classes Loaded", "loaded", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrloading_class_load_failure",
        .family = "loading",
        .context = "netframework.clrloading_class_load_failures",
        .title = "Class load failures",
        .units = "failures",
        .priority = PRIO_NETFRAMEWORK_CLR_LOADING_CLASS_LOAD_FAILURE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Total # of Load Failures", "class_load", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_chart netframework_memory_charts[] = {
    {
        .id = "clrmemory_allocated_bytes",
        .family = "memory",
        .context = "netframework.clrmemory_allocated_bytes",
        .title = "Allocated bytes on the GC heap",
        .units = "bytes/s",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_ALLOCATED_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Allocated Bytes/sec", "allocated", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrmemory_finalization_survivors",
        .family = "memory",
        .context = "netframework.clrmemory_finalization_survivors",
        .title = "Finalization survivors",
        .units = "objects",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_FINALIZATION_SURVIVORS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Finalization Survivors", "survivors", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_heap_size",
        .family = "memory",
        .context = "netframework.clrmemory_heap_size",
        .title = "Heap sizes by generation and Gen 0 allocation budget",
        .units = "bytes",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_HEAP_SIZE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("Gen 0 heap size", "gen0", "gen0_budget", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM_NAMED("Gen 1 heap size", "gen1", "gen1", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM_NAMED("Gen 2 heap size", "gen2", "gen2", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM_NAMED("Large Object Heap size", "loh", "loh", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_promoted_bytes",
        .family = "memory",
        .context = "netframework.clrmemory_promoted_bytes",
        .title = "Promoted bytes by generation",
        .units = "bytes/s",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_PROMOTED_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("Gen 0 Promoted Bytes/Sec", "gen0", "gen0", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM_NAMED("Gen 1 Promoted Bytes/Sec", "gen1", "gen1", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrmemory_gc_handles",
        .family = "memory",
        .context = "netframework.clrmemory_gc_handles",
        .title = "GC handles in use",
        .units = "handles",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_GC_HANDLES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# GC Handles", "handles", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_collections",
        .family = "memory",
        .context = "netframework.clrmemory_collections",
        .title = "Garbage collections by generation",
        .units = "collections/s",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_COLLECTIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("# Gen 0 Collections", "gen0", "gen0", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM_NAMED("# Gen 1 Collections", "gen1", "gen1", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM_NAMED("# Gen 2 Collections", "gen2", "gen2", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrmemory_induced_gc",
        .family = "memory",
        .context = "netframework.clrmemory_induced_gc",
        .title = "Induced garbage collections",
        .units = "collections/s",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_INDUCED_GC,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# Induced GC", "induced", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrmemory_pinned_objects",
        .family = "memory",
        .context = "netframework.clrmemory_pinned_objects",
        .title = "Pinned objects",
        .units = "objects",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_PINNED_OBJECTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Pinned Objects", "pinned", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_sink_blocks_in_use",
        .family = "memory",
        .context = "netframework.clrmemory_sink_blocks_in_use",
        .title = "Sink blocks in use",
        .units = "blocks",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_SINK_BLOCKS_IN_USE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# of Sink Blocks in use", "in_use", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_committed_bytes",
        .family = "memory",
        .context = "netframework.clrmemory_committed_bytes",
        .title = "Committed GC virtual memory",
        .units = "bytes",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_COMMITTED_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# Total committed Bytes", "committed", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_reserved_bytes",
        .family = "memory",
        .context = "netframework.clrmemory_reserved_bytes",
        .title = "Reserved GC virtual memory",
        .units = "bytes",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_RESERVED_BYTES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("# Total reserved Bytes", "reserved", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrmemory_gc_time",
        .family = "memory",
        .context = "netframework.clrmemory_gc_time",
        .title = "Time spent in garbage collection",
        .units = "percentage",
        .priority = PRIO_NETFRAMEWORK_CLR_MEMORY_GC_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_TYPED("% Time in GC", "time", NULL, 1, 1)),
    },
};

_Static_assert(
    _countof(netframework_memory_charts) == NETFRAMEWORK_MEMORY_CHARTS,
    "NETFRAMEWORK_MEMORY_CHARTS must match the CLR Memory table");

static const struct perflib_chart netframework_remoting_charts[] = {
    {
        .id = "clrremoting_channels",
        .family = "remoting",
        .context = "netframework.clrremoting_channels",
        .title = "Registered channels",
        .units = "channels/s",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_CHANNELS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Channels", "registered", "registered", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrremoting_context_bound_classes_loaded",
        .family = "remoting",
        .context = "netframework.clrremoting_context_bound_classes_loaded",
        .title = "Loaded context-bound classes",
        .units = "classes",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_CONTEXT_BOUND_CLASSES_LOADED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("Context-Bound Classes Loaded", "loaded", "loaded", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrremoting_context_bound_objects",
        .family = "remoting",
        .context = "netframework.clrremoting_context_bound_objects",
        .title = "Allocated context-bound objects",
        .units = "objects/s",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_CONTEXT_BOUND_OBJECTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED(
                "Context-Bound Objects Alloc / sec", "allocated", "allocated", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrremoting_context_proxies",
        .family = "remoting",
        .context = "netframework.clrremoting_context_proxies",
        .title = "Remoting proxy objects",
        .units = "objects/s",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_CONTEXTS_PROXIES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Context Proxies", "objects", "objects", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrremoting_contexts",
        .family = "remoting",
        .context = "netframework.clrremoting_contexts",
        .title = "Total of remoting contexts",
        .units = "contexts",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_CONTEXTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Contexts", "contexts", "contexts", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrremoting_calls",
        .family = "remoting",
        .context = "netframework.clrremoting_remote_calls",
        .title = "Remote Procedure Calls (RPC) invoked",
        .units = "calls/s",
        .priority = PRIO_NETFRAMEWORK_CLR_REMOTING_REMOTE_CALLS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Total Remote Calls", "calls", "calls", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart netframework_security_charts[] = {
    {
        .id = "clrsecurity_link_time_checks",
        .family = "security",
        .context = "netframework.clrsecurity_link_time_checks",
        .title = "Link-time code access security checks",
        .units = "checks/s",
        .priority = PRIO_NETFRAMEWORK_CLR_SECURITY_LINK_TIME_CHECKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("# Link Time Checks", "linktime", "linktime", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrsecurity_checks_time",
        .family = "security",
        .context = "netframework.clrsecurity_checks_time",
        .title = "Time spent performing runtime code access security checks.",
        .units = "percentage",
        .priority = PRIO_NETFRAMEWORK_CLR_SECURITY_RT_CHECKS_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_TYPED("% Time in RT checks", "time", "time", 1, 1)),
    },
    {
        .id = "clrsecurity_stack_walk_depth",
        .family = "security",
        .context = "netframework.clrsecurity_stack_walk_depth",
        .title = "Depth of the stack",
        .units = "depth",
        .priority = PRIO_NETFRAMEWORK_CLR_SECURITY_STACK_WALK_DEPTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Stack Walk Depth", "stack", "stack", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrsecurity_runtime_checks",
        .family = "security",
        .context = "netframework.clrsecurity_runtime_checks",
        .title = "Runtime code access security checks performed",
        .units = "checks/s",
        .priority = PRIO_NETFRAMEWORK_CLR_SECURITY_RUNTIME_CHECKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Total Runtime Checks", "runtime", "runtime", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart netframework_locks_and_threads_charts[] = {
    {
        .id = "clrlocksandthreads_current_queue_length",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_current_queue_length",
        .title = "Current managed lock waiters",
        .units = "threads",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_CURRENT_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Current Queue Length", "threads", "threads", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrlocksandthreads_queue_length",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_queue_length",
        .title = "Threads waited to acquire a managed lock",
        .units = "threads/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM_NAMED("Queue Length / sec", "threads", "threads", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrlocksandthreads_current_logical_threads",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_current_logical_threads",
        .title = "Logical threads",
        .units = "threads",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_LOGICAL_THREADS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("# of current logical Threads", "logical", "logical", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrlocksandthreads_current_physical_threads",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_current_physical_threads",
        .title = "Physical threads",
        .units = "threads",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_CURRENT_PHYSICAL_THREADS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("# of current physical Threads", "physical", "physical", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrlocksandthreads_current_recognized_threads",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_current_recognized_threads",
        .title = "Current recognized threads",
        .units = "threads",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_CURRENT_RECOGNIZED_THREADS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("# of current recognized threads", "threads", "threads", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "clrlocksandthreads_recognized_threads",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_recognized_threads",
        .title = "Threads recognized by the runtime",
        .units = "threads/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_RECOGNIZED_THREADS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("# of total recognized threads", "threads", "threads", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "clrlocksandthreads_contentions",
        .family = "locks threads",
        .context = "netframework.clrlocksandthreads_contentions",
        .title = "Fails to acquire a managed lock",
        .units = "contentions/s",
        .priority = PRIO_NETFRAMEWORK_CLR_LOCKS_AND_THREADS_CONTENTIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_NAMED("Total # of Contentions", "contentions", "contentions", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

_Static_assert(
    _countof(netframework_exceptions_charts) <= 32 && _countof(netframework_interop_charts) <= 32 &&
        _countof(netframework_jit_charts) <= 32 && _countof(netframework_loading_charts) <= 32 &&
        _countof(netframework_memory_charts) <= 32 && _countof(netframework_remoting_charts) <= 32 &&
        _countof(netframework_security_charts) <= 32 && _countof(netframework_locks_and_threads_charts) <= 32,
    "baseline_reset_pending has one bit per chart");

static bool netframework_read(const struct perflib_instance *inst, COUNTER_DATA *cd);

#define NETFRAMEWORK_CHART_SET(table)                                                                                  \
    PERFLIB_INSTANCE_CHART_SET(                                                                                        \
        table,                                                                                                         \
        .type = "netframework",                                                                                        \
        .module = "PerflibNetFramework",                                                                               \
        .label_key = "process",                                                                                        \
        .read = netframework_read)

static const struct perflib_instance_chart_set netframework_sets[NETDATA_NETFRAMEWORK_END] = {
    [NETDATA_NETFRAMEWORK_EXCEPTIONS] = NETFRAMEWORK_CHART_SET(netframework_exceptions_charts),
    [NETDATA_NETFRAMEWORK_INTEROP] = NETFRAMEWORK_CHART_SET(netframework_interop_charts),
    [NETDATA_NETFRAMEWORK_JIT] = NETFRAMEWORK_CHART_SET(netframework_jit_charts),
    [NETDATA_NETFRAMEWORK_LOADING] = NETFRAMEWORK_CHART_SET(netframework_loading_charts),
    [NETDATA_NETFRAMEWORK_MEMORY] = NETFRAMEWORK_CHART_SET(netframework_memory_charts),
    [NETDATA_NETFRAMEWORK_REMOTING] = NETFRAMEWORK_CHART_SET(netframework_remoting_charts),
    [NETDATA_NETFRAMEWORK_SECURITY] = NETFRAMEWORK_CHART_SET(netframework_security_charts),
    [NETDATA_NETFRAMEWORK_LOCKS_THREADS] = NETFRAMEWORK_CHART_SET(netframework_locks_and_threads_charts),
};

static void netframework_rrdset_done(RRDSET *st, struct net_framework_instances *p, size_t chart)
{
    uint32_t bit = 1U << chart;
    if (p->baseline_reset_pending[p->current_object] & bit) {
        p->baseline_reset_pending[p->current_object] &= ~bit;

        RRDDIM *rd;
        rrddim_foreach_read(rd, st) {
            if (rd->algorithm != RRD_ALGORITHM_INCREMENTAL || !rrddim_check_updated(rd))
                continue;

            // A membership change alters the aggregate's cumulative baseline.
            if (rrddim_is_float(rd))
                rrddim_set_last_collected_float(rd, rrddim_collected_as_double(rd));
            else
                rrddim_set_last_collected_int(rd, rd->collector.collected.i.collected_value);
        }
        rrddim_foreach_done(rd);
    }
    rrdset_done(st);
}

// The counters of an object: one per dimension of its table, in table order.
static size_t netframework_object_counters(unsigned object)
{
    size_t count = 0;
    for (size_t i = 0; i < netframework_sets[object].count; i++)
        count += netframework_sets[object].charts[i].dim_count;
    return count;
}

static void netframework_reset_counter(COUNTER_DATA *counter)
{
    if (counter->current.CounterType)
        counter->previous = counter->current;
    counter->current = RAW_DATA_EMPTY;
    counter->updated = false;
}

static void netframework_begin_object_instance(struct net_framework_instances *p, unsigned object)
{
    if (p->instances_seen_this_cycle[object]++ != 0)
        return;

    for (size_t k = 0; k < netframework_object_counters(object); k++)
        netframework_reset_counter(&p->counters[object][k]);

    if (object == NETDATA_NETFRAMEWORK_MEMORY)
        netframework_reset_counter(&p->NETFrameworkCLRMemoryProcessId);
}

static bool netframework_add_raw_sample(RAW_DATA *total, const RAW_DATA *sample, bool take_max)
{
    if (total->CounterType != sample->CounterType)
        return false;

    if (take_max)
        total->Data = MAX(total->Data, sample->Data);
    else
        total->Data += sample->Data;

    switch (sample->CounterType) {
        case PERF_RAW_FRACTION:
        case PERF_LARGE_RAW_FRACTION:
        case PERF_SAMPLE_FRACTION:
        case PERF_PRECISION_SYSTEM_TIMER:
        case PERF_PRECISION_100NS_TIMER:
        case PERF_PRECISION_OBJECT_TIMER:
        case PERF_AVERAGE_TIMER:
        case PERF_AVERAGE_BULK:
            total->Time += sample->Time;
            break;
        default:
            break;
    }

    if ((sample->CounterType & PERF_MULTI_COUNTER) == PERF_MULTI_COUNTER)
        total->MultiCounterData += sample->MultiCounterData;

    if (!total->Frequency)
        total->Frequency = sample->Frequency;
    if (!total->Time)
        total->Time = sample->Time;

    return true;
}

enum netframework_aggregation {
    NETFRAMEWORK_AGGREGATE_SUM,
    NETFRAMEWORK_AGGREGATE_MAX,
    NETFRAMEWORK_AGGREGATE_DELTA32,
};

static uint64_t netframework_add_group_sample(const COUNTER_DATA *counter, const RAW_DATA *sample)
{
    char key[RRD_ID_LENGTH_MAX + 1];

    snprintfz(
        key,
        sizeof(key),
        "%u:%s",
        netframework_current_object,
        counter->key);

    struct netframework_counter_history *history = dictionary_set(
        netframework_current_process->counter_histories,
        key,
        NULL,
        sizeof(*history));

    if (history->cycle != netframework_collection_cycle) {
        history->current_value = 0;
        history->cycle = netframework_collection_cycle;
    }

    history->current_value += (uint32_t)sample->Data;
    if (!netframework_chart_commit_allowed)
        return 0;

    uint64_t delta = 0;
    if (history->valid && history->previous_counter_type == sample->CounterType &&
        history->previous_cycle + 1 == netframework_collection_cycle &&
        history->previous_generation ==
            netframework_current_process->counter_history_generation[netframework_current_object]) {
        uint32_t previous = history->previous_value;
        uint32_t current = history->current_value;
        delta = perflib_counter_delta(previous, current, true);
    }

    history->previous_value = history->current_value;
    history->previous_counter_type = sample->CounterType;
    history->previous_cycle = netframework_collection_cycle;
    history->previous_generation = netframework_current_process->counter_history_generation[netframework_current_object];
    history->valid = true;
    return delta;
}

static bool netframework_get_instance_counter_with_aggregation(
    PERF_DATA_BLOCK *data,
    PERF_OBJECT_TYPE *object,
    PERF_INSTANCE_DEFINITION *instance,
    COUNTER_DATA *counter,
    enum netframework_aggregation aggregation)
{
    // CounterType zero marks a group with at least one failed member read this cycle.
    if (counter->updated && !counter->current.CounterType)
        return false;

    COUNTER_DATA sample = *counter;
    sample.current = RAW_DATA_EMPTY;
    sample.previous = RAW_DATA_EMPTY;
    sample.updated = false;

    bool found = perflibGetInstanceCounter(data, object, instance, &sample);
    counter->id = sample.id;
    counter->failures = sample.failures;
    counter->backoff = sample.backoff;

    if (!found) {
        counter->current = RAW_DATA_EMPTY;
        counter->updated = true;
        return false;
    }

    if (counter->updated && counter->current.CounterType != sample.current.CounterType) {
        counter->current = RAW_DATA_EMPTY;
        counter->updated = true;
        return false;
    }

    bool use_instance_delta =
        aggregation == NETFRAMEWORK_AGGREGATE_DELTA32 ||
        (aggregation == NETFRAMEWORK_AGGREGATE_SUM && perflib_counter_type_is_32bit_rate(sample.current.CounterType));
    if (use_instance_delta) {
        uint64_t delta = netframework_add_group_sample(counter, &sample.current);

        if (!counter->updated) {
            counter->current = sample.current;
            counter->current.Data = counter->previous.CounterType == sample.current.CounterType
                                        ? counter->previous.Data
                                        : 0;
            counter->current.Data += delta;
            counter->updated = true;
        }
        else
            counter->current.Data += delta;
    }
    else if (!counter->updated) {
        counter->current = sample.current;
        counter->updated = true;
    }
    else if (!netframework_add_raw_sample(
                 &counter->current, &sample.current, aggregation == NETFRAMEWORK_AGGREGATE_MAX)) {
        counter->current = RAW_DATA_EMPTY;
        counter->updated = true;
        return false;
    }

    return counter->updated;
}

static bool netframework_get_instance_counter(
    PERF_DATA_BLOCK *data,
    PERF_OBJECT_TYPE *object,
    PERF_INSTANCE_DEFINITION *instance,
    COUNTER_DATA *counter)
{
    return netframework_get_instance_counter_with_aggregation(
        data, object, instance, counter, NETFRAMEWORK_AGGREGATE_SUM);
}

static enum netframework_aggregation netframework_counter_aggregation(const char *key)
{
    // Cumulative 32-bit totals that perflib types as raw counts: summed through per-instance delta histories.
    static const char *delta32[] = {
        "# of marshalling",
        "# of Methods Jitted",
        "# of IL Bytes Jitted",
        "Total appdomains unloaded",
        "Total Assemblies",
        "Total Classes Loaded",
        "Total Remote Calls",
        "# Link Time Checks",
        "Total Runtime Checks",
        "# of total recognized threads",
        "Total # of Contentions",
    };

    for (size_t i = 0; i < _countof(delta32); i++) {
        if (strcmp(key, delta32[i]) == 0)
            return NETFRAMEWORK_AGGREGATE_DELTA32;
    }

    if (strcmp(key, "Stack Walk Depth") == 0)
        return NETFRAMEWORK_AGGREGATE_MAX;

    return NETFRAMEWORK_AGGREGATE_SUM;
}

// Adds a raw instance to the same-name aggregate of one counter.
static bool netframework_aggregate(const struct perflib_instance *inst, COUNTER_DATA *counter)
{
    return netframework_get_instance_counter_with_aggregation(
        inst->pDataBlock, inst->pObjectType, inst->pi, counter, netframework_counter_aggregation(counter->key));
}

// The charts are updated on the last instance of a same-name group: this adds it to the aggregate and serves it.
static bool netframework_read(const struct perflib_instance *inst, COUNTER_DATA *cd)
{
    struct net_framework_instances *p = inst->data;
    COUNTER_DATA *counters = p->counters[p->current_object];

    for (size_t k = 0; k < netframework_object_counters(p->current_object); k++) {
        if (strcmp(counters[k].key, cd->key) == 0) {
            bool read = netframework_aggregate(inst, &counters[k]);
            *cd = counters[k];
            return read;
        }
    }

    return false;
}

void dict_net_framework_processes_insert_cb(
    const DICTIONARY_ITEM *item __maybe_unused,
    void *value,
    void *data __maybe_unused)
{
    struct net_framework_instances *p = value;
    for (unsigned object = 0; object < NETDATA_NETFRAMEWORK_END; object++) {
        const struct perflib_instance_chart_set *set = &netframework_sets[object];
        COUNTER_DATA *counter = p->counters[object] = callocz(netframework_object_counters(object), sizeof(*counter));
        for (size_t i = 0; i < set->count; i++) {
            for (size_t d = 0; d < set->charts[i].dim_count; d++)
                *counter++ = set->charts[i].dims[d].cd;
        }
    }
    p->NETFrameworkCLRMemoryProcessId.key = "Process ID";
    p->counter_histories = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
        NULL,
        sizeof(struct netframework_counter_history));
}

static void netframework_process_cleanup(struct net_framework_instances *p)
{
    for (unsigned object = 0; object < NETDATA_NETFRAMEWORK_END; object++) {
        perflib_instance_charts_release(&p->charts[object]);
        freez(p->counters[object]);
        p->counters[object] = NULL;
    }
    memset(p->memory_charts, 0, sizeof(p->memory_charts));

    dictionary_destroy(p->counter_histories);
    p->counter_histories = NULL;
}

static void netframework_update_process_id_label(RRDSET *st, const char *value)
{
    if (!st || !rrdlabels_add_changed(st->rrdlabels, "process_id", value, RRDLABEL_SRC_AUTO))
        return;

    rrdset_flag_set(st, RRDSET_FLAG_METADATA_UPDATE);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    rrdset_metadata_updated(st);
    rrdset_flag_set(st, RRDSET_FLAG_PENDING_LABEL_RECHECK);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION);
}

static int netframework_copy_label_without_process_id(const char *name, const char *value, RRDLABEL_SRC source, void *data)
{
    if (strcmp(name, "process_id") != 0)
        rrdlabels_add(data, name, value, source);
    return 0;
}

static void netframework_remove_memory_process_id_label(RRDSET *st)
{
    if (!st || !rrdlabels_exist(st->rrdlabels, "process_id"))
        return;

    RRDLABELS *labels = rrdlabels_create();
    rrdlabels_walkthrough_read(st->rrdlabels, netframework_copy_label_without_process_id, labels);
    bool changed = rrdlabels_migrate_to_these(st->rrdlabels, labels);
    rrdlabels_destroy(labels);

    if (!changed)
        return;

    rrdset_flag_set(st, RRDSET_FLAG_METADATA_UPDATE);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    rrdset_metadata_updated(st);
    rrdset_flag_set(st, RRDSET_FLAG_PENDING_LABEL_RECHECK);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION);
}

static void netframework_remove_memory_process_id_labels(struct net_framework_instances *p)
{
    for (size_t i = 0; i < NETFRAMEWORK_MEMORY_CHARTS; i++)
        netframework_remove_memory_process_id_label(p->memory_charts[i]);
}

static void netframework_update_memory_process_id_labels(struct net_framework_instances *p, bool has_process_id)
{
    if (!has_process_id || !netframework_current_name_unique)
        return;

    ULONGLONG current_process_id = p->NETFrameworkCLRMemoryProcessId.current.Data;
    char process_id[UINT64_MAX_LENGTH];
    snprintfz(process_id, sizeof(process_id), "%llu", (unsigned long long)current_process_id);

    for (size_t i = 0; i < NETFRAMEWORK_MEMORY_CHARTS; i++)
        netframework_update_process_id_label(p->memory_charts[i], process_id);

    p->last_process_id = current_process_id;
    p->process_id_label_initialized = true;
}

static void dict_net_framework_processes_delete_cb(
    const DICTIONARY_ITEM *item __maybe_unused,
    void *value,
    void *data __maybe_unused)
{
    struct net_framework_instances *p = value;
    netframework_process_cleanup(p);
}

static inline struct net_framework_instances *netframework_process_get(
    const char *name,
    unsigned object,
    PERF_INSTANCE_DEFINITION *instance)
{
    // Raw same-name instances are intentionally aggregated because only CLR Memory exposes a process ID and it
    // cannot reliably correlate instances across all CLR objects.
    struct net_framework_instances *p = dictionary_set(processes, name, NULL, sizeof(*p));
    p->objects_seen |= 1U << object;
    p->objects_seen_this_cycle |= 1U << object;
    struct netframework_instance_group *group = dictionary_get(netframework_instance_groups, name);
    unsigned name_instances = group ? group->count : 1;
    if (p->instances_seen_this_cycle[object] == 0) {
        if (p->instances_seen_previous_cycle[object] != name_instances) {
            // Kept until each chart's next update: a chart skipped this cycle still needs the new baseline.
            p->baseline_reset_pending[object] = UINT32_MAX;
            p->counter_history_generation[object]++;
        }

    }

    netframework_begin_object_instance(p, object);
    netframework_chart_commit_allowed = !group || group->last == instance;
    netframework_current_name_unique = name_instances == 1;
    netframework_current_process = p;
    netframework_current_object = object;
    p->current_object = object;
    return p;
}

static uint64_t netframework_process_id_hash(ULONGLONG process_id)
{
    uint64_t value = (uint64_t)process_id + UINT64_C(0x9e3779b97f4a7c15);
    value = (value ^ (value >> 30)) * UINT64_C(0xbf58476d1ce4e5b9);
    value = (value ^ (value >> 27)) * UINT64_C(0x94d049bb133111eb);
    return value ^ (value >> 31);
}

static void netframework_prepare_process_id_sets(PERF_DATA_BLOCK *data, PERF_OBJECT_TYPE *object)
{
    struct net_framework_instances *p;
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < object->NumInstances; i++) {
        pi = perflibForEachInstance(data, object, pi);
        if (!pi)
            break;

        char name[RRD_ID_LENGTH_MAX + 1];
        if (!getInstanceName(data, object, pi, name, sizeof(name)))
            strncpyz(name, "[unknown]", sizeof(name) - 1);

        if (strcasecmp(name, "_Global_") == 0)
            continue;

        p = dictionary_set(processes, name, NULL, sizeof(*p));
        if (!p->process_id_set_seen_this_cycle) {
            p->process_id_set_hash_this_cycle = 0;
            p->process_id_set_count_this_cycle = 0;
            p->process_id_set_complete_this_cycle = true;
            p->process_id_set_seen_this_cycle = true;
        }
        COUNTER_DATA process_id = {.key = "Process ID"};

        if (perflibGetInstanceCounter(data, object, pi, &process_id)) {
            p->process_id_set_hash_this_cycle ^= netframework_process_id_hash(process_id.current.Data);
            p->process_id_set_count_this_cycle++;
        }
        else
            p->process_id_set_complete_this_cycle = false;
    }

    dfe_start_read(processes, p)
    {
        if (!p->process_id_set_seen_this_cycle)
            continue;

        // Keep the last complete signature while one or more PID reads are unavailable. This removes
        // the affected label without resetting unrelated rate histories.
        if (!p->process_id_set_complete_this_cycle)
            continue;

        bool signature_changed = p->process_id_set_initialized &&
                                 (p->process_id_set_count != p->process_id_set_count_this_cycle ||
                                  p->process_id_set_hash != p->process_id_set_hash_this_cycle);

        if (signature_changed) {
            for (unsigned object_index = 0; object_index < NETDATA_NETFRAMEWORK_END; object_index++)
                p->counter_history_generation[object_index]++;
        }

        p->process_id_set_initialized = true;
        p->process_id_set_count = p->process_id_set_count_this_cycle;
        p->process_id_set_hash = p->process_id_set_hash_this_cycle;
    }
    dfe_done(p);
}

static void netframework_prepare_instance_groups(
    PERF_DATA_BLOCK *data,
    PERF_OBJECT_TYPE *object)
{
    dictionary_flush(netframework_instance_groups);
    PERF_INSTANCE_DEFINITION *pi = NULL;

    for (LONG i = 0; i < object->NumInstances; i++) {
        pi = perflibForEachInstance(data, object, pi);
        if (!pi)
            break;

        char candidate[RRD_ID_LENGTH_MAX + 1];
        if (!getInstanceName(data, object, pi, candidate, sizeof(candidate)))
            strncpyz(candidate, "[unknown]", sizeof(candidate) - 1);
        if (strcasecmp(candidate, "_Global_") == 0)
            continue;

        struct netframework_instance_group *group = dictionary_set(
            netframework_instance_groups, candidate, NULL, sizeof(*group));
        group->count++;
        group->last = pi;
    }
}

static void initialize(void)
{
    processes = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct net_framework_instances));
    netframework_instance_groups = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct netframework_instance_group));

    dictionary_register_insert_callback(processes, dict_net_framework_processes_insert_cb, NULL);
    dictionary_register_delete_callback(processes, dict_net_framework_processes_delete_cb, NULL);
}

static void netframework_update_charts(
    unsigned object,
    struct net_framework_instances *p,
    const char *name,
    const struct perflib_instance *inst,
    int update_every)
{
    const struct perflib_instance_chart_set *set = &netframework_sets[object];

    for (size_t i = 0; i < set->count; i++) {
        char id[RRD_ID_LENGTH_MAX + 1];
        snprintfz(id, RRD_ID_LENGTH_MAX, "%s_%s", name, set->charts[i].id);
        netdata_fix_chart_name(id);

        bool created = false;
        RRDSET *st = perflib_instance_chart_update(
            set, &p->charts[object], i, id, name, inst, update_every, &created);
        if (!st)
            continue;

        if (object == NETDATA_NETFRAMEWORK_MEMORY) {
            p->memory_charts[i] = st;
            // A new chart may be a revived one holding an older process_id: set or clear it through the helpers,
            // which notify health when the label changes.
            if (created) {
                if (p->has_process_id && netframework_current_name_unique) {
                    char process_id[UINT64_MAX_LENGTH];
                    snprintfz(
                        process_id,
                        sizeof(process_id),
                        "%llu",
                        (unsigned long long)p->NETFrameworkCLRMemoryProcessId.current.Data);
                    netframework_update_process_id_label(st, process_id);
                } else
                    netframework_remove_memory_process_id_label(st);
            }
        }

        netframework_rrdset_done(st, p, i);
    }
}

static void netframework_collect_object(
    unsigned object,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    int update_every)
{
    PERF_INSTANCE_DEFINITION *pi = NULL;

    if (object == NETDATA_NETFRAMEWORK_MEMORY)
        netframework_prepare_process_id_sets(pDataBlock, pObjectType);

    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        if (strcasecmp(windows_shared_buffer, "_Global_") == 0)
            continue;

        struct net_framework_instances *p = netframework_process_get(windows_shared_buffer, object, pi);

        if (object == NETDATA_NETFRAMEWORK_MEMORY) {
            p->has_process_id = netframework_get_instance_counter(
                pDataBlock, pObjectType, pi, &p->NETFrameworkCLRMemoryProcessId);
            // Perflib may park this counter temporarily; force one relabel pass when it returns.
            if (!p->has_process_id) {
                netframework_remove_memory_process_id_labels(p);
                p->process_id_label_initialized = false;
            }
        }

        struct perflib_instance inst = {
            .pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = p};
        if (netframework_chart_commit_allowed)
            netframework_update_charts(object, p, windows_shared_buffer, &inst, update_every);
        else {
            for (size_t k = 0; k < netframework_object_counters(object); k++)
                netframework_aggregate(&inst, &p->counters[object][k]);
        }

        if (object == NETDATA_NETFRAMEWORK_MEMORY) {
            if (p->has_process_id &&
                (!p->process_id_label_initialized ||
                 p->last_process_id != p->NETFrameworkCLRMemoryProcessId.current.Data))
                netframework_update_memory_process_id_labels(p, p->has_process_id);

            if (!netframework_current_name_unique && netframework_chart_commit_allowed) {
                netframework_remove_memory_process_id_labels(p);
                p->process_id_label_initialized = false;
            }
        }
    }
}

static const char *netframework_objects[NETDATA_NETFRAMEWORK_END] = {
    [NETDATA_NETFRAMEWORK_EXCEPTIONS] = ".NET CLR Exceptions",
    [NETDATA_NETFRAMEWORK_INTEROP] = ".NET CLR Interop",
    [NETDATA_NETFRAMEWORK_JIT] = ".NET CLR Jit",
    [NETDATA_NETFRAMEWORK_LOADING] = ".NET CLR Loading",
    [NETDATA_NETFRAMEWORK_MEMORY] = ".NET CLR Memory",
    [NETDATA_NETFRAMEWORK_REMOTING] = ".NET CLR Remoting",
    [NETDATA_NETFRAMEWORK_SECURITY] = ".NET CLR Security",
    [NETDATA_NETFRAMEWORK_LOCKS_THREADS] = ".NET CLR LocksAndThreads",
};

int do_PerflibNetFramework(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    netframework_collection_cycle++;
    uint32_t failed_objects = 0;

    struct net_framework_instances *p;
    int i;
    for (int order = 0; order < NETDATA_NETFRAMEWORK_END; order++) {
        // Read CLR Memory first so its process-set signature can invalidate group histories before other objects.
        i = order == 0 ? NETDATA_NETFRAMEWORK_MEMORY : order <= NETDATA_NETFRAMEWORK_MEMORY ? order - 1 : order;
        DWORD id = RegistryFindIDByName(netframework_objects[i]);
        if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
            continue;

        PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
        if (!pDataBlock) {
            failed_objects |= 1U << i;
            continue;
        }

        PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, netframework_objects[i]);
        if (!pObjectType) {
            failed_objects |= 1U << i;
            continue;
        }

        netframework_prepare_instance_groups(pDataBlock, pObjectType);
        netframework_collect_object(i, pDataBlock, pObjectType, update_every);
        dictionary_flush(netframework_instance_groups);
    }

    dfe_start_write(processes, p)
    {
        for (i = 0; i < NETDATA_NETFRAMEWORK_END; i++) {
            if (!(failed_objects & (1U << i)))
                p->instances_seen_previous_cycle[i] = p->instances_seen_this_cycle[i];
        }

        p->process_id_set_seen_this_cycle = false;

        // CLR objects expose the same instance population. Drop a process when at least one object that has
        // reported it before succeeded this cycle and no object reported it. If every object that knows this
        // process failed, we have no evidence either way and keep it.
        if ((p->objects_seen & ~failed_objects) != 0 && p->objects_seen_this_cycle == 0) {
            dictionary_del(processes, p_dfe.name);
            continue;
        }

        p->objects_seen_this_cycle = 0;
        memset(p->instances_seen_this_cycle, 0, sizeof(p->instances_seen_this_cycle));
    }
    dfe_done(p);
    dictionary_garbage_collect(processes);

    return 0;
}
