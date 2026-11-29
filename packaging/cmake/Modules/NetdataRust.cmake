# SPDX-License-Identifier: GPL-3.0-or-later
# The Rust toolchain: the rustc preflight, Corrosion, crate imports and per-crate flags for every Rust-based feature.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PROMQL OR ENABLE_NETDATA_JOURNAL_FILE_READER OR ENABLE_PLUGIN_OTEL OR ENABLE_PLUGIN_NETFLOW)
    if(ENABLE_PROMQL AND NOT EXISTS "${CMAKE_SOURCE_DIR}/src/crates/promql-engine/Cargo.toml")
        message(FATAL_ERROR "The PromQL engine source is missing from src/crates/promql-engine. Use a complete Netdata source checkout, or pass -DENABLE_PROMQL=Off for a custom build without the PromQL API.")
    endif()
    # Check for the toolchain before fetching Corrosion: without this, a missing
    # rustc surfaces as an error deep inside Corrosion's FindRust with no hint of
    # which option to turn off (#23315). Corrosion's own Rust_COMPILER knob wins
    # when set, so the preflight can never reject a toolchain the build would
    # use. The rustup default location is searched explicitly because Corrosion's
    # FindRust searches it too, and PATH cannot be trusted to carry it: the
    # installer sources /etc/profile, which can reset PATH and hide a rustup
    # toolchain the build is about to use (the Docker build hits exactly this).
    if(Rust_COMPILER)
        set(RUSTC_EXECUTABLE "${Rust_COMPILER}")
    else()
        find_program(RUSTC_EXECUTABLE rustc HINTS "$ENV{CARGO_HOME}/bin" "$ENV{HOME}/.cargo/bin")
    endif()
    if(NOT RUSTC_EXECUTABLE)
        message(FATAL_ERROR "A Rust toolchain (rustc) is required by the enabled Rust-based features but was not found. Install one (e.g. via rustup), or pass -DENABLE_PROMQL=Off -DENABLE_PLUGIN_OTEL=Off -DENABLE_PLUGIN_NETFLOW=Off -DENABLE_NETDATA_JOURNAL_FILE_READER=Off to build without them.")
    endif()

    set(_nd_rust_manifests "")
    if(ENABLE_PROMQL)
        list(APPEND _nd_rust_manifests "src/crates/promql-engine/Cargo.toml")
    endif()
    if(ENABLE_NETDATA_JOURNAL_FILE_READER)
        list(APPEND _nd_rust_manifests "src/crates/jf/Cargo.toml")
    endif()
    if(ENABLE_PLUGIN_OTEL OR ENABLE_PLUGIN_NETFLOW)
        list(APPEND _nd_rust_manifests "src/crates/Cargo.toml")
    endif()
    set(_nd_min_rust_version "0")
    foreach(_nd_manifest IN LISTS _nd_rust_manifests)
        file(STRINGS "${_nd_manifest}" _nd_rust_version_line REGEX "^rust-version = \"")
        string(REGEX REPLACE "^rust-version = \"([0-9.]+)\".*$" "\\1" _nd_manifest_rust_version "${_nd_rust_version_line}")
        if(NOT _nd_manifest_rust_version MATCHES "^[0-9.]+$")
            message(FATAL_ERROR "Could not read rust-version from ${_nd_manifest}; update the extraction in NetdataRust.cmake to match the manifest's current shape.")
        endif()
        if(_nd_min_rust_version VERSION_LESS _nd_manifest_rust_version)
            set(_nd_min_rust_version "${_nd_manifest_rust_version}")
        endif()
    endforeach()
    execute_process(COMMAND "${RUSTC_EXECUTABLE}" --version
                    RESULT_VARIABLE _nd_rustc_result
                    OUTPUT_VARIABLE _nd_rustc_version
                    OUTPUT_STRIP_TRAILING_WHITESPACE)
    string(REGEX REPLACE "^rustc ([0-9.]+).*$" "\\1" _nd_rustc_version "${_nd_rustc_version}")
    if(_nd_rustc_result OR _nd_rustc_version VERSION_LESS _nd_min_rust_version)
        message(FATAL_ERROR "The enabled Rust-based features need rustc >= ${_nd_min_rust_version}, but ${RUSTC_EXECUTABLE} reports '${_nd_rustc_version}'. Update the toolchain, or pass -DENABLE_PROMQL=Off -DENABLE_PLUGIN_OTEL=Off -DENABLE_PLUGIN_NETFLOW=Off -DENABLE_NETDATA_JOURNAL_FILE_READER=Off to build without them.")
    endif()
    unset(_nd_rust_version_line)
    unset(_nd_rust_manifests)
    unset(_nd_manifest)
    unset(_nd_manifest_rust_version)
    unset(_nd_min_rust_version)
    unset(_nd_rustc_result)
    unset(_nd_rustc_version)

    include(FetchContent)
    FetchContent_Declare(
        Corrosion
        GIT_REPOSITORY https://github.com/netdata/corrosion.git
        GIT_TAG f3b91559efca32c6b54837866ef35ba98ff5b2ca # stable/v0.5
    )
    FetchContent_MakeAvailable(Corrosion)

    # Corrosion places cargo build artifacts under ${CMAKE_BINARY_DIR}/cargo/
    # (see Corrosion.cmake cargo_target_dir). Register it for cleanup so that
    # ninja clean removes it.  If a future Corrosion version changes this
    # path, this line must be updated to match.
    set_directory_properties(PROPERTIES ADDITIONAL_CLEAN_FILES "${CMAKE_BINARY_DIR}/cargo")

    if(ENABLE_PROMQL)
        corrosion_import_crate(
                MANIFEST_PATH src/crates/promql-engine/Cargo.toml
                CRATES netdata-promql-engine
                CRATE_TYPES staticlib
                PROFILE "$<IF:$<CONFIG:MinSizeRel>,release-min,$<IF:$<OR:$<CONFIG:Debug>,$<CONFIG:>>,dev,release>>"
                LOCKED)
        # This crate contains panics before returning through the C interface.
        corrosion_add_target_rustflags(netdata_promql_engine "-C" "panic=unwind")
        set(_nd_promql_features netdata-provider)
        if(ENABLE_PROMQL_QUALIFICATION)
            list(APPEND _nd_promql_features qualification)
        endif()
        corrosion_set_features(netdata_promql_engine FEATURES ${_nd_promql_features})
        if(STATIC_BUILD)
            corrosion_add_target_rustflags(netdata_promql_engine "-C" "target-feature=+crt-static")
        endif()
    endif()

    if(ENABLE_NETDATA_JOURNAL_FILE_READER)
        corrosion_import_crate(MANIFEST_PATH src/crates/jf/Cargo.toml
                               CRATES journal_reader_ffi)
    endif()

    # Import crates from the main cargo workspace
    set(_WORKSPACE_CRATES "")
    if(ENABLE_PLUGIN_OTEL)
        list(APPEND _WORKSPACE_CRATES otel-plugin)
    endif()
    if(ENABLE_PLUGIN_NETFLOW)
        list(APPEND _WORKSPACE_CRATES netflow-plugin)
    endif()
    if(_WORKSPACE_CRATES)
        corrosion_import_crate(MANIFEST_PATH src/crates/Cargo.toml
                               CRATES ${_WORKSPACE_CRATES})
    endif()

    if(ENABLE_PLUGIN_OTEL)
      if(STATIC_BUILD)
        corrosion_add_target_rustflags(otel-plugin --cfg=tracing_unstable "-C" "target-feature=+crt-static")
      else()
        corrosion_add_target_rustflags(otel-plugin --cfg=tracing_unstable)
      endif()

      # The workspace release profile propagates fat LTO, single-codegen-unit,
      # and debuginfo settings through the whole dependency graph. On 32-bit
      # targets that makes rustc-LLVM exhaust the ~3 GB process address space
      # during codegen ("rustc-LLVM ERROR: out of memory"). Override Cargo's
      # release profile so the otel-plugin build stays within budget.
      if(CMAKE_SIZEOF_VOID_P EQUAL 4 AND CMAKE_SYSTEM_NAME STREQUAL "Linux")
        # The `io-uring` crate (a transitive dependency) provides no prebuilt
        # bindings for 32-bit arches. The dependency is compile-time only -
        # foyer's io-uring engine is never used - so its arch check is safe
        # to skip.
        corrosion_add_target_rustflags(otel-plugin --cfg=io_uring_skip_arch_check)
        corrosion_set_env_vars(
                otel-plugin
                "CARGO_PROFILE_RELEASE_DEBUG=0"
                "CARGO_PROFILE_RELEASE_LTO=off"
                "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=8")
      endif()
    endif()

    if(ENABLE_PLUGIN_NETFLOW)
      set(NETFLOW_PLUGIN_RUSTFLAGS "")
      set(NETFLOW_PLUGIN_ENV_VARS
              "NETDATA_BUILD_CACHE_DIR=${CACHE_DIR}"
              "NETDATA_BUILD_LIB_DIR=${VARLIB_DIR}"
              "NETDATA_BUILD_STOCK_DATA_DIR=${STOCK_DATA_DIR}")

      # The io-uring situation from the otel-plugin block above applies here
      # too: compile-time-only dependency, no prebuilt 32-bit bindings.
      if(CMAKE_SIZEOF_VOID_P EQUAL 4 AND CMAKE_SYSTEM_NAME STREQUAL "Linux")
        list(APPEND NETFLOW_PLUGIN_RUSTFLAGS --cfg=io_uring_skip_arch_check)
        # The workspace release profile still propagates fat LTO, single-codegen-unit,
        # and debuginfo settings through Rust dependencies on 32-bit builds. Override
        # Cargo's release profile too so the entire dependency graph stays linkable.
        list(APPEND NETFLOW_PLUGIN_ENV_VARS
                "CARGO_PROFILE_RELEASE_DEBUG=0"
                "CARGO_PROFILE_RELEASE_LTO=off"
                "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=8")
      endif()

      if(STATIC_BUILD)
        list(APPEND NETFLOW_PLUGIN_RUSTFLAGS "-C" "target-feature=+crt-static")
      endif()

      if(NETFLOW_PLUGIN_RUSTFLAGS)
        corrosion_add_target_rustflags(netflow-plugin ${NETFLOW_PLUGIN_RUSTFLAGS})
      endif()

      corrosion_set_env_vars(netflow-plugin ${NETFLOW_PLUGIN_ENV_VARS})
    endif()
endif()
