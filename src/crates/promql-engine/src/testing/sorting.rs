// SPDX-License-Identifier: GPL-3.0-or-later
//! The sorting entry points of the kernel helper program.
use std::cmp::Ordering;

use go_std::sort::{Operation, Program, physical_index};

/// Sorts float bounds and reports the comparisons, for the group `go_sort`.
pub fn sort_fixture(bounds: Vec<u64>) -> serde_json::Value {
    use std::cell::Cell;

    let mut items: Vec<_> = bounds.into_iter().zip(0usize..).collect();
    let (comparisons, trace) = (Cell::new(0u64), Cell::new(14695981039346656037u64));
    super::helper_api::sort_by(&mut items, |a, b| {
        comparisons.set(comparisons.get() + 1);
        let mut hash = trace.get();
        for ordinal in [a.1, b.1] {
            for byte in (ordinal as u64).to_le_bytes() {
                hash = (hash ^ u64::from(byte)).wrapping_mul(1099511628211);
            }
        }
        trace.set(hash);
        let (a, b) = (f64::from_bits(a.0), f64::from_bits(b.0));
        if a < b {
            Ordering::Less
        } else if a > b {
            Ordering::Greater
        } else {
            Ordering::Equal
        }
    });
    serde_json::json!({"items": items.into_iter().map(|(bits, ordinal)|
        serde_json::json!({"bound": format!("{bits:016x}"), "ordinal": ordinal}))
        .collect::<Vec<_>>(), "comparisons": comparisons.get(),
        "trace": format!("{:016x}", trace.get())})
}

/// Runs one heap or sort phase and reports its comparisons and swaps, for the group `selection_order`.
pub fn selection_order_fixture(
    request: &serde_json::Value,
) -> Result<serde_json::Value, &'static str> {
    struct Trace {
        comparisons: u64,
        swaps: u64,
        hash: u64,
    }

    impl Trace {
        fn record(&mut self, kind: u8, left: usize, right: usize) {
            self.hash = (self.hash ^ u64::from(kind)).wrapping_mul(1099511628211);
            for ordinal in [left, right] {
                for byte in (ordinal as u64).to_le_bytes() {
                    self.hash = (self.hash ^ u64::from(byte)).wrapping_mul(1099511628211);
                }
            }
        }

        fn drive(
            &mut self,
            mut program: Program,
            data: &mut [(u64, usize)],
            bottom: bool,
            reverse: bool,
        ) -> Option<Vec<u64>> {
            let mut reply = None;
            loop {
                match program.next(reply.take()) {
                    Operation::Step => (),
                    Operation::Less(a, b) => {
                        let (mut a, mut b) =
                            (physical_index(a, data.len()), physical_index(b, data.len()));
                        if reverse {
                            std::mem::swap(&mut a, &mut b);
                        }
                        self.comparisons += 1;
                        self.record(1, data[a].1, data[b].1);
                        let (a, b) = (f64::from_bits(data[a].0), f64::from_bits(data[b].0));
                        reply = Some(a.is_nan() || if bottom { a > b } else { a < b });
                    }
                    Operation::Swap(a, b) => {
                        let (a, b) = (physical_index(a, data.len()), physical_index(b, data.len()));
                        self.swaps += 1;
                        self.record(2, data[a].1, data[b].1);
                        data.swap(a, b);
                    }
                    Operation::Done => return program.result(),
                }
            }
        }
    }

    fn bits(value: &serde_json::Value) -> Result<u64, &'static str> {
        let text = value
            .as_str()
            .ok_or("ordering value must be a hexadecimal string")?;
        if text.len() != 16 {
            return Err("ordering value needs 16 hexadecimal digits");
        }
        u64::from_str_radix(text, 16).map_err(|_| "invalid ordering value")
    }

    let mut data = request["values"]
        .as_array()
        .ok_or("missing ordering values")?
        .iter()
        .enumerate()
        .map(|(ordinal, value)| Ok((bits(value)?, ordinal)))
        .collect::<Result<Vec<_>, &'static str>>()?;
    let length = data.len();
    let bottom = request["bottom"]
        .as_bool()
        .ok_or("missing ordering direction")?;
    let reverse = request["reverse"]
        .as_bool()
        .ok_or("missing ordering reversal")?;
    let action = request["action"]
        .as_str()
        .ok_or("missing ordering action")?;
    let mut trace = Trace {
        comparisons: 0,
        swaps: 0,
        hash: 14695981039346656037,
    };
    let result = match action {
        "push" | "fix" => {
            let input = std::mem::take(&mut data);
            for item in input {
                data.push(item);
                trace.drive(
                    Program::heap_push(data.len() as u64),
                    &mut data,
                    bottom,
                    false,
                );
            }
            if action == "fix" {
                let index = request["index"]
                    .as_u64()
                    .and_then(|index| usize::try_from(index).ok())
                    .filter(|index| *index < length)
                    .ok_or("invalid heap Fix index")?;
                data[index].0 = bits(&request["replacement"])?;
                trace.drive(
                    Program::heap_fix(index as u64, length as u64),
                    &mut data,
                    bottom,
                    false,
                );
            }
            None
        }
        "sort" => trace.drive(Program::sort(length as u64), &mut data, bottom, reverse),
        "insertion" | "partial" | "heap" | "pivot" | "reverse" | "patterns" | "partition"
        | "equal" => {
            if length == 0 {
                return Err("private ordering controls need a nonempty array");
            }
            let pivot = if matches!(action, "partition" | "equal") {
                request["pivot"]
                    .as_u64()
                    .and_then(|value| usize::try_from(value).ok())
                    .filter(|value| *value < length)
                    .ok_or("invalid partition pivot")?
            } else {
                0
            };
            trace.drive(
                Program::phase(action, length as u64, pivot as u64),
                &mut data,
                bottom,
                reverse,
            )
        }
        _ => return Err("unknown ordering action"),
    };
    Ok(
        serde_json::json!({"items": data.into_iter().map(|(bits, ordinal)|
        serde_json::json!({"bits": format!("{bits:016x}"), "ordinal": ordinal})).collect::<Vec<_>>(),
        "comparisons": trace.comparisons, "swaps": trace.swaps,
        "trace": format!("{:016x}", trace.hash), "result": result}),
    )
}
