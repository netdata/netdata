// SPDX-License-Identifier: GPL-3.0-or-later
//! Private embedding hooks compiled only for the Netdata qualification binary.
use super::{
    CoreEngine, Engine, ForeignAllocation, Strong, borrow, checked, contain, export, types,
};
use crate::base::accounting::footprint::{Footprint, SeriesTrace};
use std::sync::Arc;

export! {
    fn netdata_promql_qualification_request(engine: *const types::Engine, transaction: *const [u8; 16], series_trace: Option<SeriesTrace>, out: *mut *mut types::Engine) {
        let out = checked::object(out)?;
        unsafe { out.write(std::ptr::null_mut()) };
        let engine = unsafe { borrow::<Engine, _>(engine) }?;
        let id = unsafe { checked::read(transaction) }?;
        let accounting = engine.core.accounting.observed(Arc::new(Footprint::new(id, series_trace)));
        let view = Strong::new_in(Engine { core: CoreEngine { accounting }, options: engine.options }, None);
        unsafe { out.write(view.into_raw().cast()) };
        Ok(types::OK)
    }
    fn netdata_promql_qualification_phase(engine: *const types::Engine, phase: u32) {
        let engine = unsafe { borrow::<Engine, _>(engine) }?;
        if let Some(observer) = &engine.core.accounting.1 {
            observer.phase(phase);
        }
        Ok(types::OK)
    }
    fn netdata_promql_qualification_page(owner: *const types::AllocationHandle, key: usize, bytes: u64, acquire: u32) {
        let allocation = unsafe { borrow::<ForeignAllocation, _>(owner) }?;
        allocation.lock().unwrap_or_else(|e| e.into_inner()).qualification_page(key, bytes, acquire != 0);
        Ok(types::OK)
    }
}
