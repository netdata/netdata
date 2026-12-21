// SPDX-License-Identifier: GPL-3.0-or-later
//! The reserved temporary storage callbacks: registration only. This engine version never calls them.
use super::*;

struct Probe {
    fixture: Fixture,
}
impl Probe {
    fn new() -> Self {
        Self {
            fixture: Fixture::new(7),
        }
    }
    fn table(&mut self) -> types::Provider {
        let mut table = self.fixture.table();
        table.temporary_create = Some(create);
        table.temporary_read = Some(read);
        table.temporary_write = Some(write);
        table.temporary_resources = Some(resources);
        table.temporary_close = Some(close);
        table
    }
}
unsafe extern "C" fn create(
    _: *mut c_void,
    _: *mut c_void,
    _: u64,
    _: *const types::CallbackControl,
    _: *mut *mut c_void,
    _: *mut types::Bytes,
) -> u32 {
    unreachable!("reserved temporary storage callback")
}
unsafe extern "C" fn read(
    _: *mut c_void,
    _: *mut c_void,
    _: u64,
    _: *mut u64,
    _: u64,
    _: *const types::CallbackControl,
    _: *mut u64,
    _: *mut types::Bytes,
) -> u32 {
    unreachable!("reserved temporary storage callback")
}
unsafe extern "C" fn write(
    _: *mut c_void,
    _: *mut c_void,
    _: u64,
    _: *const u64,
    _: u64,
    _: *const types::CallbackControl,
    _: *mut u64,
    _: *mut types::Bytes,
) -> u32 {
    unreachable!("reserved temporary storage callback")
}
unsafe extern "C" fn resources(
    _: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) -> types::Resources {
    unreachable!("reserved temporary storage callback")
}
unsafe extern "C" fn close(_: *mut c_void, _: *mut c_void, _: *const types::AccountingContext) {
    unreachable!("reserved temporary storage callback")
}

#[test]
fn abi4_rejects_legacy_short_and_every_partial_temporary_callback_group() {
    let engine = crate::base::accounting::EngineAccounting::default();
    let account = engine.query();
    #[repr(align(16))]
    struct Prefix(types::Header);
    for (version, size) in [
        (1, u32::MAX),
        (2, u32::MAX),
        (3, u32::MAX),
        (
            types::ABI_VERSION,
            (size_of::<types::Provider>() - 5 * size_of::<usize>()) as u32,
        ),
    ] {
        let prefix = Prefix(types::Header {
            abi_version: version,
            struct_size: size,
        });
        assert!(
            unsafe {
                provider::Provider::new((&prefix.0 as *const types::Header).cast(), &account)
            }
            .is_err()
        );
    }
    let mut state = Probe::new();
    let complete = state.table();
    for mask in 0..32 {
        let mut table = complete;
        if mask & 1 == 0 {
            table.temporary_create = None;
        }
        if mask & 2 == 0 {
            table.temporary_read = None;
        }
        if mask & 4 == 0 {
            table.temporary_write = None;
        }
        if mask & 8 == 0 {
            table.temporary_resources = None;
        }
        if mask & 16 == 0 {
            table.temporary_close = None;
        }
        assert_eq!(
            unsafe { provider::Provider::new(&table, &account) }.is_ok(),
            mask == 0 || mask == 31
        );
    }
    assert_eq!(state.fixture.opened[0].get(), 0);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.snapshot().assert_memory_released();
}
