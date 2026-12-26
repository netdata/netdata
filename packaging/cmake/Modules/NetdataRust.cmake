# SPDX-License-Identifier: GPL-3.0-or-later
# The Rust toolchain: the rustc preflight, Corrosion, crate imports and per-crate flags for every Rust-based feature.
#
# include()d from the root file, so paths resolve against the repository and
# build roots; nothing here may use CMAKE_CURRENT_LIST_DIR.

include_guard()

if(ENABLE_PROMQL OR ENABLE_NETDATA_JOURNAL_FILE_READER OR ENABLE_PLUGIN_OTEL OR ENABLE_PLUGIN_NETFLOW)
    if(ENABLE_PROMQL AND NOT (EXISTS "${CMAKE_SOURCE_DIR}/src/crates/netdata-promql/Cargo.toml"
                              AND EXISTS "${CMAKE_SOURCE_DIR}/src/crates/promql-engine/Cargo.toml"))
        message(FATAL_ERROR "The PromQL source is missing from src/crates/netdata-promql or src/crates/promql-engine. Use a complete Netdata source checkout, or pass -DENABLE_PROMQL=Off for a custom build without the PromQL API.")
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
    if(ENABLE_NETDATA_JOURNAL_FILE_READER)
        list(APPEND _nd_rust_manifests "src/crates/jf/Cargo.toml")
    endif()
    if(ENABLE_PROMQL OR ENABLE_PLUGIN_OTEL OR ENABLE_PLUGIN_NETFLOW)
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
    set(_nd_corrosion_patch "")
    if(CMAKE_SYSTEM_NAME STREQUAL "MSYS")
        # Native Cargo returns drive-letter paths. MSYS CMake treats the colon as a list separator.
        find_program(PATCH patch REQUIRED)
        set(_nd_corrosion_patch PATCH_COMMAND
            ${CMAKE_SOURCE_DIR}/packaging/cmake/patches/apply-patches.sh
            <SOURCE_DIR> ${CMAKE_SOURCE_DIR}/packaging/cmake/patches/corrosion-msys)
    endif()
    FetchContent_Declare(
        Corrosion
        GIT_REPOSITORY https://github.com/netdata/corrosion.git
        GIT_TAG f3b91559efca32c6b54837866ef35ba98ff5b2ca # stable/v0.5
        ${_nd_corrosion_patch}
    )
    FetchContent_MakeAvailable(Corrosion)
    unset(_nd_corrosion_patch)

    # Corrosion places cargo build artifacts under ${CMAKE_BINARY_DIR}/cargo/
    # (see Corrosion.cmake cargo_target_dir). Register it for cleanup so that
    # ninja clean removes it.  If a future Corrosion version changes this
    # path, this line must be updated to match.
    set_directory_properties(PROPERTIES ADDITIONAL_CLEAN_FILES "${CMAKE_BINARY_DIR}/cargo")

    if(ENABLE_PROMQL)
        corrosion_import_crate(
                MANIFEST_PATH src/crates/Cargo.toml
                CRATES netdata-promql
                CRATE_TYPES staticlib
                PROFILE "$<IF:$<CONFIG:MinSizeRel>,release-min,$<IF:$<OR:$<CONFIG:Debug>,$<CONFIG:>>,dev,release>>"
                LOCKED)
        # This crate contains panics before returning through the C interface. The flag overrides the
        # workspace's release-min profile, which aborts on panic.
        corrosion_add_target_rustflags(netdata_promql "-C" "panic=unwind")
        # The build scripts of this crate and of netdata-agent write their C headers here. `ninja clean` removes them
        # together with Cargo's record of the runs, so the next build writes them again.
        set(NETDATA_RUST_HEADER_DIR "${CMAKE_BINARY_DIR}/cargo/headers")
        corrosion_set_env_vars(netdata_promql "NETDATA_RUST_HEADER_DIR=${NETDATA_RUST_HEADER_DIR}")
        if(STATIC_BUILD)
            corrosion_add_target_rustflags(netdata_promql "-C" "target-feature=+crt-static")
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

    # Cargo links the Rust executables through the bare compiler driver, so CMAKE_EXE_LINKER_FLAGS never reach those
    # links. When the build asks for the Cortex-A53 erratum workarounds (static aarch64), have the linker apply them to
    # the Rust code too: 843419 and 835769 can both be fixed at link time, and rustc has no -mfix-cortex-a53-* flags.
    # 8-byte function alignment stops ld.bfd's 843419 fix stubs from shifting code it has already scanned.
    set(_nd_rust_link_flags "")
    if(CMAKE_EXE_LINKER_FLAGS MATCHES "--fix-cortex-a53-843419")
        list(APPEND _nd_rust_link_flags "-Clink-arg=-Wl,--fix-cortex-a53-835769" "-Clink-arg=-Wl,--fix-cortex-a53-843419")
        set(_nd_a53_alignment "-Cllvm-args=-align-all-functions=3")
        list(APPEND _nd_rust_link_flags "${_nd_a53_alignment}")
        if(ENABLE_PROMQL)
            # The daemon links the archive with the workaround already, but its Rust sections need alignment too.
            corrosion_add_target_rustflags(netdata_promql "${_nd_a53_alignment}")
        endif()
    endif()

    # Cargo release-profile overrides, applied to the PromQL library and every Rust
    # plugin below. The workspace release profile (src/crates/Cargo.toml) uses fat
    # LTO with one codegen unit.
    set(_nd_rust_release_env "")
    # NETDATA_RUST_LTO=Off in the environment builds the Rust plugins without LTO in any build. Pull-request CI sets
    # it, so nightlies and releases keep the workspace profile. Unset or empty changes nothing.
    string(TOUPPER "$ENV{NETDATA_RUST_LTO}" _nd_rust_lto_env)
    if(CMAKE_SIZEOF_VOID_P EQUAL 4 AND CMAKE_SYSTEM_NAME STREQUAL "Linux")
      # On 32-bit targets that profile makes rustc-LLVM exhaust the ~3 GB process
      # address space during codegen ("rustc-LLVM ERROR: out of memory"), so the
      # whole dependency graph is built without LTO and debuginfo.
      set(_nd_rust_release_env
              "CARGO_PROFILE_RELEASE_DEBUG=0"
              "CARGO_PROFILE_RELEASE_LTO=off"
              "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=8")
    elseif((NOT USE_LTO AND NETDATA_PACKAGE_KIND STREQUAL "bundle") OR _nd_rust_lto_env MATCHES "^(OFF|0|NO|FALSE)$")
      # A build that asked for no LTO builds the main workspace's crates
      # without it too: fat LTO is a several-minute single-core step on every
      # clean build and Rust rebuild. src/crates/jf keeps its own profile.
      # Native packages keep the workspace profile even with USE_LTO off.
      set(_nd_rust_release_env
              "CARGO_PROFILE_RELEASE_LTO=off"
              "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=16")
    endif()

    if(ENABLE_PROMQL AND _nd_rust_release_env)
      corrosion_set_env_vars(netdata_promql ${_nd_rust_release_env})
    endif()

    # otel-plugin and netflow-plugin share most of their dependencies. Give them identical RUSTFLAGS: when both build
    # into one cargo target directory, differing RUSTFLAGS stop cargo from reusing the dependencies they share.
    set(_nd_rust_plugin_rustflags "")
    if(STATIC_BUILD)
      list(APPEND _nd_rust_plugin_rustflags "-C" "target-feature=+crt-static")
    endif()
    list(APPEND _nd_rust_plugin_rustflags ${_nd_rust_link_flags})

    if(ENABLE_PLUGIN_OTEL)
      if(_nd_rust_plugin_rustflags)
        corrosion_add_target_rustflags(otel-plugin ${_nd_rust_plugin_rustflags})
      endif()

      if(_nd_rust_release_env)
        corrosion_set_env_vars(otel-plugin ${_nd_rust_release_env})
      endif()
    endif()

    if(ENABLE_PLUGIN_NETFLOW)
      set(NETFLOW_PLUGIN_ENV_VARS
              "NETDATA_BUILD_CACHE_DIR=${CACHE_DIR}"
              "NETDATA_BUILD_LIB_DIR=${VARLIB_DIR}"
              "NETDATA_BUILD_STOCK_DATA_DIR=${STOCK_DATA_DIR}"
              ${_nd_rust_release_env})

      if(_nd_rust_plugin_rustflags)
        corrosion_add_target_rustflags(netflow-plugin ${_nd_rust_plugin_rustflags})
      endif()

      corrosion_set_env_vars(netflow-plugin ${NETFLOW_PLUGIN_ENV_VARS})
    endif()

    unset(_nd_rust_release_env)
    unset(_nd_rust_lto_env)
    unset(_nd_rust_plugin_rustflags)
    unset(_nd_rust_link_flags)
    unset(_nd_a53_alignment)
endif()
