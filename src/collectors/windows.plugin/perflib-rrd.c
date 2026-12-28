// SPDX-License-Identifier: GPL-3.0-or-later

#include "perflib-rrd.h"
#include "windows_plugin.h"

#include "libnetdata/libnetdata.h"

#define COLLECTED_NUMBER_PRECISION 10000

bool perflib_counter_type_is_incremental(uint32_t counter_type)
{
    switch (counter_type) {
        case PERF_COUNTER_COUNTER:
        case PERF_SAMPLE_COUNTER:
        case PERF_COUNTER_BULK_COUNT:
        case PERF_COUNTER_QUEUELEN_TYPE:
        case PERF_COUNTER_100NS_QUEUELEN_TYPE:
        case PERF_COUNTER_OBJ_TIME_QUEUELEN_TYPE:
        case PERF_COUNTER_LARGE_QUEUELEN_TYPE:
        case PERF_AVERAGE_BULK:
        case PERF_AVERAGE_TIMER:
        case PERF_OBJ_TIME_TIMER:
        case PERF_COUNTER_TIMER:
        case PERF_100NSEC_TIMER:
        case PERF_PRECISION_SYSTEM_TIMER:
        case PERF_PRECISION_100NS_TIMER:
        case PERF_PRECISION_OBJECT_TIMER:
        case PERF_SAMPLE_FRACTION:
            return true;
        default:
            return false;
    }
}

bool perflib_counter_type_is_32bit(uint32_t counter_type)
{
    switch (counter_type) {
        case PERF_COUNTER_COUNTER:
        case PERF_SAMPLE_COUNTER:
        case PERF_COUNTER_QUEUELEN_TYPE:
        case PERF_OBJ_TIME_TIMER:
        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_RAWCOUNT_HEX:
        case PERF_COUNTER_DELTA:
        case PERF_SAMPLE_FRACTION:
        case PERF_RAW_FRACTION:
            return true;
        default:
            return false;
    }
}

bool perflib_counter_type_is_32bit_rate(uint32_t counter_type)
{
    return counter_type == PERF_COUNTER_COUNTER || counter_type == PERF_SAMPLE_COUNTER;
}

uint64_t perflib_counter_delta(uint64_t previous, uint64_t current, bool is_32bit)
{
    if (!is_32bit)
        // A decrease means the 64-bit counter reset; use its new value as this interval's delta.
        return current >= previous ? current - previous : current;

    uint32_t previous32 = (uint32_t)previous;
    uint32_t current32 = (uint32_t)current;
    uint64_t delta = current32 >= previous32 ? (uint64_t)(current32 - previous32) :
                                               (uint64_t)UINT32_MAX - previous32 + current32 + 1;
    // A wrap of at least half the range is indistinguishable from a reset or stale sample; ignore it.
    return delta < (UINT64_C(1) << 31) ? delta : 0;
}

// Interval base of a PERF_AVERAGE_TIMER/PERF_AVERAGE_BULK counter, whose base is stored in Time.
// Returns true for a valid interval, with the base delta in *base_delta; 0 there means an idle interval (no
// operation completed). Returns false when the samples cannot form an interval; read *base_delta only on
// success.
static bool perflib_average_base_delta(const COUNTER_DATA *d, DWORD counter_type, uint64_t *base_delta)
{
    if (!d->updated || d->current.CounterType != counter_type || d->previous.CounterType != counter_type ||
        d->current.Data < d->previous.Data)
        return false;

    uint32_t delta = (uint32_t)d->current.Time - (uint32_t)d->previous.Time;
    // A delta of at least half the 32-bit range is indistinguishable from a reset or stale sample.
    if (delta >= (UINT32_C(1) << 31))
        return false;

    *base_delta = delta;

    // An unchanged base means no operation completed; moved data without operations is inconsistent.
    return *base_delta || d->current.Data == d->previous.Data;
}

bool perflib_average_timer_ms(const COUNTER_DATA *d, double *ms)
{
    uint64_t base_delta;
    *ms = 0.0;

    if (!perflib_average_base_delta(d, PERF_AVERAGE_TIMER, &base_delta) || d->current.Frequency <= 0)
        return false;

    if (base_delta)
        *ms = ((double)(d->current.Data - d->previous.Data) * (double)MSEC_PER_SEC) /
              ((double)d->current.Frequency * (double)base_delta);

    return true;
}

bool perflib_average_bulk(const COUNTER_DATA *d, double *value)
{
    uint64_t base_delta;
    *value = 0.0;

    if (!perflib_average_base_delta(d, PERF_AVERAGE_BULK, &base_delta))
        return false;

    if (base_delta)
        *value = (double)(d->current.Data - d->previous.Data) / (double)base_delta;

    return true;
}

// Integer variant for byte-sized averages, where double precision would round 64-bit numerators.
bool perflib_average_bulk_integer(const COUNTER_DATA *d, uint64_t *value)
{
    uint64_t base_delta;
    *value = 0;

    if (!perflib_average_base_delta(d, PERF_AVERAGE_BULK, &base_delta))
        return false;

    if (base_delta)
        *value = (d->current.Data - d->previous.Data) / base_delta;

    return true;
}

void perflib_aggregate_instance_sample(
    COUNTER_DATA *aggregate,
    const COUNTER_DATA *sample,
    bool *has_previous,
    enum perflib_aggregate_mode mode)
{
    if (mode == PERFLIB_AGGREGATE_INCREMENTAL) {
        if (*has_previous)
            aggregate->current.Data += perflib_counter_delta(
                sample->previous.Data,
                sample->current.Data,
                perflib_counter_type_is_32bit(sample->current.CounterType));
        *has_previous = true;
    } else if (mode == PERFLIB_AGGREGATE_MAXIMUM) {
        if (!aggregate->updated || sample->current.Data > aggregate->current.Data)
            aggregate->current.Data = sample->current.Data;
        *has_previous = true;
    } else
        aggregate->current.Data += sample->current.Data;

    if (!aggregate->updated) {
        aggregate->current.CounterType = sample->current.CounterType;
        aggregate->current.Time = sample->current.Time;
        aggregate->current.Frequency = sample->current.Frequency;
    }
    aggregate->updated = true;
    aggregate->id = sample->id;
}

static size_t perflib_worker_counters_offset(size_t counter_count)
{
    size_t offset = counter_count * sizeof(bool);
    size_t alignment = _Alignof(COUNTER_DATA);
    return (offset + alignment - 1) & ~(alignment - 1);
}

static size_t perflib_worker_state_size(size_t counter_count)
{
    return offsetof(PERFLIB_WORKER_STATE, data) + perflib_worker_counters_offset(counter_count) +
           counter_count * sizeof(COUNTER_DATA);
}

DICTIONARY *perflib_worker_dictionary_create(size_t counter_count)
{
    return dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, perflib_worker_state_size(counter_count));
}

PERFLIB_WORKER_STATE *perflib_worker_state_get(DICTIONARY *workers, const char *key, size_t counter_count)
{
    size_t value_size = perflib_worker_state_size(counter_count);
    PERFLIB_WORKER_STATE *worker = dictionary_set(workers, key, NULL, value_size);
    if (!worker)
        return NULL;

    if (worker->counter_count && worker->counter_count != counter_count)
        return NULL;
    worker->counter_count = counter_count;
    return worker;
}

bool *perflib_worker_state_has_sample(PERFLIB_WORKER_STATE *worker)
{
    return (bool *)worker->data;
}

COUNTER_DATA *perflib_worker_state_counters(PERFLIB_WORKER_STATE *worker)
{
    return (COUNTER_DATA *)((uint8_t *)worker->data + perflib_worker_counters_offset(worker->counter_count));
}

void perflib_dictionary_remove_stale(DICTIONARY *dict, size_t last_collected_offset, usec_t now_ut, bool all)
{
    if (!dict)
        return;

    void *item;
    dfe_start_write(dict, item)
    {
        const usec_t *last_collected = (const usec_t *)((const uint8_t *)item + last_collected_offset);
        if (all || *last_collected != now_ut)
            dictionary_del(dict, item_dfe.name);
    }
    dfe_done(item);
    dictionary_garbage_collect(dict);
}

void perflib_dictionary_mark_unseen(DICTIONARY *dict, size_t seen_offset)
{
    if (!dict)
        return;

    void *item;
    dfe_start_write(dict, item)
    {
        *(bool *)((uint8_t *)item + seen_offset) = false;
    }
    dfe_done(item);
}

void perflib_dictionary_remove_unseen(DICTIONARY *dict, size_t seen_offset)
{
    if (!dict)
        return;

    void *item;
    dfe_start_write(dict, item)
    {
        if (!*(const bool *)((const uint8_t *)item + seen_offset))
            dictionary_del(dict, item_dfe.name);
    }
    dfe_done(item);
    dictionary_garbage_collect(dict);
}

RRDDIM *perflib_rrddim_add(
    RRDSET *st,
    const char *id,
    const char *name,
    collected_number multiplier,
    collected_number divider,
    COUNTER_DATA *cd)
{
    RRD_ALGORITHM algorithm = perflib_counter_type_is_incremental(cd->current.CounterType) ? RRD_ALGORITHM_INCREMENTAL :
                                                                                             RRD_ALGORITHM_ABSOLUTE;

    switch (cd->current.CounterType) {
        case PERF_COUNTER_COUNTER:
        case PERF_SAMPLE_COUNTER:
        case PERF_COUNTER_BULK_COUNT:
            // (N1 - N0) / ((D1 - D0) / F)
            // multiplier *= cd->current.Frequency / 10000000;
            // tested, the frequency is not that useful for netdata
            // we get right results without it.
            break;

        case PERF_COUNTER_QUEUELEN_TYPE:
        case PERF_COUNTER_100NS_QUEUELEN_TYPE:
        case PERF_COUNTER_OBJ_TIME_QUEUELEN_TYPE:
        case PERF_COUNTER_LARGE_QUEUELEN_TYPE:
        case PERF_AVERAGE_BULK: // normally not displayed
            // (N1 - N0) / (D1 - D0)
            break;

        case PERF_OBJ_TIME_TIMER:
        case PERF_COUNTER_TIMER:
        case PERF_100NSEC_TIMER:
        case PERF_PRECISION_SYSTEM_TIMER:
        case PERF_PRECISION_100NS_TIMER:
        case PERF_PRECISION_OBJECT_TIMER:
        case PERF_SAMPLE_FRACTION:
            // 100 * (N1 - N0) / (D1 - D0)
            multiplier *= 100;
            break;

        case PERF_COUNTER_TIMER_INV:
        case PERF_100NSEC_TIMER_INV:
            // 100 * (1 - ((N1 - N0) / (D1 - D0)))
            divider *= COLLECTED_NUMBER_PRECISION;
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_COUNTER_MULTI_TIMER:
            // 100 * ((N1 - N0) / ((D1 - D0) / TB)) / B1
            divider *= COLLECTED_NUMBER_PRECISION;
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_100NSEC_MULTI_TIMER:
            // 100 * ((N1 - N0) / (D1 - D0)) / B1
            divider *= COLLECTED_NUMBER_PRECISION;
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_COUNTER_MULTI_TIMER_INV:
        case PERF_100NSEC_MULTI_TIMER_INV:
            // 100 * (B1 - ((N1 - N0) / (D1 - D0)))
            divider *= COLLECTED_NUMBER_PRECISION;
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_LARGE_RAWCOUNT:
            // N as decimal
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_COUNTER_RAWCOUNT_HEX:
        case PERF_COUNTER_LARGE_RAWCOUNT_HEX:
            // N as hexadecimal
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_COUNTER_DELTA:
        case PERF_COUNTER_LARGE_DELTA:
            // N1 - N0
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            break;

        case PERF_RAW_FRACTION:
        case PERF_LARGE_RAW_FRACTION:
            // 100 * N / B
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            divider *= COLLECTED_NUMBER_PRECISION;
            break;

        case PERF_AVERAGE_TIMER:
            // ((N1 - N0) / TB) / (B1 - B0)
            // divider *= cd->current.Frequency / 10000000;
            break;

        case PERF_ELAPSED_TIME:
            // (D0 - N0) / F
            algorithm = RRD_ALGORITHM_ABSOLUTE;
            divider *= COLLECTED_NUMBER_PRECISION;
            break;

        case PERF_COUNTER_TEXT:
        case PERF_SAMPLE_BASE:
        case PERF_AVERAGE_BASE:
        case PERF_COUNTER_MULTI_BASE:
        case PERF_RAW_BASE:
        case PERF_COUNTER_NODATA:
        case PERF_PRECISION_TIMESTAMP:
        default:
            break;
    }

    return rrddim_add(st, id, name, multiplier, divider, algorithm);
}

#define VALID_DELTA(cd)                                                                                                \
    ((cd)->previous.Time > 0 && (cd)->current.Data >= (cd)->previous.Data && (cd)->current.Time > (cd)->previous.Time)

collected_number perflib_rrddim_set_by_pointer(RRDSET *st, RRDDIM *rd, COUNTER_DATA *cd)
{
    ULONGLONG numerator = 0;
    LONGLONG denominator = 0;
    double doubleValue = 0.0;
    collected_number value;

    switch (cd->current.CounterType) {
        case PERF_COUNTER_COUNTER:
        case PERF_SAMPLE_COUNTER:
        case PERF_COUNTER_BULK_COUNT:
            // (N1 - N0) / ((D1 - D0) / F)
            value = (collected_number)cd->current.Data;
            break;

        case PERF_COUNTER_QUEUELEN_TYPE:
        case PERF_COUNTER_100NS_QUEUELEN_TYPE:
        case PERF_COUNTER_OBJ_TIME_QUEUELEN_TYPE:
        case PERF_COUNTER_LARGE_QUEUELEN_TYPE:
        case PERF_AVERAGE_BULK: // normally not displayed
            // (N1 - N0) / (D1 - D0)
            value = (collected_number)cd->current.Data;
            break;

        case PERF_OBJ_TIME_TIMER:
        case PERF_COUNTER_TIMER:
        case PERF_100NSEC_TIMER:
        case PERF_PRECISION_SYSTEM_TIMER:
        case PERF_PRECISION_100NS_TIMER:
        case PERF_PRECISION_OBJECT_TIMER:
        case PERF_SAMPLE_FRACTION:
            // 100 * (N1 - N0) / (D1 - D0)
            value = (collected_number)cd->current.Data;
            break;

        case PERF_COUNTER_TIMER_INV:
        case PERF_100NSEC_TIMER_INV:
            // 100 * (1 - ((N1 - N0) / (D1 - D0)))
            if (!VALID_DELTA(cd))
                return 0;
            numerator = cd->current.Data - cd->previous.Data;
            denominator = cd->current.Time - cd->previous.Time;
            doubleValue = 100.0 * (1.0 - ((double)numerator / (double)denominator));
            // printf("Display value is (timer-inv): %f%%\n", doubleValue);
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        case PERF_COUNTER_MULTI_TIMER:
            // 100 * ((N1 - N0) / ((D1 - D0) / TB)) / B1
            if (!VALID_DELTA(cd) || !cd->current.Frequency || !cd->current.MultiCounterData)
                return 0;
            numerator = cd->current.Data - cd->previous.Data;
            denominator = cd->current.Time - cd->previous.Time;
            doubleValue = 100.0 * ((double)numerator / ((double)denominator / (double)cd->current.Frequency)) /
                          (double)cd->current.MultiCounterData;
            // printf("Display value is (multi-timer): %f%%\n", doubleValue);
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        case PERF_100NSEC_MULTI_TIMER:
            // 100 * ((N1 - N0) / (D1 - D0)) / B1
            if (!VALID_DELTA(cd) || !cd->current.MultiCounterData)
                return 0;
            numerator = cd->current.Data - cd->previous.Data;
            denominator = cd->current.Time - cd->previous.Time;
            doubleValue = 100.0 * ((double)numerator / (double)denominator) / (double)cd->current.MultiCounterData;
            // printf("Display value is (100ns multi-timer): %f%%\n", doubleValue);
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        case PERF_COUNTER_MULTI_TIMER_INV:
        case PERF_100NSEC_MULTI_TIMER_INV:
            // 100 * (B1 - ((N1 - N0) / (D1 - D0)))
            if (!VALID_DELTA(cd) || !cd->current.MultiCounterData)
                return 0;
            numerator = cd->current.Data - cd->previous.Data;
            denominator = cd->current.Time - cd->previous.Time;
            doubleValue = 100.0 * ((double)cd->current.MultiCounterData - ((double)numerator / (double)denominator));
            // printf("Display value is (multi-timer-inv): %f%%\n", doubleValue);
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_LARGE_RAWCOUNT:
            // N as decimal
            value = (collected_number)cd->current.Data;
            break;

        case PERF_COUNTER_RAWCOUNT_HEX:
        case PERF_COUNTER_LARGE_RAWCOUNT_HEX:
            // N as hexadecimal
            value = (collected_number)cd->current.Data;
            break;

        case PERF_COUNTER_DELTA:
        case PERF_COUNTER_LARGE_DELTA:
            if (!VALID_DELTA(cd))
                return 0;
            value = (collected_number)(cd->current.Data - cd->previous.Data);
            break;

        case PERF_RAW_FRACTION:
        case PERF_LARGE_RAW_FRACTION:
            // 100 * N / B
            if (!cd->current.Time)
                return 0;
            doubleValue = 100.0 * (double)cd->current.Data / (double)cd->current.Time;
            // printf("Display value is (fraction): %f%%\n", doubleValue);
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        case PERF_ELAPSED_TIME:
            if (!cd->current.Frequency || !cd->current.Data || cd->current.Time < (LONGLONG)cd->current.Data)
                return 0;
            doubleValue = (double)(cd->current.Time - cd->current.Data) / (double)cd->current.Frequency;
            value = (collected_number)(doubleValue * COLLECTED_NUMBER_PRECISION);
            break;

        default:
            return 0;
    }

    return rrddim_set_by_pointer(st, rd, value);
}

/*
double perflibCalculateValue(RAW_DATA *current, RAW_DATA *previous) {
    ULONGLONG numerator = 0;
    LONGLONG denominator = 0;
    double doubleValue = 0.0;
    DWORD dwordValue = 0;

    if (NULL == previous) {
        // Return error if the counter type requires two samples to calculate the value.
        switch (current->CounterType) {
            default:
                if (PERF_DELTA_COUNTER != (current->CounterType & PERF_DELTA_COUNTER))
                    break;
                __fallthrough;
                // fallthrough

            case PERF_AVERAGE_TIMER: // Special case.
            case PERF_AVERAGE_BULK:  // Special case.
                // printf(" > The counter type requires two samples but only one sample was provided.\n");
                return NAN;
        }
    }
    else {
        if (current->CounterType != previous->CounterType) {
            // printf(" > The samples have inconsistent counter types.\n");
            return NAN;
        }

        // Check for integer overflow or bad data from provider (the data from
        // sample 2 must be greater than the data from sample 1).
        if (current->Data < previous->Data)
        {
            // Can happen for various reasons. Commonly occurs with the Process counterset when
            // multiple processes have the same name and one of them starts or stops.
            // Normally you'll just drop the older sample and continue.
            // printf("> current (%llu) is smaller than previous (%llu).\n", current->Data, previous->Data);
            return NAN;
        }
    }

    switch (current->CounterType) {
        case PERF_COUNTER_COUNTER:
        case PERF_SAMPLE_COUNTER:
        case PERF_COUNTER_BULK_COUNT:
            // (N1 - N0) / ((D1 - D0) / F)
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            dwordValue = (DWORD)(numerator / ((double)denominator / current->Frequency));
            //printf("Display value is (counter): %lu%s\n", (unsigned long)dwordValue,
            //       (previous->CounterType == PERF_SAMPLE_COUNTER) ? "" : "/sec");
            return (double)dwordValue;

        case PERF_COUNTER_QUEUELEN_TYPE:
        case PERF_COUNTER_100NS_QUEUELEN_TYPE:
        case PERF_COUNTER_OBJ_TIME_QUEUELEN_TYPE:
        case PERF_COUNTER_LARGE_QUEUELEN_TYPE:
        case PERF_AVERAGE_BULK:  // normally not displayed
            // (N1 - N0) / (D1 - D0)
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = (double)numerator / denominator;
            if (previous->CounterType != PERF_AVERAGE_BULK) {
                // printf("Display value is (queuelen): %f\n", doubleValue);
                return doubleValue;
            }
            return NAN;

        case PERF_OBJ_TIME_TIMER:
        case PERF_COUNTER_TIMER:
        case PERF_100NSEC_TIMER:
        case PERF_PRECISION_SYSTEM_TIMER:
        case PERF_PRECISION_100NS_TIMER:
        case PERF_PRECISION_OBJECT_TIMER:
        case PERF_SAMPLE_FRACTION:
            // 100 * (N1 - N0) / (D1 - D0)
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = (double)(100 * numerator) / denominator;
            // printf("Display value is (timer): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_COUNTER_TIMER_INV:
            // 100 * (1 - ((N1 - N0) / (D1 - D0)))
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = 100 * (1 - ((double)numerator / denominator));
            // printf("Display value is (timer-inv): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_100NSEC_TIMER_INV:
            // 100 * (1- (N1 - N0) / (D1 - D0))
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = 100 * (1 - (double)numerator / denominator);
            // printf("Display value is (100ns-timer-inv): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_COUNTER_MULTI_TIMER:
            // 100 * ((N1 - N0) / ((D1 - D0) / TB)) / B1
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            denominator /= current->Frequency;
            doubleValue = 100 * ((double)numerator / denominator) / current->MultiCounterData;
            // printf("Display value is (multi-timer): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_100NSEC_MULTI_TIMER:
            // 100 * ((N1 - N0) / (D1 - D0)) / B1
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = 100 * ((double)numerator / (double)denominator) / (double)current->MultiCounterData;
            // printf("Display value is (100ns multi-timer): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_COUNTER_MULTI_TIMER_INV:
        case PERF_100NSEC_MULTI_TIMER_INV:
            // 100 * (B1 - ((N1 - N0) / (D1 - D0)))
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = 100.0 * ((double)current->MultiCounterData - ((double)numerator / (double)denominator));
            // printf("Display value is (multi-timer-inv): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_LARGE_RAWCOUNT:
            // N as decimal
            // printf("Display value is (rawcount): %llu\n", current->Data);
            return (double)current->Data;

        case PERF_COUNTER_RAWCOUNT_HEX:
        case PERF_COUNTER_LARGE_RAWCOUNT_HEX:
            // N as hexadecimal
            // printf("Display value is (hex): 0x%llx\n", current->Data);
            return (double)current->Data;

        case PERF_COUNTER_DELTA:
        case PERF_COUNTER_LARGE_DELTA:
            // N1 - N0
            // printf("Display value is (delta): %llu\n", current->Data - previous->Data);
            return (double)(current->Data - previous->Data);

        case PERF_RAW_FRACTION:
        case PERF_LARGE_RAW_FRACTION:
            // 100 * N / B
            doubleValue = 100.0 * (double)current->Data / (double)current->Time;
            // printf("Display value is (fraction): %f%%\n", doubleValue);
            return doubleValue;

        case PERF_AVERAGE_TIMER:
            // ((N1 - N0) / TB) / (B1 - B0)
            numerator = current->Data - previous->Data;
            denominator = current->Time - previous->Time;
            doubleValue = (double)numerator / (double)current->Frequency / (double)denominator;
            // printf("Display value is (average timer): %f seconds\n", doubleValue);
            return doubleValue;

        case PERF_ELAPSED_TIME:
            // (D0 - N0) / F
            doubleValue = (double)(current->Time - current->Data) / (double)current->Frequency;
            // printf("Display value is (elapsed time): %f seconds\n", doubleValue);
            return doubleValue;

        case PERF_COUNTER_TEXT:
        case PERF_SAMPLE_BASE:
        case PERF_AVERAGE_BASE:
        case PERF_COUNTER_MULTI_BASE:
        case PERF_RAW_BASE:
        case PERF_COUNTER_NODATA:
        case PERF_PRECISION_TIMESTAMP:
            // printf(" > Non-printing counter type: 0x%08x\n", current->CounterType);
            return NAN;
            break;

        default:
            // printf(" > Unrecognized counter type: 0x%08x\n", current->CounterType);
            return NAN;
            break;
    }
}
*/

static bool perflib_chart_dims_fit(const struct perflib_chart *c, const char *type)
{
    if (likely(c->dim_count <= PERFLIB_CHART_MAX_DIMS))
        return true;

    nd_log_limit_static_thread_var(erl, 3600, 0);
    nd_log_limit(
        &erl,
        NDLS_COLLECTORS,
        NDLP_ERR,
        "perflib chart '%s.%s' has %zu dimensions, more than %d; not collected",
        c->type ? c->type : type,
        c->id ? c->id : "",
        c->dim_count,
        PERFLIB_CHART_MAX_DIMS);
    return false;
}

// Creates the chart and its dimensions on first use (dimensions, then the label, so the label precedes the first
// rrdset_done()), then writes the dimensions marked in set[]: values[] (typed dimensions write their counter). The
// rest stay unset, so rrdset_done() stores a gap for them; an incremental one restarts its rate when its counter is
// back (missed[d]: its previous read failed). Every dimension is created, set or not, except that a
// typed dimension takes its algorithm from its counter type: the chart is not created (NULL) until all its typed
// counters were read in one collection. The caller completes the sample.
static RRDSET *perflib_chart_write(
    const struct perflib_chart *c,
    RRDSET **st,
    RRDDIM **rd[],
    COUNTER_DATA *cd[],
    const char *type,
    const char *id,
    const char *module,
    const char *label_key,
    const char *label_value,
    const collected_number *values,
    const bool *set,
    const bool *missed,
    int update_every,
    bool *created)
{
    *created = false;
    if (unlikely(!*st)) {
        for (size_t d = 0; d < c->dim_count; d++) {
            if (c->dims[d].typed && !set[d])
                return NULL;
        }

        *st = rrdset_create_localhost(
            c->type ? c->type : type,
            id,
            NULL,
            c->family,
            c->context,
            c->title,
            c->units,
            PLUGIN_WINDOWS_NAME,
            module,
            c->priority,
            update_every,
            c->chart_type);

        for (size_t d = 0; d < c->dim_count; d++) {
            const struct perflib_chart_dim *dim = &c->dims[d];
            *rd[d] = dim->typed ?
                         perflib_rrddim_add(*st, dim->id, dim->name, dim->multiplier, dim->divisor, cd[d]) :
                         rrddim_add(*st, dim->id, dim->name, dim->multiplier, dim->divisor, dim->algorithm);
        }

        if (label_key)
            rrdlabels_add((*st)->rrdlabels, label_key, label_value, RRDLABEL_SRC_AUTO);
        *created = true;
    }

    bool hook = c->values || c->instance_values;
    for (size_t d = 0; d < c->dim_count; d++) {
        if (!set[d])
            continue;

        // A counter read again after a failed read: the dimension's last value is from before its gap, so restart its
        // rate, as rrdset_restart_rates() does for a chart, instead of putting the whole missed delta into one point.
        // Its first value back is the new baseline. Not for hook charts: they are skipped whole when a counter is
        // missing, and rrdset_done() spreads the delta over the real gap.
        RRDDIM *r = *rd[d];
        if (!hook && !*created && missed[d] &&
            (r->algorithm == RRD_ALGORITHM_INCREMENTAL || r->algorithm == RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL))
            r->collector.counter = 0;

        if (c->dims[d].typed)
            perflib_rrddim_set_by_pointer(*st, *rd[d], cd[d]);
        else
            rrddim_set_by_pointer(*st, *rd[d], values[d]);
    }
    return *st;
}

// set[d] holds whether dimension d's keyed counter was read this collection; keyless dimensions (filled by a value
// hook) are marked set. Returns false when the chart has keyed counters and none was read; *all: every one was read.
static bool perflib_chart_dims_read(const struct perflib_chart *c, bool *set, bool *all)
{
    bool any = false;
    *all = true;
    for (size_t d = 0; d < c->dim_count; d++) {
        if (!c->dims[d].cd.key)
            set[d] = true;
        else if (set[d])
            any = true;
        else
            *all = false;
    }
    return any || *all;
}

void perflib_charts_collect(
    struct perflib_chart *charts,
    size_t count,
    const char *type,
    const char *module,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    perflib_counter_read_cb read,
    int update_every)
{
    for (size_t i = 0; i < count; i++) {
        struct perflib_chart *c = &charts[i];
        if (!perflib_chart_dims_fit(c, type))
            continue;

        // missed[d]: the counter's previous read failed; .updated keeps each read's outcome, set here so that it
        // does not depend on the read callback
        bool dim_set[PERFLIB_CHART_MAX_DIMS], missed[PERFLIB_CHART_MAX_DIMS];
        for (size_t d = 0; d < c->dim_count; d++) {
            COUNTER_DATA *counter = &c->dims[d].cd;
            missed[d] = counter->key && !counter->updated;
            dim_set[d] = counter->key && read(pDataBlock, pObjectType, counter);
            if (counter->key)
                counter->updated = dim_set[d];
        }

        bool all;
        if (!perflib_chart_dims_read(c, dim_set, &all))
            continue;

        collected_number values[PERFLIB_CHART_MAX_DIMS];
        if (c->values) {
            // a hook fills every value: it needs all its counters
            if (!all || !c->values(c, pDataBlock, pObjectType, values))
                continue;
        } else {
            for (size_t d = 0; d < c->dim_count; d++)
                values[d] = (collected_number)c->dims[d].cd.current.Data;
        }

        RRDDIM **rd[PERFLIB_CHART_MAX_DIMS];
        COUNTER_DATA *cd[PERFLIB_CHART_MAX_DIMS];
        for (size_t d = 0; d < c->dim_count; d++) {
            rd[d] = &c->dims[d].rd;
            cd[d] = &c->dims[d].cd;
        }

        bool created;
        RRDSET *st = perflib_chart_write(
            c,
            &c->st,
            rd,
            cd,
            type,
            c->id,
            module,
            NULL,
            NULL,
            values,
            dim_set,
            missed,
            update_every,
            &created);
        if (st)
            rrdset_done(st);
    }
}

static void perflib_instance_charts_alloc(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state)
{
    size_t dims = 0;
    for (size_t i = 0; i < set->count; i++)
        dims += set->charts[i].dim_count;

    state->set = set;
    state->st = callocz(set->count ? set->count : 1, sizeof(*state->st));
    state->rd = callocz(dims ? dims : 1, sizeof(*state->rd));
    state->cd = callocz(dims ? dims : 1, sizeof(*state->cd));

    size_t k = 0;
    for (size_t i = 0; i < set->count; i++) {
        for (size_t d = 0; d < set->charts[i].dim_count; d++)
            state->cd[k++] = set->charts[i].dims[d].cd;
    }
}

RRDSET *perflib_instance_chart_update(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state,
    size_t chart_index,
    const char *id,
    const char *label_value,
    const struct perflib_instance *inst,
    int update_every,
    bool *created)
{
    *created = false;
    if (unlikely(chart_index >= set->count || (!set->read && !inst->pi)))
        return NULL;

    if (unlikely(!state->set))
        perflib_instance_charts_alloc(set, state);
    else if (unlikely(state->set != set))
        return NULL;

    const struct perflib_chart *c = &set->charts[chart_index];
    if (!perflib_chart_dims_fit(c, set->type))
        return NULL;

    size_t first = 0;
    for (size_t i = 0; i < chart_index; i++)
        first += set->charts[i].dim_count;
    COUNTER_DATA *counters = &state->cd[first];

    // as in perflib_charts_collect()
    bool dim_set[PERFLIB_CHART_MAX_DIMS], missed[PERFLIB_CHART_MAX_DIMS];
    for (size_t d = 0; d < c->dim_count; d++) {
        missed[d] = counters[d].key && !counters[d].updated;
        if (!counters[d].key)
            dim_set[d] = false;
        else if (set->read)
            dim_set[d] = set->read(inst, &counters[d]);
        else
            dim_set[d] = perflibGetInstanceCounter(inst->pDataBlock, inst->pObjectType, inst->pi, &counters[d]);
        if (counters[d].key)
            counters[d].updated = dim_set[d];
    }

    bool all;
    if (!perflib_chart_dims_read(c, dim_set, &all))
        return NULL;

    collected_number values[PERFLIB_CHART_MAX_DIMS];
    if (c->instance_values) {
        // a hook fills every value: it needs all its counters
        if (!all || !c->instance_values(c, inst, counters, values))
            return NULL;
    } else {
        for (size_t d = 0; d < c->dim_count; d++)
            values[d] = (collected_number)counters[d].current.Data;
    }

    RRDDIM **rd[PERFLIB_CHART_MAX_DIMS];
    COUNTER_DATA *cd[PERFLIB_CHART_MAX_DIMS];
    for (size_t d = 0; d < c->dim_count; d++) {
        rd[d] = &state->rd[first + d];
        cd[d] = &counters[d];
    }

    return perflib_chart_write(
        c,
        &state->st[chart_index],
        rd,
        cd,
        set->type,
        id,
        set->module,
        set->label_key,
        label_value,
        values,
        dim_set,
        missed,
        update_every,
        created);
}

void perflib_instance_charts_collect(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state,
    const char *instance_id,
    const char *label_value,
    const struct perflib_instance *inst,
    int update_every)
{
    if (unlikely(state->set && state->set != set))
        return;

    const char *prefix = set->id_prefix ? set->id_prefix : "";
    for (size_t i = 0; i < set->count; i++) {
        // the id is used only to create the chart: build it only while the chart does not exist
        char id[RRD_ID_LENGTH_MAX + 1] = "";
        if (!state->st || !state->st[i]) {
            if (set->chart_id)
                set->chart_id(set, &set->charts[i], instance_id, id, sizeof(id));
            else if (set->charts[i].id)
                snprintfz(id, RRD_ID_LENGTH_MAX, "%s%s_%s", prefix, instance_id, set->charts[i].id);
            else
                snprintfz(id, RRD_ID_LENGTH_MAX, "%s%s", prefix, instance_id);
        }

        bool created;
        RRDSET *st = perflib_instance_chart_update(set, state, i, id, label_value, inst, update_every, &created);
        if (st)
            rrdset_done(st);
    }
}

void perflib_instance_charts_release(struct perflib_instance_charts *state)
{
    for (size_t i = 0; state->set && i < state->set->count; i++) {
        if (state->st[i])
            rrdset_is_obsolete___safe_from_collector_thread(state->st[i]);
    }

    freez(state->st);
    freez(state->rd);
    freez(state->cd);
    memset(state, 0, sizeof(*state));
}

// --------------------------------------------------------------------------------------------------------------------
// unit test: a counter that cannot be read leaves only its own dimension unset (-W perflibrrdtest)

static const char *perflib_rrd_ut_missing[4]; // the counter keys the fake reads fail this collection
static size_t perflib_rrd_ut_hook_calls;
static bool perflib_rrd_ut_hook_fails;
static uint64_t perflib_rrd_ut_data;

static void perflib_rrd_ut_set_missing(const char *a, const char *b, const char *c)
{
    perflib_rrd_ut_missing[0] = a;
    perflib_rrd_ut_missing[1] = b;
    perflib_rrd_ut_missing[2] = c;
    perflib_rrd_ut_missing[3] = NULL;
}

// Keys starting with "typed" read as PERF_COUNTER_COUNTER (incremental), "hex" as PERF_COUNTER_RAWCOUNT_HEX (type 0),
// the rest as PERF_COUNTER_RAWCOUNT.
static bool perflib_rrd_ut_read(
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    COUNTER_DATA *cd)
{
    // like some custom readers, it leaves cd->updated alone: the helper keeps it
    cd->previous = cd->current;
    for (size_t i = 0; perflib_rrd_ut_missing[i]; i++) {
        if (strcmp(cd->key, perflib_rrd_ut_missing[i]) == 0) {
            cd->current = RAW_DATA_EMPTY;
            return false;
        }
    }

    cd->current = (RAW_DATA){
        .CounterType = strncmp(cd->key, "typed", 5) == 0 ? PERF_COUNTER_COUNTER :
                       strncmp(cd->key, "hex", 3) == 0   ? PERF_COUNTER_RAWCOUNT_HEX :
                                                           PERF_COUNTER_RAWCOUNT,
        .Data = perflib_rrd_ut_data,
    };
    return true;
}

static bool perflib_rrd_ut_instance_read(const struct perflib_instance *inst __maybe_unused, COUNTER_DATA *cd)
{
    return perflib_rrd_ut_read(NULL, NULL, cd);
}

static bool perflib_rrd_ut_values(
    struct perflib_chart *chart,
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    collected_number *values)
{
    perflib_rrd_ut_hook_calls++;
    if (perflib_rrd_ut_hook_fails)
        return false;

    for (size_t d = 0; d < chart->dim_count; d++)
        values[d] = 7;
    return true;
}

enum { PERFLIB_RRD_UT_PLAIN, PERFLIB_RRD_UT_HOOK, PERFLIB_RRD_UT_TYPED, PERFLIB_RRD_UT_RATE };

static struct perflib_chart perflib_rrd_ut_charts[] = {
    [PERFLIB_RRD_UT_PLAIN] = {
        .id = "plain",
        .context = "perflib_rrd_ut.plain",
        .title = "plain",
        .units = "n",
        .priority = 1,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("plain a", "a", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("plain b", "b", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [PERFLIB_RRD_UT_HOOK] = {
        .id = "hook",
        .context = "perflib_rrd_ut.hook",
        .title = "hook",
        .units = "n",
        .priority = 2,
        .chart_type = RRDSET_TYPE_LINE,
        .values = perflib_rrd_ut_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("hook a", "a", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM(NULL, "b", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [PERFLIB_RRD_UT_TYPED] = {
        .id = "typed",
        .context = "perflib_rrd_ut.typed",
        .title = "typed",
        .units = "n",
        .priority = 3,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM_TYPED("typed a", "a", NULL, 1, 1),
            PERFLIB_DIM("plain c", "b", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    [PERFLIB_RRD_UT_RATE] = {
        .id = "rate",
        .context = "perflib_rrd_ut.rate",
        .title = "rate",
        .units = "n/s",
        .priority = 5,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("rate a", "a", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("rate b", "b", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("hex c", "c", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart perflib_rrd_ut_instance_charts[] = {
    {
        .id = "inst",
        .context = "perflib_rrd_ut.inst",
        .title = "inst",
        .units = "n",
        .priority = 4,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("inst a", "a", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("inst b", "b", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_instance_chart_set perflib_rrd_ut_instance_set = PERFLIB_INSTANCE_CHART_SET(
    perflib_rrd_ut_instance_charts,
    .type = "perflib_rrd_ut",
    .module = "PerflibRrdTest",
    .read = perflib_rrd_ut_instance_read);

static int perflib_rrd_ut_check(bool ok, const char *what)
{
    if (ok)
        return 0;

    fprintf(stderr, "perflib rrd unittest: FAILED: %s\n", what);
    return 1;
}

// counter: how many collections set the dimension; done: how many rrdset_done() calls the chart got
static int perflib_rrd_ut_check_chart(
    const char *step,
    const struct perflib_chart *c,
    uint32_t done,
    uint32_t a,
    uint32_t b)
{
    char what[256];
    snprintfz(what, sizeof(what), "%s: chart '%s' done %u, dims set %u and %u", step, c->id, done, a, b);

    if (!c->st)
        return perflib_rrd_ut_check(done == 0, what);

    return perflib_rrd_ut_check(
        c->st->counter_done == done && c->dims[0].rd && c->dims[1].rd && c->dims[0].rd->collector.counter == a &&
            c->dims[1].rd->collector.counter == b,
        what);
}

// One collection, a second after the previous one: rrdset_done() ignores a sample not newer than the chart's last.
static void perflib_rrd_ut_collect(void)
{
    sleep_usec(1100 * USEC_PER_MS);
    perflib_rrd_ut_data += 100;
    perflib_charts_collect(
        perflib_rrd_ut_charts,
        _countof(perflib_rrd_ut_charts),
        "perflib_rrd_ut",
        "PerflibRrdTest",
        NULL,
        NULL,
        perflib_rrd_ut_read,
        1);
}

// One collection of the instance chart, a second after the previous one; completes the sample when written.
static RRDSET *
perflib_rrd_ut_instance_update(struct perflib_instance_charts *state, struct perflib_instance *inst, bool *created)
{
    sleep_usec(1100 * USEC_PER_MS);
    perflib_rrd_ut_data += 100;
    RRDSET *st =
        perflib_instance_chart_update(&perflib_rrd_ut_instance_set, state, 0, "inst_x", NULL, inst, 1, created);
    if (st)
        rrdset_done(st);
    return st;
}

static int perflib_rrd_ut_check_instance(
    const char *step,
    const struct perflib_instance_charts *state,
    uint32_t a,
    uint32_t b)
{
    char what[256];
    snprintfz(what, sizeof(what), "%s: dims set %u and %u", step, a, b);
    return perflib_rrd_ut_check(
        state->rd && state->rd[0] && state->rd[1] && state->rd[0]->collector.counter == a &&
            state->rd[1]->collector.counter == b,
        what);
}

int perflib_rrd_unittest(void)
{
    struct perflib_chart *plain = &perflib_rrd_ut_charts[PERFLIB_RRD_UT_PLAIN];
    struct perflib_chart *hook = &perflib_rrd_ut_charts[PERFLIB_RRD_UT_HOOK];
    struct perflib_chart *typed = &perflib_rrd_ut_charts[PERFLIB_RRD_UT_TYPED];
    struct perflib_chart *rate = &perflib_rrd_ut_charts[PERFLIB_RRD_UT_RATE];
    int errors = 0;

    // 1: plain b missing on the first collection: the chart is created with both dimensions, only a is set;
    //    typed a missing: the typed chart waits for its counter type
    perflib_rrd_ut_set_missing("plain b", "typed a", NULL);
    perflib_rrd_ut_collect();
    errors += perflib_rrd_ut_check_chart("1", plain, 1, 1, 0);
    errors += perflib_rrd_ut_check_chart("1", hook, 1, 1, 1);
    errors += perflib_rrd_ut_check(perflib_rrd_ut_hook_calls == 1, "1: hook called once");
    errors += perflib_rrd_ut_check(typed->st == NULL, "1: typed chart not created");
    errors += perflib_rrd_ut_check_chart("1", rate, 1, 1, 1);

    // 2: no plain counter read: the chart is skipped; the hook's counter missing: the hook does not run
    perflib_rrd_ut_set_missing("plain a", "plain b", "hook a");
    perflib_rrd_ut_collect();
    errors += perflib_rrd_ut_check_chart("2", plain, 1, 1, 0);
    errors += perflib_rrd_ut_check_chart("2", hook, 1, 1, 1);
    errors += perflib_rrd_ut_check(perflib_rrd_ut_hook_calls == 1, "2: hook not called");
    errors += perflib_rrd_ut_check_chart("2", typed, 1, 1, 1);
    errors += perflib_rrd_ut_check(
        typed->dims[0].rd && typed->dims[0].rd->algorithm == RRD_ALGORITHM_INCREMENTAL,
        "2: typed dimension created from its counter type");

    // 2b: rate b missing: only rate a is set; plain a and b are read again, the hook runs again
    perflib_rrd_ut_set_missing("rate b", NULL, NULL);
    perflib_rrd_ut_collect();
    errors += perflib_rrd_ut_check_chart("2b", rate, 3, 3, 2);
    errors += perflib_rrd_ut_check_chart("2b", plain, 2, 2, 1);
    errors += perflib_rrd_ut_check(perflib_rrd_ut_hook_calls == 2, "2b: hook called again");

    // 3: rate b back: it restarts its rate (its counter starts over), rate a does not; the typed counter missing
    //    after creation: only it is unset; the hook fails: the chart is skipped
    perflib_rrd_ut_set_missing("typed a", NULL, NULL);
    perflib_rrd_ut_hook_fails = true;
    perflib_rrd_ut_collect();
    perflib_rrd_ut_hook_fails = false;
    errors += perflib_rrd_ut_check_chart("3", plain, 3, 3, 2);
    errors += perflib_rrd_ut_check_chart("3", hook, 2, 2, 2);
    errors += perflib_rrd_ut_check(perflib_rrd_ut_hook_calls == 3, "3: hook called and failed");
    errors += perflib_rrd_ut_check_chart("3", typed, 3, 2, 3);
    errors += perflib_rrd_ut_check_chart("3", rate, 4, 4, 1);
    errors += perflib_rrd_ut_check(
        rate->dims[2].rd && rate->dims[2].rd->collector.counter == 4,
        "3: a counter of type 0 read every time does not restart its rate");

    // per instance: the same rule through perflib_instance_chart_update()
    struct perflib_instance_charts state = {0};
    struct perflib_instance inst = {0};
    bool created;
    RRDSET *st;

    // 1: b missing: the chart is created with both dimensions, only a is set
    perflib_rrd_ut_set_missing("inst b", NULL, NULL);
    st = perflib_rrd_ut_instance_update(&state, &inst, &created);
    errors += perflib_rrd_ut_check(st && created, "instance 1: chart created with one counter missing");
    errors += perflib_rrd_ut_check_instance("instance 1", &state, 1, 0);

    // 2: nothing read: NULL
    perflib_rrd_ut_set_missing("inst a", "inst b", NULL);
    st = perflib_rrd_ut_instance_update(&state, &inst, &created);
    errors += perflib_rrd_ut_check(st == NULL, "instance 2: nothing read, NULL");

    // 3: both back after a failed read: both restart their rate
    perflib_rrd_ut_set_missing(NULL, NULL, NULL);
    st = perflib_rrd_ut_instance_update(&state, &inst, &created);
    errors += perflib_rrd_ut_check(st != NULL, "instance 3: chart updated");
    errors += perflib_rrd_ut_check_instance("instance 3", &state, 1, 1);

    // 4: both read again: no restart
    st = perflib_rrd_ut_instance_update(&state, &inst, &created);
    errors += perflib_rrd_ut_check(st != NULL, "instance 4: chart updated");
    errors += perflib_rrd_ut_check_instance("instance 4", &state, 2, 2);

    perflib_instance_charts_release(&state);
    perflib_rrd_ut_set_missing(NULL, NULL, NULL);

    fprintf(stderr, "perflib rrd unittest: %s\n", errors ? "FAILED" : "OK");
    return errors;
}
