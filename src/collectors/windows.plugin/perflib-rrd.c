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

// Interval average of a PERF_AVERAGE_TIMER/PERF_AVERAGE_BULK counter, whose base is stored in Time.
// Returns the base delta, or 0 for an idle interval; false when the two samples cannot form an interval.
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
// rrdset_done()), then writes values[] (typed dimensions write their counter). The caller completes the sample.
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
    int update_every,
    bool *created)
{
    *created = false;
    if (unlikely(!*st)) {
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

    for (size_t d = 0; d < c->dim_count; d++) {
        if (c->dims[d].typed)
            perflib_rrddim_set_by_pointer(*st, *rd[d], cd[d]);
        else
            rrddim_set_by_pointer(*st, *rd[d], values[d]);
    }
    return *st;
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

        bool ok = true;
        for (size_t d = 0; d < c->dim_count; d++) {
            if (c->dims[d].cd.key && !read(pDataBlock, pObjectType, &c->dims[d].cd))
                ok = false;
        }
        if (!ok)
            continue;

        collected_number values[PERFLIB_CHART_MAX_DIMS];
        if (c->values) {
            if (!c->values(c, pDataBlock, pObjectType, values))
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
        rrdset_done(
            perflib_chart_write(c, &c->st, rd, cd, type, c->id, module, NULL, NULL, values, update_every, &created));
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

    bool ok = true;
    for (size_t d = 0; d < c->dim_count; d++) {
        if (!counters[d].key)
            continue;

        bool read = set->read ? set->read(inst, &counters[d]) :
                                perflibGetInstanceCounter(inst->pDataBlock, inst->pObjectType, inst->pi, &counters[d]);
        if (!read)
            ok = false;
    }
    if (!ok)
        return NULL;

    collected_number values[PERFLIB_CHART_MAX_DIMS];
    if (c->instance_values) {
        if (!c->instance_values(c, inst, counters, values))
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
