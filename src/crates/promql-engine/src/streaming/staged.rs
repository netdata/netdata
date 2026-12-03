// SPDX-License-Identifier: GPL-3.0-or-later
//! Publish a completed vector on its output clock.
use super::*;
use crate::{query_scopes::Traversal, result::OwnedValue};

pub(super) struct ProductiveTick {
    before_output: Option<LabelProjection>,
    during_output: bool,
    delayed: bool,
    values: AccountedVec<(usize, OwnedValue)>,
    floats: OwnedSamples,
}

impl ProductiveTick {
    pub(super) fn new(
        before_output: Option<LabelProjection>,
        during_output: bool,
        delayed: bool,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            before_output,
            during_output,
            delayed,
            values: AccountedVec::new(account, MemoryKind::Workspace),
            floats: OwnedSamples::new(account, 0),
        }
    }

    pub(super) fn push(&mut self, ordinal: usize, value: OwnedValue) {
        if matches!(value, OwnedValue::Float(_)) {
            self.floats.add(1);
        }
        self.values.push((ordinal, value));
    }

    pub(super) fn check_before<Q: QueryProvider>(
        &self,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if let Some(projection) = self.before_output {
            let mut seen = crate::evaluator::UniqueKinds::new(account);
            for &(ordinal, _) in &self.values {
                control.check()?;
                let key = catalog
                    .with_series(selector, ordinal, |series| {
                        projected_hash(series, projection, control, account)
                    })
                    .expect("expanded selector series")?;
                seen.insert((key, 1), account, control)?;
            }
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn publish<Q: QueryProvider, S: OutputSink>(
        mut self,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        projection: LabelProjection,
        grid: Grid,
        sink: &mut S,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let mut cleaned = self
            .during_output
            .then(|| crate::evaluator::UniqueKinds::new(account));
        for (position, (ordinal, value)) in self.values.into_iter().enumerate() {
            control.check()?;
            catalog
                .with_series(selector, ordinal, |series| {
                    let (_, labels) = projected_labels(series, projection, control, account)?;
                    if let Some(seen) = &mut cleaned {
                        let key = crate::label_hash::full_views(
                            labels.iter().copied(),
                            control,
                            account,
                        )?;
                        seen.insert((key, 1), account, control)?;
                    }
                    let id = if self.delayed { position } else { ordinal };
                    let mut clock = Traversal::new(grid, true);
                    while let Some((time_ms, _)) = clock.current() {
                        control.check()?;
                        scheduled_output::emit_point(
                            sink,
                            id,
                            &labels,
                            SampleRef {
                                time_ms,
                                start_time_ms: 0,
                                value: value.as_ref(),
                            },
                            control,
                            account,
                        )?;
                        account.output(1);
                        clock.advance();
                    }
                    Ok::<(), ExecutionError>(())
                })
                .expect("expanded selector series")?;
            if matches!(value, OwnedValue::Float(_)) {
                self.floats.resize(self.floats.units() - 1);
            }
        }
        Ok(())
    }
}
