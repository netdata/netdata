// SPDX-License-Identifier: GPL-3.0-or-later
//! Composable per-tick operators with ordinal-owned labels and no time-indexed storage.
use super::*;
use crate::{
    instant_select::ResumePoint,
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::LabelRef,
    streaming::{
        Row,
        selector::{SelectorPoint, SelectorValue},
    },
};

pub(super) enum TickValue {
    Selected(Option<ResumePoint<ValueParts>>),
    Computed(ValueParts),
}

impl TickValue {
    pub(super) fn owned(&self) -> &OwnedValue {
        match self {
            Self::Selected(point) => &point.as_ref().expect("selected tick value").parts().2.value,
            Self::Computed(value) => &value.value,
        }
    }

    pub(super) fn as_ref(&self) -> SampleValueRef<'_> {
        self.owned().as_ref()
    }
}

pub(super) struct TickSample {
    pub(super) ordinal: usize,
    pub(super) value: TickValue,
    source_time_ms: i64,
    source_start_time_ms: i64,
    drop_name: bool,
}

impl TickSample {
    pub(super) fn selected(ordinal: usize, point: ResumePoint<ValueParts>) -> Self {
        let (source_time_ms, source_start_time_ms, _) = point.parts();
        Self {
            ordinal,
            value: TickValue::Selected(Some(point)),
            source_time_ms,
            source_start_time_ms,
            drop_name: false,
        }
    }

    pub(super) fn synthetic_float(ordinal: usize, value: f64, time_ms: i64) -> Self {
        Self {
            ordinal,
            value: TickValue::Computed(ValueParts {
                value: OwnedValue::Float(value),
                float_samples: None,
            }),
            source_time_ms: time_ms,
            source_start_time_ms: 0,
            drop_name: false,
        }
    }

    pub(super) fn computed(sample: crate::evaluator::EvaluatedSample<'_>) -> Self {
        Self {
            ordinal: sample.ordinal,
            value: TickValue::Computed(ValueParts {
                value: sample.value,
                float_samples: sample.float_samples,
            }),
            source_time_ms: sample.source_time_ms,
            source_start_time_ms: sample.source_start_time_ms,
            drop_name: sample.drop_name,
        }
    }
}

pub(super) struct TickVector {
    pub(super) time_ms: i64,
    pub(super) samples: AccountedVec<TickSample>,
}

impl TickVector {
    pub(super) fn with_capacity(time_ms: i64, capacity: usize, account: &QueryAccounting) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        Self {
            time_ms,
            samples: AccountedVec::with_capacity_in(capacity, Some(&workspace)),
        }
    }

    pub(super) fn set_request_time(&mut self, time_ms: i64) {
        self.time_ms = time_ms;
    }

    pub(super) fn set_computed_time(&mut self, time_ms: i64) {
        self.time_ms = time_ms;
        for sample in &mut self.samples {
            sample.source_time_ms = time_ms;
        }
    }
}

struct Node<'q> {
    ast: NodeId,
    input: Option<usize>,
    parameters: AccountedVec<usize>,
    operation: Operation,
    projection: LabelProjection,
    fixed: bool,
    label_operation: Option<AccountedBox<crate::label_functions::LabelOperation<'q>>>,
    histogram: Option<HistogramSpec<'q>>,
}

pub(super) enum MapOperator {
    Value(Map),
    Sort(bool),
    ToScalar,
    ToVector,
    HistogramCall(crate::histogram_call::Function),
}

enum Operation {
    Selector(Plan),
    Aggregate,
    Map(MapOperator),
    Absence,
    Scalar(streaming_scalar::OperandPlan),
    ToScalar,
    ToVector,
}

pub(in crate::execution) struct Graph<'q> {
    nodes: AccountedVec<Node<'q>>,
    root: usize,
    map_grid: Grid,
    fixed: bool,
}

enum RuntimeState<'d, 'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    Selector(group::SelectorState<'r, 'q, Q>),
    Aggregate(group::AggregateState<'d, 'r>),
    Map(MapState),
    Absence(AbsenceState),
    Scalar(streaming_scalar::OperandPlan),
    Conversion(ConversionState),
    Histogram(HistogramState),
}

enum Produced<'s> {
    Vector(usize, &'s mut TickVector),
    Scalar(f64),
}

impl<Q> RuntimeState<'_, '_, '_, Q>
where
    Q: QueryProvider,
{
    fn sync_resources(&mut self) {
        if let Self::Selector(state) = self {
            state.sync_resources();
        }
    }

    fn take_output(&mut self) -> TickVector {
        match self {
            Self::Selector(state) => state.output.take().expect("produced selector vector"),
            Self::Aggregate(state) => state.output.take().expect("produced aggregate vector"),
            Self::Map(_) => unreachable!("maps transform their input vector"),
            Self::Absence(state) => state.output.take().expect("produced absence vector"),
            Self::Scalar(_) => unreachable!("scalar has no vector output"),
            Self::Conversion(state) => state.output.take().expect("produced conversion vector"),
            Self::Histogram(state) => state.output.take().expect("produced histogram vector"),
        }
    }

    fn restore_output(&mut self, output: TickVector) {
        match self {
            Self::Selector(state) => state.output = Some(output),
            Self::Aggregate(state) => state.output = Some(output),
            Self::Map(_) => unreachable!("maps transform their input vector"),
            Self::Absence(state) => state.output = Some(output),
            Self::Scalar(_) => unreachable!("scalar has no vector output"),
            Self::Conversion(state) => state.output = Some(output),
            Self::Histogram(state) => state.output = Some(output),
        }
    }
}

pub(super) struct CollisionState {
    by_ordinal: AccountedVec<usize>,
    stamps: AccountedVec<u64>,
    generation: u64,
}

impl CollisionState {
    pub(super) fn new(
        count: usize,
        mut hash: impl FnMut(usize) -> Result<u64, ExecutionError>,
        mut same: impl FnMut(usize, usize) -> Result<bool, Interrupted>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut hashes = AccountedVec::with_capacity_in(count, Some(&workspace));
        for ordinal in 0..count {
            hashes.push(hash(ordinal)?);
        }
        let mut by_ordinal = AccountedVec::with_capacity_in(count, Some(&workspace));
        for _ in 0..count {
            by_ordinal.push(usize::MAX);
        }
        let mut positions = crate::position_index::PositionIndex::new(account);
        let mut classes: usize = 0;
        for ordinal in 0..count {
            let hash = hashes[ordinal];
            if let Some(prior) =
                positions.find(hash, |prior| same(ordinal, prior), control, account)?
            {
                let class = if by_ordinal[prior] == usize::MAX {
                    let class = classes;
                    classes = classes.checked_add(1).expect("collision class overflow");
                    by_ordinal[prior] = class;
                    class
                } else {
                    by_ordinal[prior]
                };
                by_ordinal[ordinal] = class;
            } else {
                positions.insert_new(
                    hash,
                    ordinal,
                    |position| Ok(hashes[position]),
                    control,
                    account,
                )?;
            }
        }
        let mut stamps = AccountedVec::with_capacity_in(classes, Some(&workspace));
        for _ in 0..classes {
            stamps.push(0);
        }
        Ok(Self {
            by_ordinal,
            stamps,
            generation: 0,
        })
    }

    pub(super) fn check(
        &mut self,
        vector: &TickVector,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        if self.stamps.is_empty() {
            return Ok(());
        }
        self.generation = match self.generation.checked_add(1) {
            Some(generation) => generation,
            None => {
                self.stamps.fill(0);
                1
            }
        };
        for sample in &vector.samples {
            let class = self.by_ordinal[sample.ordinal];
            if class == usize::MAX {
                continue;
            }
            if self.stamps[class] == self.generation {
                // Match the evaluator's completed-comparison cancellation boundary.
                control.check()?;
                return Err(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset",
                )
                .into());
            }
            self.stamps[class] = self.generation;
        }
        Ok(())
    }
}

enum MapLabels {
    Forward,
    Owned {
        labels: AccountedVec<OwnedLabels>,
        collisions: CollisionState,
    },
}

struct MapState {
    fixed: bool,
    fixed_complete: bool,
    labels: Option<MapLabels>,
    scalar_values: AccountedVec<(NodeId, f64)>,
    input_names: AccountedVec<AccountedVec<u8>>,
}

impl MapState {
    fn new(fixed: bool, account: &QueryAccounting) -> Self {
        Self {
            fixed,
            fixed_complete: false,
            labels: None,
            scalar_values: AccountedVec::new(account, MemoryKind::Workspace),
            input_names: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }

    fn evaluate(
        &mut self,
        operator: &MapOperator,
        projection: LabelProjection,
        input: &mut TickVector,
        time: i64,
        effects: &mut MapEffects<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        // Admission excludes dynamic operands, so fixed maps compute once and then repeat.
        if self.fixed && self.fixed_complete {
            input.set_computed_time(time);
            return Ok(());
        }
        if let MapOperator::Sort(descending) = operator {
            let mut floats = 0;
            for index in 0..input.samples.len() {
                if matches!(
                    input.samples[index].value.as_ref(),
                    SampleValueRef::Float(_)
                ) {
                    if floats != index {
                        input.samples.swap(floats, index);
                    }
                    floats += 1;
                }
            }
            input.samples.truncate(floats);
            crate::go_sort::try_sort_by_with(
                &mut input.samples,
                |left, right| {
                    let (SampleValueRef::Float(left), SampleValueRef::Float(right)) =
                        (left.value.as_ref(), right.value.as_ref())
                    else {
                        unreachable!("sort contains only floats")
                    };
                    Ok::<_, ExecutionError>(
                        if crate::vector_sort::numeric_less(*descending, left, right) {
                            std::cmp::Ordering::Less
                        } else {
                            std::cmp::Ordering::Greater
                        },
                    )
                },
                || {
                    control.check()?;
                    account.work(1);
                    Ok::<_, ExecutionError>(())
                },
            )?;
            input.set_computed_time(time);
            self.fixed_complete = self.fixed;
            return Ok(());
        }
        debug_assert!(matches!(operator, MapOperator::Value(_)));
        let mut retained = 0;
        for index in 0..input.samples.len() {
            let sample = &mut input.samples[index];
            let ordinal = sample.ordinal;
            let point = SelectorPoint {
                time_ms: sample.source_time_ms,
                start_time_ms: sample.source_start_time_ms,
                value: SelectorValue::Borrowed(sample.value.as_ref()),
            };
            let values = &self.scalar_values;
            let names = &self.input_names;
            let mapped = effects.apply_resolving(
                point,
                time,
                ordinal,
                |_| {
                    Ok(Bytes::Borrowed(
                        names.get(ordinal).map_or(&[][..], |name| &name[..]),
                    ))
                },
                &mut |node, _| {
                    Ok(values
                        .iter()
                        .find(|(candidate, _)| *candidate == node)
                        .map(|(_, value)| *value))
                },
            )?;
            match mapped {
                Some(value) => {
                    if let SelectorValue::Owned(value) = value {
                        sample.value = TickValue::Computed(value);
                    }
                    sample.source_time_ms = time;
                    sample.source_start_time_ms = 0;
                    sample.drop_name = projection != LabelProjection::All;
                    if retained != index {
                        input.samples.swap(retained, index);
                    }
                    retained += 1;
                }
                None => {}
            }
        }
        input.samples.truncate(retained);
        input.set_computed_time(time);
        if let Some(MapLabels::Owned { collisions, .. }) = &mut self.labels {
            collisions.check(input, control)?;
        }
        self.fixed_complete = self.fixed;
        Ok(())
    }
}

struct AbsenceState {
    labels: OwnedLabels,
    output: Option<TickVector>,
    _sample: crate::statistics::OwnedSamples,
}

impl AbsenceState {
    fn new(
        argument: NodeId,
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let labels = crate::absence::labels(&compiled.expression, argument, account, control)?;
        Ok(Self {
            labels,
            output: Some(TickVector::with_capacity(0, 1, account)),
            _sample: crate::statistics::OwnedSamples::new(account, 1),
        })
    }

    fn evaluate(&mut self, input: &TickVector, time: i64) -> &mut TickVector {
        let output = self.output.as_mut().expect("absence vector");
        output.samples.clear();
        if input.samples.is_empty() {
            output
                .samples
                .push(TickSample::synthetic_float(0, 1.0, time));
        }
        output.set_computed_time(time);
        output
    }
}

struct ConversionState {
    output: Option<TickVector>,
    _sample: crate::statistics::OwnedSamples,
}

impl ConversionState {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            output: Some(TickVector::with_capacity(0, 1, account)),
            _sample: crate::statistics::OwnedSamples::new(account, 1),
        }
    }

    fn to_scalar(&mut self, input: &TickVector) -> f64 {
        if input.samples.len() != 1 {
            return f64::from_bits(0x7ff8_0000_0000_0001);
        }
        match input.samples[0].value.as_ref() {
            SampleValueRef::Float(value) => value,
            _ => f64::from_bits(0x7ff8_0000_0000_0001),
        }
    }

    fn to_vector(&mut self, value: f64, time: i64) -> &mut TickVector {
        let output = self.output.as_mut().expect("conversion vector");
        output.samples.clear();
        output
            .samples
            .push(TickSample::synthetic_float(0, value, time));
        output.set_computed_time(time);
        output
    }
}

struct HistogramSpec<'q> {
    arguments: crate::histogram_call::Arguments<'q>,
    parameters: AccountedVec<NodeId>,
    literals: AccountedVec<Option<f64>>,
}

struct HistogramState {
    plan: Option<crate::histogram_call::Plan>,
    cache: std::cell::RefCell<crate::histogram_call::Cache>,
    output: Option<TickVector>,
    positions: AccountedVec<usize>,
    parameters: AccountedVec<NodeId>,
    scalars: AccountedVec<Option<f64>>,
    empty_labels: OwnedLabels,
    fixed: bool,
    fixed_complete: bool,
}

impl HistogramState {
    fn new(
        spec: &HistogramSpec<'_>,
        members: usize,
        fixed: bool,
        account: &QueryAccounting,
    ) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut positions = AccountedVec::with_capacity_in(members, Some(&workspace));
        for _ in 0..members {
            positions.push(usize::MAX);
        }
        let mut scalars = AccountedVec::with_capacity_in(spec.literals.len(), Some(&workspace));
        scalars.extend_from_slice(&spec.literals);
        let mut parameters = AccountedVec::new(account, MemoryKind::Workspace);
        parameters.extend_from_slice(&spec.parameters);
        Self {
            plan: None,
            cache: std::cell::RefCell::new(crate::histogram_call::Cache::new(account)),
            output: Some(TickVector::with_capacity(0, 0, account)),
            positions,
            parameters,
            scalars,
            empty_labels: OwnedLabels::new(account, MemoryKind::Workspace),
            fixed,
            fixed_complete: false,
        }
    }

    fn set_scalar(&mut self, parameter: NodeId, value: f64) {
        for (index, candidate) in self.parameters().iter().enumerate() {
            if *candidate == parameter {
                self.scalars[index] = Some(value);
                return;
            }
        }
        unreachable!("histogram scalar child is not prepared")
    }

    fn parameters(&self) -> &[NodeId] {
        &self.parameters
    }

    fn evaluate(
        &mut self,
        spec: &HistogramSpec<'_>,
        node: NodeId,
        input: &TickVector,
        time: i64,
        compiled: &CompiledQuery,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        if self.fixed && self.fixed_complete {
            self.output
                .as_mut()
                .expect("histogram vector")
                .set_computed_time(time);
            return Ok(());
        }
        let control = run.control;
        let account = run.account;
        self.positions.fill(usize::MAX);
        for (position, sample) in input.samples.iter().enumerate() {
            self.positions[sample.ordinal] = position;
        }
        let output = self.output.as_mut().expect("histogram vector");
        output.samples.clear();
        let options = crate::evaluator::EvaluationOptions {
            time_ms: time,
            start_ms: scope_start(run),
            end_ms: scope_end(run),
            step_ms: run.plan.schedule.step_ms,
            lookback_ms: compiled.options.lookback_ms,
            start_timestamps: compiled.options.start_timestamps,
            delayed_name_removal: compiled.options.delayed_name_removal,
        };
        let plan = self.plan.as_ref().expect("initialized histogram plan");
        let mut step = crate::histogram_call::Step::new_current(plan, spec.arguments, account);
        loop {
            let preparation = crate::histogram_call::Preparation {
                node,
                cache: &self.cache,
            };
            match step.advance(
                node,
                options,
                Some(preparation),
                &compiled.expression.source,
                control,
                account,
            )? {
                crate::histogram_call::Action::Child { argument, ordinal } => {
                    if let Some(scalar) = spec.arguments.scalar_index(argument) {
                        let value = self.scalars[scalar].expect("evaluated histogram scalar");
                        step.receive(
                            crate::evaluator::EvaluatedSample {
                                ordinal: 0,
                                labels: crate::sample_labels::SampleLabels::Borrowed(
                                    &self.empty_labels,
                                ),
                                value: OwnedValue::Float(value),
                                float_samples: Some(crate::statistics::OwnedSamples::new(
                                    account, 1,
                                )),
                                source_time_ms: time,
                                source_start_time_ms: 0,
                                drop_name: false,
                            },
                            control,
                            account,
                        )?;
                        continue;
                    }
                    let feed = |position: usize,
                                step: &mut crate::histogram_call::Step<'_>|
                     -> Result<(), ExecutionError> {
                        let sample = &input.samples[position];
                        let labels = plan.labels_for_ordinal(sample.ordinal, control, account)?;
                        let value = OwnedValue::from_sample_checked(
                            sample.value.as_ref(),
                            control,
                            account,
                            MemoryKind::Workspace,
                        )?;
                        step.receive(
                            crate::evaluator::EvaluatedSample {
                                ordinal: sample.ordinal,
                                labels: crate::sample_labels::SampleLabels::Borrowed(labels),
                                float_samples: crate::statistics::hold_float(
                                    account,
                                    value.as_ref(),
                                ),
                                value,
                                source_time_ms: sample.source_time_ms,
                                source_start_time_ms: sample.source_start_time_ms,
                                drop_name: sample.drop_name,
                            },
                            control,
                            account,
                        )?;
                        Ok(())
                    };
                    if let Some(ordinal) = ordinal {
                        let position = self.positions[*ordinal];
                        if position != usize::MAX {
                            feed(position, &mut step)?;
                        }
                    } else {
                        for position in 0..input.samples.len() {
                            feed(position, &mut step)?;
                        }
                    }
                }
                crate::histogram_call::Action::Sample(sample) => {
                    output.samples.push(TickSample::computed(sample));
                }
                crate::histogram_call::Action::Done(notes) => {
                    if let Some(notes) = notes {
                        run.notes.merge(
                            notes,
                            &compiled.expression.source,
                            Some(control),
                            account,
                        )?;
                    }
                    break;
                }
            }
        }
        output.set_computed_time(time);
        self.fixed_complete = self.fixed;
        Ok(())
    }

    fn publish<S: OutputSink>(
        &self,
        vector: &TickVector,
        sink: &mut S,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let cache = self.cache.borrow();
        for sample in &vector.samples {
            let labels = cache
                .binding_labels(sample.ordinal)
                .expect("emitted histogram binding")
                .views_checked(account, control)?;
            scheduled_output::emit_point(
                sink,
                sample.ordinal,
                &labels,
                SampleRef {
                    time_ms: vector.time_ms,
                    start_time_ms: 0,
                    value: sample.value.as_ref(),
                },
                control,
                account,
            )?;
            account.output(1);
        }
        Ok(())
    }
}

fn scope_start(run: &FoldRun<'_>) -> i64 {
    run.scope.prepared.evaluator_header().start_ms
}

fn scope_end(run: &FoldRun<'_>) -> i64 {
    run.scope.prepared.evaluator_header().end_ms
}

impl<'q> Graph<'q> {
    pub(super) fn raw(
        plan: Plan,
        maps: AccountedVec<(NodeId, MapOperator)>,
        map_grid: Grid,
        delayed: bool,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let fixed = plan.fixed.is_some();
        let absence = match plan.root {
            SeriesRoot::Absent(argument) => Some(argument),
            _ => None,
        };
        let aggregate = plan.aggregate;
        let mut nodes = AccountedVec::new(account, MemoryKind::Workspace);
        nodes.push(Node {
            ast: plan.selector,
            input: None,
            parameters: AccountedVec::new(account, MemoryKind::Workspace),
            operation: Operation::Selector(plan),
            projection: LabelProjection::All,
            fixed,
            label_operation: None,
            histogram: None,
        });
        let mut parent = 0;
        if let Some(aggregate) = aggregate {
            nodes.push(Node {
                ast: aggregate,
                input: Some(0),
                parameters: AccountedVec::new(account, MemoryKind::Workspace),
                operation: Operation::Aggregate,
                projection: LabelProjection::All,
                fixed,
                label_operation: None,
                histogram: None,
            });
            parent = 1;
        }
        for (ast, map) in maps.into_iter().rev() {
            let histogram = match &map {
                MapOperator::HistogramCall(function) => {
                    let arguments = crate::histogram_call::Arguments::new(
                        *function,
                        ast,
                        &query.expression,
                        prepared,
                        control,
                        account,
                    )?;
                    arguments.validate(control, account)?;
                    let parameters = arguments.scalar_nodes(
                        ast,
                        &query.expression,
                        prepared,
                        control,
                        account,
                    )?;
                    let mut literals = AccountedVec::new(account, MemoryKind::Workspace);
                    for parameter in &parameters {
                        literals.push(streaming_scalar::parameter(
                            query, prepared, *parameter, control, account,
                        )?);
                    }
                    Some(HistogramSpec {
                        arguments,
                        parameters,
                        literals,
                    })
                }
                _ => None,
            };
            let parameters: &[maps::ScalarParameter] = match &map {
                MapOperator::Value(Map::Scalar { parameter, .. }) => {
                    std::slice::from_ref(parameter)
                }
                MapOperator::Value(
                    Map::Histogram { parameters, .. } | Map::FunctionParameters { parameters, .. },
                ) => parameters,
                _ => &[],
            };
            let mut parameter_nodes = AccountedVec::new(account, MemoryKind::Workspace);
            for parameter in parameters {
                let maps::ScalarParameter::Tick(parameter) = *parameter else {
                    continue;
                };
                let Some(operand) =
                    streaming_scalar::operand(query, prepared, parameter, control, account)?
                else {
                    return Err(EvaluationError::Unsupported(
                        "streaming evaluator does not cover this expression",
                    )
                    .into());
                };
                nodes.push(Node {
                    ast: parameter,
                    input: None,
                    parameters: AccountedVec::new(account, MemoryKind::Workspace),
                    operation: Operation::Scalar(operand),
                    projection: LabelProjection::All,
                    fixed: false,
                    label_operation: None,
                    histogram: None,
                });
                parameter_nodes.push(nodes.len() - 1);
            }
            if let Some(spec) = &histogram {
                for (parameter, literal) in spec.parameters.iter().zip(&spec.literals) {
                    if literal.is_some() {
                        continue;
                    }
                    let Some(operand) =
                        streaming_scalar::operand(query, prepared, *parameter, control, account)?
                    else {
                        return Err(EvaluationError::Unsupported(
                            "streaming evaluator does not cover this expression",
                        )
                        .into());
                    };
                    nodes.push(Node {
                        ast: *parameter,
                        input: None,
                        parameters: AccountedVec::new(account, MemoryKind::Workspace),
                        operation: Operation::Scalar(operand),
                        projection: LabelProjection::All,
                        fixed: false,
                        label_operation: None,
                        histogram: None,
                    });
                    parameter_nodes.push(nodes.len() - 1);
                }
            }
            let projection = match &map {
                MapOperator::Value(map) => map.projects(nodes[parent].projection),
                MapOperator::Sort(_) => nodes[parent].projection,
                MapOperator::ToScalar | MapOperator::ToVector | MapOperator::HistogramCall(_) => {
                    LabelProjection::All
                }
            };
            let label_operation = match &map {
                MapOperator::Value(Map::Labels(node)) => {
                    Some(crate::label_functions::LabelOperation::prepare(
                        &query.expression,
                        *node,
                        prepared,
                        account,
                        control,
                    )?)
                }
                _ => None,
            };
            let operation = match map {
                value @ (MapOperator::Value(_)
                | MapOperator::Sort(_)
                | MapOperator::HistogramCall(_)) => Operation::Map(value),
                MapOperator::ToScalar => Operation::ToScalar,
                MapOperator::ToVector => Operation::ToVector,
            };
            nodes.push(Node {
                ast,
                input: Some(parent),
                parameters: parameter_nodes,
                operation,
                projection,
                fixed: prepared.flags().invariants[ast.0],
                label_operation,
                histogram,
            });
            parent += 1;
        }
        if absence.is_some() {
            nodes.push(Node {
                ast: root_ast,
                input: Some(parent),
                parameters: AccountedVec::new(account, MemoryKind::Workspace),
                operation: Operation::Absence,
                projection: LabelProjection::All,
                fixed: prepared.flags().invariants[root_ast.0],
                label_operation: None,
                histogram: None,
            });
            parent += 1;
        }
        if nodes.iter().any(|node| {
            matches!(
                node.operation,
                Operation::Map(MapOperator::HistogramCall(_))
            )
        }) && !matches!(
            nodes[parent].operation,
            Operation::Map(MapOperator::HistogramCall(_))
        ) {
            return Err(EvaluationError::Unsupported(
                "streaming histogram outputs need dynamic parent identities",
            )
            .into());
        }
        if delayed && nodes[parent].projection == LabelProjection::DropName {
            nodes[parent].projection = LabelProjection::DropReserved;
        }
        Ok(Self {
            nodes,
            root: parent,
            map_grid,
            fixed,
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn evaluate<'s, Q>(
        nodes: &[Node<'_>],
        states: &'s mut [RuntimeState<'_, '_, '_, Q>],
        membership: &[group::Membership<'_>],
        effects: &mut [Option<MapEffects<'_>>],
        index: usize,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<Produced<'s>, ExecutionError>
    where
        Q: QueryProvider,
    {
        let (inputs, current) = states.split_at_mut(index);
        let current = &mut current[0];
        if matches!(current, RuntimeState::Map(_) | RuntimeState::Histogram(_)) {
            if let RuntimeState::Map(state) = current {
                state.scalar_values.clear();
            }
            for parameter in &nodes[index].parameters {
                let produced = Self::evaluate(
                    nodes, inputs, membership, effects, *parameter, time, run, row,
                )?;
                let Produced::Scalar(value) = produced else {
                    unreachable!("map parameter produces a scalar")
                };
                match current {
                    RuntimeState::Map(state) => {
                        state.scalar_values.push((nodes[*parameter].ast, value));
                    }
                    RuntimeState::Histogram(state) => {
                        state.set_scalar(nodes[*parameter].ast, value);
                    }
                    _ => unreachable!(),
                }
            }
        }
        let input = nodes[index]
            .input
            .map(|input| Self::evaluate(nodes, inputs, membership, effects, input, time, run, row));
        let input = input.transpose()?;
        match (&nodes[index].operation, current) {
            (Operation::Selector(plan), RuntimeState::Selector(state)) => state
                .evaluate(plan, membership, time, run, row)
                .map(|output| Produced::Vector(index, output)),
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => {
                let Produced::Vector(_, input) = input.expect("aggregate input") else {
                    unreachable!("aggregate requires vector input")
                };
                state
                    .evaluate(input, time, run, row)
                    .map(|output| Produced::Vector(index, output))
            }
            (Operation::Map(MapOperator::HistogramCall(_)), RuntimeState::Histogram(state)) => {
                let Produced::Vector(_, input) = input.expect("histogram input") else {
                    unreachable!("histogram requires vector input")
                };
                state.evaluate(
                    nodes[index]
                        .histogram
                        .as_ref()
                        .expect("histogram specification"),
                    nodes[index].ast,
                    input,
                    time,
                    run.compiled,
                    run,
                )?;
                Ok(Produced::Vector(
                    index,
                    state.output.as_mut().expect("histogram output"),
                ))
            }
            (Operation::Map(operator), RuntimeState::Map(state)) => {
                let Produced::Vector(owner, input) = input.expect("map input") else {
                    unreachable!("map requires vector input")
                };
                state.evaluate(
                    operator,
                    nodes[index].projection,
                    input,
                    time,
                    effects[index].as_mut().expect("prepared map effects"),
                    run.control,
                    run.account,
                )?;
                Ok(Produced::Vector(owner, input))
            }
            (Operation::Absence, RuntimeState::Absence(state)) => {
                let Produced::Vector(_, input) = input.expect("absence input") else {
                    unreachable!("absence requires vector input")
                };
                Ok(Produced::Vector(index, state.evaluate(input, time)))
            }
            (Operation::ToScalar, RuntimeState::Conversion(state)) => {
                let Produced::Vector(_, input) = input.expect("scalar conversion input") else {
                    unreachable!("scalar conversion requires vector input")
                };
                Ok(Produced::Scalar(state.to_scalar(input)))
            }
            (Operation::ToVector, RuntimeState::Conversion(state)) => {
                let Produced::Scalar(value) = input.expect("vector conversion input") else {
                    unreachable!("vector conversion requires scalar input")
                };
                Ok(Produced::Vector(index, state.to_vector(value, time)))
            }
            (Operation::Scalar(_), RuntimeState::Scalar(state)) => Ok(Produced::Scalar(
                state.evaluate(time, run.control, run.account)?,
            )),
            _ => unreachable!("graph operation and runtime node differ"),
        }
    }

    fn cardinality<Q>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        index: usize,
    ) -> usize
    where
        Q: QueryProvider,
    {
        match &states[index] {
            RuntimeState::Selector(state) => state.len(),
            RuntimeState::Aggregate(state) => state.len(),
            RuntimeState::Absence(_) => 1,
            RuntimeState::Scalar(_) => unreachable!("scalar has no vector cardinality"),
            RuntimeState::Conversion(_) => 1,
            RuntimeState::Histogram(state) => state.cache.borrow().binding_count(),
            RuntimeState::Map(state) => {
                match state.labels.as_ref().expect("initialized map labels") {
                    MapLabels::Forward => {
                        Self::cardinality(nodes, states, nodes[index].input.expect("map input"))
                    }
                    MapLabels::Owned { labels, .. } => labels.len(),
                }
            }
        }
    }

    fn labels<'a, Q>(
        nodes: &[Node<'_>],
        states: &'a [RuntimeState<'_, '_, '_, Q>],
        roster: &'a [crate::query_catalog::OwnedSeries<'_, Q>],
        index: usize,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError>
    where
        Q: QueryProvider,
    {
        match (&nodes[index].operation, &states[index]) {
            (Operation::Selector(plan), RuntimeState::Selector(_)) => {
                projected_labels(&roster[ordinal].value, plan.projection, control, account)
                    .map(|(_, labels)| labels)
                    .map_err(Into::into)
            }
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => state.descriptors[ordinal]
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::Map(MapOperator::HistogramCall(_)), RuntimeState::Histogram(_)) => {
                unreachable!("histogram parents are not admitted")
            }
            (Operation::Map(_), RuntimeState::Map(state)) => {
                match state.labels.as_ref().expect("initialized map labels") {
                    MapLabels::Forward => Self::labels(
                        nodes,
                        states,
                        roster,
                        nodes[index].input.expect("map input"),
                        ordinal,
                        control,
                        account,
                    ),
                    MapLabels::Owned { labels, .. } => labels[ordinal]
                        .views_checked(account, control)
                        .map_err(Into::into),
                }
            }
            (Operation::Absence, RuntimeState::Absence(state)) => state
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::ToVector, RuntimeState::Conversion(_)) => {
                Ok(AccountedVec::new(account, MemoryKind::Workspace))
            }
            (Operation::ToScalar, RuntimeState::Conversion(_)) => {
                unreachable!("scalar output has no vector labels")
            }
            (Operation::Scalar(_), RuntimeState::Scalar(_)) => {
                unreachable!("scalar has no vector labels")
            }
            _ => unreachable!("graph operation and runtime node differ"),
        }
    }

    fn initialize_labels<Q>(
        &self,
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        roster: &[crate::query_catalog::OwnedSeries<'_, Q>],
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError>
    where
        Q: QueryProvider,
    {
        for index in 0..self.nodes.len() {
            if !matches!(self.nodes[index].operation, Operation::Map(_)) {
                continue;
            }
            let input = self.nodes[index].input.expect("map input");
            let (inputs, current) = states.split_at_mut(index);
            if let RuntimeState::Histogram(state) = &mut current[0] {
                let count = Self::cardinality(&self.nodes, inputs, input);
                let workspace = AllocationContext::new(account, MemoryKind::Workspace);
                let mut rows = AccountedVec::with_capacity_in(count, Some(&workspace));
                for ordinal in 0..count {
                    let labels = Self::labels(
                        &self.nodes,
                        inputs,
                        roster,
                        input,
                        ordinal,
                        control,
                        account,
                    )?;
                    let owned = OwnedLabels::copy_from_checked(
                        &labels,
                        account,
                        MemoryKind::Workspace,
                        control,
                    )?;
                    let hash = crate::label_hash::full(&owned, control, account)?;
                    rows.push(crate::evaluator_roster::Descriptor {
                        labels: owned,
                        ordinal,
                        hash,
                        drop_name: false,
                        first_order: ordinal,
                        sources: 0..0,
                        kinds: 3,
                        heads: Default::default(),
                    });
                }
                state.plan = Some(crate::histogram_call::Plan::new(rows, control, account)?);
                continue;
            }
            let RuntimeState::Map(state) = &mut current[0] else {
                unreachable!("map runtime")
            };
            let label_operation = self.nodes[index].label_operation.as_deref();
            if matches!(
                self.nodes[index].operation,
                Operation::Map(MapOperator::Value(Map::Histogram { .. }))
            ) && compiled.options.delayed_name_removal
            {
                let count = Self::cardinality(&self.nodes, inputs, input);
                for ordinal in 0..count {
                    let labels = Self::labels(
                        &self.nodes,
                        inputs,
                        roster,
                        input,
                        ordinal,
                        control,
                        account,
                    )?;
                    let mut name = AccountedVec::new(account, MemoryKind::Workspace);
                    if let Some(label) = labels.iter().find(|label| label.name == b"__name__") {
                        crate::result::append_bytes_checked(
                            &mut name,
                            label.value,
                            account,
                            control,
                        )?;
                    }
                    state.input_names.push(name);
                }
            }
            if label_operation.is_none()
                && self.nodes[index].projection == self.nodes[input].projection
            {
                state.labels = Some(MapLabels::Forward);
                continue;
            }
            let count = Self::cardinality(&self.nodes, inputs, input);
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut labels = AccountedVec::<OwnedLabels>::with_capacity_in(count, Some(&workspace));
            for ordinal in 0..count {
                let child = Self::labels(
                    &self.nodes,
                    inputs,
                    roster,
                    input,
                    ordinal,
                    control,
                    account,
                )?;
                let mut output = OwnedLabels::copy_from_checked(
                    &child,
                    account,
                    MemoryKind::Workspace,
                    control,
                )?;
                if let Some(operation) = &label_operation {
                    let rewrote_name = operation.apply(&mut output, account, control)?;
                    match self.nodes[index].projection {
                        LabelProjection::DropReserved if rewrote_name => {
                            output.retain_labels_checked(account, control, |label| {
                                Ok::<_, Interrupted>(
                                    &*label.name == b"__name__"
                                        || !crate::evaluator::metadata(&label.name),
                                )
                            })?;
                        }
                        LabelProjection::DropReserved => {
                            crate::evaluator::drop_reserved(&mut output, false, account, control)?;
                        }
                        LabelProjection::DropName if !rewrote_name => {
                            crate::evaluator::drop_reserved(&mut output, true, account, control)?;
                        }
                        _ => {}
                    }
                } else {
                    crate::evaluator::drop_reserved(
                        &mut output,
                        self.nodes[index].projection == LabelProjection::DropName,
                        account,
                        control,
                    )?;
                }
                labels.push(output);
            }
            let collisions = CollisionState::new(
                labels.len(),
                |ordinal| {
                    crate::label_hash::full(&labels[ordinal], control, account).map_err(Into::into)
                },
                |left, right| Ok(labels[left].same(&labels[right])),
                control,
                account,
            )?;
            state.labels = Some(MapLabels::Owned { labels, collisions });
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &mut self,
        compiled: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let Operation::Selector(plan) = &self.nodes[0].operation else {
            unreachable!("graph selector leaf")
        };
        scope
            .prepared
            .activate(scope.prepared.evaluator_header(), control, account)?;
        let mut notes = catalog
            .expand(plan.selector, control, account)
            .map_err(|failure| {
                *annotations = failure.annotations.finish();
                failure.error
            })?;
        let result = (|| {
            let progress = PrimaryProgress::new(account, 0, !self.fixed);
            let mut run = FoldRun {
                plan,
                compiled,
                scope,
                progress: &progress,
                notes: &mut notes,
                map_effects: MapEffects::new_request(
                    &[],
                    compiled,
                    scope.prepared,
                    plan.map_grid,
                    control,
                    account,
                )?,
                control,
                account,
                work: WindowWork::default(),
            };
            catalog.with_roster(plan.selector, |roster| -> Result<(), ExecutionError> {
                let produces_on_empty = self
                    .nodes
                    .iter()
                    .any(|node| matches!(node.operation, Operation::Absence | Operation::ToScalar));
                if roster.is_empty() && !produces_on_empty {
                    return Ok(());
                }
                let (mut descriptors, members, membership) = if let Some(aggregate) = plan.aggregate
                {
                    plan.prepare_group_members::<group::RawSelector, Q>(
                        aggregate,
                        roster,
                        &mut run,
                        (),
                    )?
                } else {
                    let (members, membership) =
                        plan.prepare_selector_members::<Q>(roster, &mut run)?;
                    (
                        AccountedVec::new(account, MemoryKind::Workspace),
                        members,
                        membership,
                    )
                };
                // Final aggregate identities discard empty values once, before any cursor opens.
                for descriptor in &mut *descriptors {
                    descriptor.labels.reset_checked(account, control)?;
                }
                let mut members = Some(members);
                let mut states = AccountedVec::<RuntimeState<'_, '_, '_, Q>>::new(
                    account,
                    MemoryKind::Workspace,
                );
                for node in &self.nodes {
                    let state = match &node.operation {
                        Operation::Selector(_) => {
                            RuntimeState::Selector(group::SelectorState::new(
                                roster,
                                &mut run,
                                members.take().expect("one selector runtime"),
                            )?)
                        }
                        Operation::Aggregate => {
                            RuntimeState::Aggregate(group::AggregateState::new(
                                node.ast,
                                node.fixed,
                                &descriptors,
                                &membership,
                                &mut run,
                            )?)
                        }
                        Operation::Map(MapOperator::HistogramCall(_)) => {
                            let members = Self::cardinality(
                                &self.nodes,
                                &states,
                                node.input.expect("histogram input"),
                            );
                            RuntimeState::Histogram(HistogramState::new(
                                node.histogram.as_ref().expect("histogram specification"),
                                members,
                                node.fixed,
                                account,
                            ))
                        }
                        Operation::Map(_) => RuntimeState::Map(MapState::new(node.fixed, account)),
                        Operation::Absence => RuntimeState::Absence(AbsenceState::new(
                            plan.root.absence().expect("absence argument"),
                            compiled,
                            control,
                            account,
                        )?),
                        Operation::Scalar(plan) => RuntimeState::Scalar(plan.clone()),
                        Operation::ToScalar | Operation::ToVector => {
                            RuntimeState::Conversion(ConversionState::new(account))
                        }
                    };
                    states.push(state);
                }
                let mut effects = AccountedVec::new(account, MemoryKind::Workspace);
                for node in &self.nodes {
                    let effect = match &node.operation {
                        Operation::Map(MapOperator::Value(map)) => {
                            Some(MapEffects::new_graph_request(
                                std::slice::from_ref(map),
                                compiled,
                                self.map_grid,
                                control,
                                account,
                            ))
                        }
                        Operation::Map(_) => Some(MapEffects::new_request(
                            &[],
                            compiled,
                            scope.prepared,
                            self.map_grid,
                            control,
                            account,
                        )?),
                        _ => None,
                    };
                    effects.push(effect);
                }
                self.initialize_labels(&mut states, roster, compiled, control, account)?;
                for node in &self.nodes {
                    if let Operation::Map(MapOperator::Value(map)) = &node.operation {
                        maps::check_histogram_roster(
                            std::slice::from_ref(map),
                            catalog,
                            plan.selector,
                            control,
                            account,
                        )?;
                    }
                }
                for state in &mut *states {
                    if let RuntimeState::Selector(state) = state {
                        state.open_readers(
                            plan,
                            roster,
                            scope.data_bounds,
                            account,
                            &membership,
                            &mut run,
                        )?;
                    }
                }
                let mut tick = Some(plan.first);
                while let Some(time) = tick {
                    let mut row = Row::new(control, account);
                    row.begin()?;
                    let tick_result = (|| {
                        let produced = Self::evaluate(
                            &self.nodes,
                            &mut states,
                            &membership,
                            &mut effects,
                            self.root,
                            time,
                            &mut run,
                            &mut row,
                        )?;
                        if self.nodes[self.root].fixed {
                            let index = (time - plan.first) / plan.schedule.step_ms;
                            scope.prepared.statistics_index(
                                self.nodes[self.root].ast,
                                index,
                                control,
                                account,
                            )?;
                        }
                        let owner = match produced {
                            Produced::Scalar(value) => {
                                if scope.prepared.evaluator_header().value_type == ValueType::Scalar
                                {
                                    sink.chunk_checked(
                                        OutputChunk::Scalar {
                                            time_ms: time,
                                            value,
                                        },
                                        control,
                                        account,
                                    )
                                    .map_err(|error| ExecutionError::output(error, account))?;
                                } else {
                                    scheduled_output::emit_point(
                                        sink,
                                        0,
                                        &[],
                                        SampleRef {
                                            time_ms: time,
                                            start_time_ms: 0,
                                            value: SampleValueRef::Float(value),
                                        },
                                        control,
                                        account,
                                    )?;
                                }
                                account.output(1);
                                return Ok::<_, ExecutionError>(());
                            }
                            Produced::Vector(owner, _) => owner,
                        };
                        if matches!(
                            self.nodes[self.root].operation,
                            Operation::Map(MapOperator::HistogramCall(_))
                        ) {
                            let vector = states[owner].take_output();
                            let publish = (|| {
                                let RuntimeState::Histogram(state) = &states[owner] else {
                                    unreachable!("histogram root")
                                };
                                state.publish(&vector, sink, control, account)
                            })();
                            states[owner].restore_output(vector);
                            return publish;
                        }
                        let mut vector = states[owner].take_output();
                        let publish = (|| {
                            for sample in &mut vector.samples {
                                let labels = Self::labels(
                                    &self.nodes,
                                    &states,
                                    roster,
                                    self.root,
                                    sample.ordinal,
                                    control,
                                    account,
                                )?;
                                scheduled_output::emit_point(
                                    sink,
                                    sample.ordinal,
                                    &labels,
                                    SampleRef {
                                        time_ms: vector.time_ms,
                                        start_time_ms: 0,
                                        value: sample.value.as_ref(),
                                    },
                                    control,
                                    account,
                                )?;
                                account.output(1);
                            }
                            Ok::<(), ExecutionError>(())
                        })();
                        states[owner].restore_output(vector);
                        publish
                    })();
                    for state in &mut *states {
                        state.sync_resources();
                    }
                    row.end();
                    tick_result?;
                    tick = time
                        .checked_add(plan.schedule.step_ms)
                        .filter(|next| *next <= plan.last);
                }
                for effect in effects {
                    if let Some(effect) = effect {
                        effect.finish(run.notes)?;
                    }
                }
                for node in &self.nodes {
                    if matches!(node.operation, Operation::Map(MapOperator::Sort(_)))
                        && scope.prepared.evaluator_header().start_ms
                            != scope.prepared.evaluator_header().end_ms
                    {
                        run.notes.add(
                            AnnotationKind::SortInRangeQuery,
                            b"",
                            compiled.expression.arena[node.ast].span,
                            &compiled.expression.source,
                            control,
                            account,
                        )?;
                    }
                }
                Ok(())
            })?;
            if self.fixed {
                account.queryable_samples(crate::statistics::repeated_units(
                    progress.units(),
                    plan.fixed.expect("fixed graph").copies,
                    account,
                ));
            }
            catalog.query().forward_range_work(
                run.work.folds,
                run.work.max_windows,
                run.work.max_resets,
            );
            run.map_effects.finish(run.notes)
        })();
        // Raw aggregation has no rewritten-label path; the outer wrapper clears provider-read notes.
        *annotations = notes.finish();
        result
    }
}
