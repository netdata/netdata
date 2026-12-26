// SPDX-License-Identifier: GPL-3.0-or-later
//! A small Agent for tests, written in Rust: it defines the C functions of `sys` over data that a test sets up.
//!
//! ```
//! use netdata_agent::fake::Fake;
//!
//! let fake = Fake::start();
//! let chart = fake.host("guid").context("system.cpu").instance("cpu0");
//! chart.set_labels(&[("core", "0")]);
//! let metric = chart.metric("user").set_counter(true);
//! metric.set_samples(&[(100, Some(1.0)), (101, None), (102, Some(3.0))]);
//!
//! let host = fake.agent().host(b"guid").unwrap().open().unwrap();
//! assert!(host.context(b"system.cpu").is_some());
//! ```
//!
//! Each thread has its own. It frees what the Agent would free, so a checker of memory sees a use of it, and it uses
//! addresses again. At the end of the test, when the [`Fake`] is dropped, it fails the test for everything that the
//! Agent would not survive, and for each handle that is still open:
//! - an object that is given back twice, or before a child of it;
//! - an object that is used without a reference on it and on its parents;
//! - a function of the samples that needs a reader or a slot which is not there;
//! - a function that is called while the Agent holds a lock.
//!
//! What is wrong is written down and not a panic, because a panic cannot leave a C function: it would end all tests.
//!
//! There is one file for each file of `sys`. A new area adds its file here, and its data to `State`.
//!
//! The fake cannot show a wrong idea about the Agent. For that, the list of `cases` runs on both.
use crate::Agent;
use std::{
    cell::RefCell,
    collections::HashMap,
    ffi::{CString, c_char, c_uint},
    fmt::Display,
    marker::PhantomData,
    mem::{self, MaybeUninit},
    ptr,
    rc::{Rc, Weak},
    thread,
};

/// Defines C functions, and lets the compiler compare each with its declaration in `sys`.
macro_rules! agent_functions {
    ($area:ident: $(
        fn $name:ident($($argument:ident: $type:ty),* $(,)?) $(-> $result:ty)? $body:block
    )*) => {$(
        #[unsafe(no_mangle)]
        unsafe extern "C" fn $name($($argument: $type),*) $(-> $result)? {
            $crate::fake::enter(stringify!($name));
            $body
        }

        const _: unsafe extern "C" fn($($type),*) $(-> $result)? = $crate::sys::$area::$name;
    )*};
}

#[cfg(any(test, feature = "agent-tests"))]
mod cases;
mod contexts;
mod hosts;
mod objects;
mod storage;
mod text;

pub use contexts::{FakeContext, FakeInstance, FakeMetric, LabelState};
pub use hosts::{FakeHost, HostState};
pub use storage::{StoredPage, StoredSlot};

use objects::Object;

thread_local!(static STATE: RefCell<State> = RefCell::default());

/// A text that the fake Agent shares. The empty one is `None`.
type Shared = Option<Rc<CString>>;

#[derive(Default)]
struct State {
    phase: Phase,
    /// The objects by their address, which is what C and Rust know of them.
    objects: HashMap<usize, Box<Object>>,
    /// The entries of the index of the hosts, in their order.
    hosts: Vec<usize>,
    /// The number of objects made so far. It tells apart two objects with the same address.
    made: u64,
    /// Equal texts are one, as long as one of them lives.
    texts: HashMap<CString, Weak<CString>>,
    /// The references on texts that Rust owns, by the address of the text.
    texts_held: HashMap<usize, (Rc<CString>, usize)>,
    calls: HashMap<&'static str, usize>,
    actions: Vec<Action>,
    /// The lock that the Agent holds now.
    lock: Option<&'static str>,
    storage: storage::Storage,
    /// How many enums C gives until one has a number that its type does not list.
    until_unknown: Option<usize>,
    faults: Vec<String>,
}

#[derive(Default, PartialEq)]
enum Phase {
    #[default]
    Off,
    Running,
    /// The test is over. Late handles can still be given back.
    Over,
}

struct Action {
    function: String,
    call: usize,
    run: Box<dyn FnOnce()>,
}

/// An enum as C gives it.
fn gives<T>(value: T) -> MaybeUninit<T> {
    let is_unknown = with(|state| {
        let left = state.until_unknown?;
        state.until_unknown = left.checked_sub(1);
        (left == 0).then_some(())
    });
    let mut given = MaybeUninit::new(value);
    if is_unknown.is_some() {
        const { assert!(size_of::<T>() == size_of::<c_uint>()) };
        // SAFETY: the place has the size of the number.
        unsafe { given.as_mut_ptr().cast::<c_uint>().write(99) };
    }
    given
}

/// Works on the state of this thread. `work` must not call Rust code that calls the Agent.
fn with<R>(work: impl FnOnce(&mut State) -> R) -> R {
    STATE.with(|state| work(&mut state.borrow_mut()))
}

/// What each C function does first.
fn enter(function: &'static str) {
    let action = with(|state| {
        assert!(
            state.phase != Phase::Off,
            "{function}: this thread has no fake Agent, call Fake::start() first"
        );
        if let Some(lock) = state.lock {
            state.fault(format!("{function} is called while the Agent holds {lock}"));
        }
        let calls = state.calls.entry(function).or_default();
        *calls += 1;
        let due = |action: &mut Action| action.function == function && action.call == *calls;
        state.actions.extract_if(.., due).next()
    });
    if let Some(action) = action {
        (action.run)();
    }
}

impl State {
    fn fault(&mut self, what: impl Display) {
        self.faults.push(what.to_string());
    }

    /// The text as the Agent keeps it.
    fn share(&mut self, text: &str) -> Shared {
        if text.is_empty() {
            return None;
        }
        let text = c_string(text);
        if let Some(shared) = self.texts.get(&text).and_then(Weak::upgrade) {
            return Some(shared);
        }
        let shared = Rc::new(text.clone());
        self.texts.insert(text, Rc::downgrade(&shared));
        Some(shared)
    }

    /// What is wrong, with the handles that are still open.
    fn verdict(&mut self) -> Vec<String> {
        let mut open: Vec<_> = self
            .objects
            .values()
            .filter(|object| object.held > 0)
            .map(|object| format!("{object} is still held at the end ({}x)", object.held))
            .collect();
        open.extend(
            self.texts_held.values().map(|(text, held)| {
                format!("the text {text:?} is still held at the end ({held}x)")
            }),
        );
        open.extend(self.open_storage());
        open.sort();
        let mut faults = mem::take(&mut self.faults);
        faults.append(&mut open);
        faults
    }
}

/// The fake Agent of this thread. When it is dropped, it fails the test if the test did what the Agent does not allow.
pub struct Fake(PhantomData<*mut u8>);

impl Fake {
    /// Starts an empty Agent on this thread. It is an error to start a second one before the first is dropped.
    pub fn start() -> Self {
        // The drop of the old state must not run while it is borrowed.
        let old = with(|state| {
            assert!(
                state.phase != Phase::Running,
                "this thread already has a fake Agent"
            );
            mem::take(state)
        });
        drop(old);
        with(|state| state.phase = Phase::Running);
        Self(PhantomData)
    }

    /// The way into the crate.
    pub fn agent(&self) -> Agent {
        // SAFETY: the C functions are those of the fake on this thread, which keep no lock.
        unsafe { Agent::attach() }
    }

    /// The host with this GUID. It is added, ready and empty, when the Agent does not have it.
    pub fn host(&self, guid: &str) -> FakeHost {
        FakeHost::find_or_add(guid)
    }

    /// How often a C function was called so far.
    pub fn calls(&self, function: &str) -> usize {
        with(|state| state.calls.get(function).copied().unwrap_or(0))
    }

    /// Runs `action` once, at the start of a coming call of a C function: 1 is the next one. This is how something
    /// happens to the Agent in the middle of a walk. The action changes the data of the fake. It must not panic or use
    /// the crate.
    pub fn before(&self, function: &str, call: usize, action: impl FnOnce() + 'static) {
        let call = self.calls(function) + call;
        with(|state| {
            state.actions.push(Action {
                function: function.to_owned(),
                call,
                run: Box::new(action),
            });
        });
    }

    /// After `count` more enums, C gives one with a number that its type does not list.
    #[cfg(test)]
    pub(crate) fn give_unknown_after(&self, count: usize) {
        with(|state| state.until_unknown = Some(count));
    }

    /// Whether C has given that number.
    #[cfg(test)]
    pub(crate) fn has_given_unknown(&self) -> bool {
        with(|state| state.until_unknown.is_none())
    }

    /// Runs `work` as if the Agent held a lock on this thread, so any call of the Agent in it is an error.
    pub fn locked<R>(&self, lock: &'static str, work: impl FnOnce() -> R) -> R {
        let _guard = Locked::new(lock);
        work()
    }

    /// Ends the fake and returns what is wrong, for a test that expects it.
    pub fn finish(self) -> Vec<String> {
        self.end()
    }

    fn end(&self) -> Vec<String> {
        with(|state| {
            state.phase = Phase::Over;
            state.verdict()
        })
    }
}

impl Drop for Fake {
    fn drop(&mut self) {
        if with(|state| state.phase == Phase::Over) {
            return;
        }
        let faults = self.end();
        // A second panic would end all tests and hide the first one.
        if !faults.is_empty() && !thread::panicking() {
            panic!("the Agent would not allow this:\n- {}", faults.join("\n- "));
        }
    }
}

/// Says that the Agent holds a lock, until it is dropped.
struct Locked(Option<&'static str>);

impl Locked {
    fn new(lock: &'static str) -> Self {
        Self(with(|state| state.lock.replace(lock)))
    }
}

impl Drop for Locked {
    fn drop(&mut self) {
        with(|state| state.lock = self.0);
    }
}

fn c_string(text: &str) -> CString {
    CString::new(text).expect("a text of the Agent has no NUL byte")
}

/// The pointer that C and Rust pass on for an object or a text. Nobody reads through it.
fn opaque<T>(address: Option<usize>) -> *mut T {
    address.map_or(ptr::null_mut(), ptr::without_provenance_mut)
}

/// An empty text in the place of one that is not there, because C functions here never return null for a text.
fn pointer_or_empty(text: Option<&CString>) -> *const c_char {
    text.map_or(c"".as_ptr(), |text| text.as_ptr())
}
