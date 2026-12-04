// SPDX-License-Identifier: GPL-3.0-or-later

#include <inttypes.h>
#include <stdio.h>
#include <string.h>

#include "netdata_dcstat.elf.h"
#include "../internal/bpf_object.h"
#include "../internal/dcstat/reader_libbpf.h"
#include "../internal/percpu_array.h"

static char *cpu_list(const char *path)
{
    FILE *file = fopen(path, "r");
    if (!file) {
        perror(path);
        return NULL;
    }

    char *list = NULL;
    size_t size = 0;
    if (getline(&list, &size, file) <= 0) {
        fprintf(stderr, "Cannot read CPU list from %s\n", path);
        free(list);
        list = NULL;
    }
    fclose(file);
    return list;
}

static int load_counter_map(struct bpf_object *object, struct bpf_map *global)
{
    struct bpf_program *prog;
    bpf_object__for_each_program(prog, object) {
        int err = bpf_program__set_autoload(prog, false);
        if (err)
            return err;
    }
    struct bpf_map *map;
    bpf_object__for_each_map(map, object) {
        int err = bpf_map__set_autocreate(map, map == global);
        if (err)
            return err;
    }
    return bpf_object__load(object);
}

static int check_totals(struct bpf_map *map, int possible)
{
    struct nd_percpu_u64_array scratch = {0};
    const char *operation;
    int err = nd_percpu_u64_array_init(&scratch, &operation);
    if (err) {
        fprintf(stderr, "%s: %s\n", operation, strerror(-err));
        return 1;
    }

    int result = 1;
    uint64_t *slots = calloc(possible, sizeof(*slots));
    if (!slots) {
        perror("allocate test values");
        goto done;
    }

    for (uint32_t key = 0; key < ND_DCSTAT_COUNTERS; key++) {
        for (int cpu = 0; cpu < possible; cpu++)
            slots[cpu] = (uint64_t)(cpu + 1) * (key + 1);
        err = bpf_map__update_elem(map, &key, sizeof(key), slots, (size_t)possible * sizeof(*slots), BPF_ANY);
        if (err) {
            fprintf(stderr, "write key %u: %s\n", key, strerror(-err));
            goto done;
        }
    }

    uint64_t totals[ND_DCSTAT_COUNTERS];
    uint32_t failed_key;
    err = nd_percpu_u64_array_read(&scratch, map, totals, ND_DCSTAT_COUNTERS, &failed_key);
    if (err) {
        fprintf(stderr, "read key %u: %s\n", failed_key, strerror(-err));
        goto done;
    }
    const uint64_t slot_sum = (uint64_t)possible * ((uint64_t)possible + 1) / 2;
    for (uint32_t key = 0; key < ND_DCSTAT_COUNTERS; key++) {
        uint64_t expected = slot_sum * (key + 1);
        if (totals[key] != expected) {
            fprintf(stderr, "key %u: got %" PRIu64 ", expected %" PRIu64 "\n", key, totals[key], expected);
            goto done;
        }
    }
    printf("Verified all %u counters across %d possible CPUs\n", (unsigned)ND_DCSTAT_COUNTERS, possible);
    result = 0;
done:
    free(slots);
    free(scratch.cpu_values);
    return result;
}

int main(void)
{
    char *online = cpu_list("/sys/devices/system/cpu/online");
    char *possible = cpu_list("/sys/devices/system/cpu/possible");
    int result = 1;
    if (online && possible) {
        if (strcmp(online, possible) == 0) {
            fprintf(stderr, "SKIP: the test requires an offline possible CPU\n");
            result = 77;
        } else
            result = 0;
    }
    free(online);
    free(possible);
    if (result)
        return result;

    int count = libbpf_num_possible_cpus();
    if (count <= 0) {
        fprintf(stderr, "Cannot determine number of possible CPUs: %d\n", count);
        return 1;
    }
    struct bpf_object *object = nd_bpf_object_open(netdata_dcstat_elf, sizeof(netdata_dcstat_elf), "netdata_dcstat", NULL);
    if (!object) {
        perror("open dcstat object");
        return 1;
    }
    struct bpf_map *global = bpf_object__find_map_by_name(object, "dcstat_global");
    int err = global ? load_counter_map(object, global) : -ENOENT;
    if (err) {
        fprintf(stderr, "load private dcstat counter map: %s\n", strerror(-err));
        result = 1;
    } else
        result = check_totals(global, count);
    bpf_object__close(object);
    return result;
}
