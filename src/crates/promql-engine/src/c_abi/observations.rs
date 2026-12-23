// SPDX-License-Identifier: GPL-3.0-or-later
//! Wire snapshots keep duration and counter representations independent of Rust layouts.
use super::types;
use crate::base::accounting;

pub(crate) fn duration(value: std::time::Duration) -> types::Duration {
    types::Duration {
        seconds: value.as_secs(),
        nanoseconds: value.subsec_nanos(),
        reserved: 0,
    }
}

pub(crate) fn query(value: &accounting::QueryObservations) -> types::QueryObservations {
    types::QueryObservations {
        statistics: types::Statistics {
            timings: types::StatisticsTimings {
                eval_total_time: duration(value.statistics.timings.eval_total_time),
                query_preparation_time: duration(value.statistics.timings.query_preparation_time),
                inner_eval_time: duration(value.statistics.timings.inner_eval_time),
                exec_queue_time: duration(value.statistics.timings.exec_queue_time),
                exec_total_time: duration(value.statistics.timings.exec_total_time),
            },
            samples: types::StatisticsSamples {
                total_queryable_samples: value.statistics.samples.total_queryable_samples,
                samples_read: value.statistics.samples.samples_read,
                peak_samples: value.statistics.samples.peak_samples,
            },
        },
        provider_calls: value.provider_calls,
        samples_fetched: value.samples_fetched,
        work: value.work,
        output_samples: value.output_samples,
        elapsed: duration(value.elapsed),
        counter_overflowed: u32::from(value.counter_overflowed),
        reserved: 0,
    }
}

pub(crate) fn engine(value: &accounting::EngineObservations) -> types::EngineObservations {
    types::EngineObservations {
        active_executions: value.active_executions,
        peak_executions: value.peak_executions,
        completed_executions: value.completed_executions,
        elapsed: duration(value.elapsed),
        counter_overflowed: u32::from(value.counter_overflowed),
        reserved: 0,
    }
}
